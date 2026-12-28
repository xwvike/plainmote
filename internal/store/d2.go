package store

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func d2Key(k string) bool { return strings.HasPrefix(k, "d2:") }
func newRoot() string     { return "d2:" + uuid.NewString() }

// The common ends are calculated outside the writer lock over the exact
// normalized bytes. A UTF-8 character may span pieces. Only the assembled
// document, not an individual piece, is text.
type splice struct {
	source                 string
	size, tail, at, remove int64
	insert                 []byte
	shared                 []sharedSpan
}

// Within the changed middle, a shared span references a contiguous range
// in the old version. literal is the number of new bytes preceding it in
// the compact insertion stream. Old ranges never overlap or move backwards.
type sharedSpan struct{ start, n, literal int64 }

// Sample fixed anchors in the old bytes, then confirm every reused byte.
// A single candidate per anchor and advancing past each match bound the
// work even on repetitive input. Limit tree joins under the writer lock.
func (s *splice) reuseMiddle(old []byte) {
	const stride, anchor, limit = 1024, 16, 16
	if min(len(old), len(s.insert)) < stride {
		return
	}
	index := make(map[[anchor]byte]int, len(old)/stride+1)
	for i := len(old) - anchor; i >= 0; i -= stride {
		index[[anchor]byte(old[i:])] = i
	}
	data := s.insert
	var added []byte
	prev, from := 0, 0
	for j := 0; j+anchor <= len(data) && len(s.shared) < limit; {
		candidate := [anchor]byte(data[j:])
		i, ok := index[candidate]
		// Repetitive text may contain thousands of identical anchors.
		// Prefer the aligned position for substitutions of equal length.
		if j >= prev && j+anchor <= len(old) && [anchor]byte(old[j:]) == candidate {
			i, ok = j, true
		}
		if !ok || i < prev {
			j++
			continue
		}
		left := 0
		for i-left > prev && j-left > from && old[i-left-1] == data[j-left-1] {
			left++
		}
		right := anchor
		for i+right < len(old) && j+right < len(data) && old[i+right] == data[j+right] {
			right++
		}
		if left+right >= stride {
			added = append(added, data[from:j-left]...)
			s.shared = append(s.shared, sharedSpan{s.at + int64(i-left), int64(left + right), int64(len(added))})
			from = j + right
			prev = i + right
		}
		j += right
	}
	if len(s.shared) > 0 {
		s.insert = append(added, data[from:]...)
	}
}

func replacement(old Resource, before, after []byte) splice {
	n := min(len(before), len(after))
	i, j := 0, 0
	for i < n && before[i] == after[i] {
		i++
	}
	for j < n-i && before[len(before)-1-j] == after[len(after)-1-j] {
		j++
	}
	s := splice{source: old.ContentKey, size: old.ContentSize, tail: old.AppendBytes, at: int64(i), remove: int64(len(before) - i - j), insert: after[i : len(after)-j]}
	s.reuseMiddle(before[i : len(before)-j])
	return s
}

func (s splice) publish(ctx context.Context, tx pgx.Tx, id, key string) error {
	tree := d2Tree{ctx, tx, id}
	root, err := tree.splice(s, key)
	if err != nil {
		return err
	}
	want := s.size - s.remove + int64(len(s.insert))
	for _, span := range s.shared {
		want += span.n
	}
	if root == nil || root.n != want {
		return errD2Corrupt
	}
	if err = tree.persist(root); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, "INSERT INTO d2_roots(resource_id,root,base,node) VALUES($1,$2,$3,$4)", id, key, root.n, root.id); err != nil {
		return err
	}
	return insertD2(ctx, tx, id, key, 0, s.insert)
}

func insertD2(ctx context.Context, tx pgx.Tx, id, key string, start int64, body []byte) error {
	if len(body) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO d2_segments(resource_id,stream,lo,hi,body,digest)
 SELECT $1,$2,$3::bigint+i,$3::bigint+least(i+65536,octet_length($4::bytea)),chunk,sha256(chunk)
 FROM generate_series(0,octet_length($4::bytea)-1,65536) i CROSS JOIN LATERAL (SELECT substring($4::bytea from i+1 for 65536) AS chunk) c`, id, key, start, body)
	return err
}

// Rechunk the verified snapshot once. The prior object remains recoverable
// through the same grace period used by offline migration.
func adoptD2(ctx context.Context, tx pgx.Tx, id string, h *currentContent, body []byte) error {
	k := newRoot()
	if err := publishBody(ctx, tx, id, k, body); err != nil {
		return err
	}
	if err := redirectSnapshot(ctx, tx, h.Key, k); err != nil {
		return err
	}
	h.SHA256 = contentSHA256(body)
	if _, err := tx.Exec(ctx, "UPDATE resources SET content_key=$2,content_sha256=$3 WHERE id=$1", id, k, h.SHA256); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE blob_garbage SET not_before=clock_timestamp()+interval '24 hours' WHERE key=$1", h.Key); err != nil {
		return err
	}
	h.Key, h.AppendBytes = k, 0
	return nil
}

func redirectSnapshot(ctx context.Context, tx pgx.Tx, old, key string) error {
	if _, err := tx.Exec(ctx, "UPDATE compacted_keys SET new_key=$1 WHERE new_key=$2", key, old); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO compacted_keys VALUES ($1,$2,clock_timestamp()+interval '2 minutes')`, old, key)
	return err
}

var errD2Corrupt = errors.New("incomplete or corrupt D2 content")
