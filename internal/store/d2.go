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
	return splice{old.ContentKey, old.ContentSize, old.AppendBytes, int64(i), int64(len(before) - i - j), after[i : len(after)-j]}
}

func (s splice) publish(ctx context.Context, tx pgx.Tx, id, key string) error {
	if _, err := tx.Exec(ctx, "SELECT d2_splice($1,$2,$3,$4,$5,$6,$7,$8)", id, key, s.source, s.size, s.tail, s.at, s.remove, len(s.insert)); err != nil {
		return err
	}
	return insertD2(ctx, tx, id, key, 0, s.insert)
}

func insertD2(ctx context.Context, tx pgx.Tx, id, key string, start int64, body []byte) error {
	if len(body) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO d2_segments(resource_id,stream,lo,hi,body)
 SELECT $1,$2,$3::bigint+i,$3::bigint+least(i+65536,octet_length($4::bytea)),substring($4::bytea from i+1 for 65536)
 FROM generate_series(0,octet_length($4::bytea)-1,65536) i`, id, key, start, body)
	return err
}

// First append after activation. Transfer the old immutable object (no GET)
// or inline bytes and index the exact old tail. No earlier version boundaries
// are inferred from receipts. The UPDATE is a relocation, not a new revision.
func adoptD2(ctx context.Context, tx pgx.Tx, id string, h *currentContent) error {
	k := newRoot()
	base := h.Size - h.AppendBytes
	if base <= 0 || h.AppendBytes < 0 {
		return errTailMissing
	}
	if _, err := tx.Exec(ctx, "SELECT d2_splice($1,$2,'',0,0,0,0,$3)", id, k, h.Size); err != nil {
		return err
	}
	if inlineKey(h.Key) {
		tag, err := tx.Exec(ctx, `INSERT INTO d2_segments(resource_id,stream,lo,hi,body)
  SELECT $1,$2,0,$3,body FROM inline_bodies WHERE key=$4`, id, k, base, h.Key)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errTailMissing
		}
	} else {
		// A tail makes the logical checksum unsuitable for the base object.
		digest := h.SHA256
		if h.AppendBytes != 0 {
			digest = ""
		}
		if _, err := tx.Exec(ctx, "INSERT INTO d2_packs VALUES($1,$2,$3,$4)", id, h.Key, base, digest); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO d2_segments(resource_id,stream,lo,hi,pack) VALUES($1,$2,0,$3,$4)`, id, k, base, h.Key); err != nil {
			return err
		}
	}
	if h.AppendBytes > 0 {
		var valid bool
		err := tx.QueryRow(ctx, `WITH moved AS (
   INSERT INTO d2_segments(resource_id,stream,lo,hi,body)
   SELECT $1,$2,start_byte,start_byte+octet_length(body),body FROM content_appends WHERE content_key=$3
   RETURNING lo,hi)
   SELECT coalesce(bool_and(lo=prev) AND max(hi)=$5,false)
   FROM (SELECT lo,hi,lag(hi,1,$4::bigint) OVER(ORDER BY lo) prev FROM moved) x`, id, k, h.Key, base, h.Size).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return errTailMissing
		}
	}
	if err := redirectSnapshot(ctx, tx, h.Key, k); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE resources SET content_key=$2 WHERE id=$1", id, k); err != nil {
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
