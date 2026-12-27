package store

import (
	"context"
	"errors"
	"io"

	"github.com/jackc/pgx/v5"
	"plainmote/internal/blob"
)

var errTailMissing = errors.New("append range is incomplete")

// Bound every read by the size of the selected revision, even if another
// append commits while the caller is reading. Never pin a database connection
// to a slow HTTP client or fetch the object for a tail-only range.
func (d *Store) openSnapshot(ctx context.Context, key string, size, tail int64, span *byteSpan) (io.ReadCloser, int64, error) {
	if d2Key(key) {
		return d.openD2(ctx, key, size, tail, span)
	}
	if tail == 0 {
		rc, n, err := d.openBody(ctx, key, span)
		if errors.Is(err, blob.ErrNotFound) {
			if next, e := d.compactedKey(ctx, key); e == nil && d2Key(next) {
				return d.redirectedD2(ctx, next, size, span)
			}
		}
		return rc, n, err
	}
	start, end := int64(0), size
	if span != nil {
		if span.start < 0 || span.end < span.start || span.end >= size {
			return nil, 0, errors.New("invalid content range")
		}
		start, end = span.start, span.end+1
	}
	base := size - tail
	if base < 0 {
		return nil, 0, errTailMissing
	}
	if end <= base {
		return d.openPrefix(ctx, key, span, base, size)
	}
	suffix := &tailReader{db: d, ctx: ctx, key: key, pos: max(start, base), end: end, size: size}
	if start >= base {
		return io.NopCloser(suffix), end - start, nil
	}
	var prefix *byteSpan
	if start > 0 {
		prefix = &byteSpan{start, base - 1}
	}
	rc, n, err := d.openPrefix(ctx, key, prefix, base, size)
	if err != nil {
		return nil, 0, err
	}
	if n != base-start {
		rc.Close()
		return nil, 0, errors.New("unexpected base length")
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(rc, suffix), rc}, end - start, nil
}

// Resolve only a verified replacement of this exact key. Looking up the
// latest resource instead could splice unrelated edits into a download.
func (d *Store) compactedKey(ctx context.Context, key string) (string, error) {
	var next string
	err := d.db.QueryRow(ctx, "SELECT new_key FROM compacted_keys WHERE old_key=$1 AND expires_at>clock_timestamp()", key).Scan(&next)
	return next, err
}

func (d *Store) openPrefix(ctx context.Context, key string, span *byteSpan, base, size int64) (io.ReadCloser, int64, error) {
	rc, n, err := d.openBody(ctx, key, span)
	if !errors.Is(err, blob.ErrNotFound) {
		return rc, n, err
	}
	next, lookup := d.compactedKey(ctx, key)
	if errors.Is(lookup, pgx.ErrNoRows) {
		return nil, 0, err
	}
	if lookup != nil {
		return nil, 0, lookup
	}
	if span == nil {
		span = &byteSpan{0, base - 1}
	}
	if d2Key(next) {
		return d.redirectedD2(ctx, next, size, span)
	}
	return d.openBody(ctx, next, span)
}

// A snapshot may predate several legacy appends. The adopted root then
// has a longer base, but only its previously selected prefix is authorized.
func (d *Store) redirectedD2(ctx context.Context, key string, size int64, span *byteSpan) (io.ReadCloser, int64, error) {
	var base int64
	if err := d.db.QueryRow(ctx, "SELECT base FROM d2_roots WHERE root=$1", key).Scan(&base); err != nil {
		return nil, 0, err
	}
	if span == nil {
		span = &byteSpan{0, size - 1}
	}
	if base < size || span.end >= size {
		return nil, 0, errTailMissing
	}
	return d.openD2(ctx, key, base, 0, span)
}

type tailReader struct {
	db             *Store
	ctx            context.Context
	key            string
	pos, end, size int64
	buf            []byte
}

func (r *tailReader) Read(p []byte) (int, error) {
	if r.pos == r.end {
		return 0, io.EOF
	}
	if len(r.buf) == 0 {
		// At most one record starting before pos can overlap it. The primary
		// key supports the predecessor lookup and the following bounded scan.
		end := min(r.pos+64<<10, r.end)
		rows, err := r.db.db.Query(r.ctx, `
 SELECT start_byte,body FROM content_appends
 WHERE content_key=$1 AND start_byte >= (
  SELECT max(start_byte) FROM content_appends WHERE content_key=$1 AND start_byte <= $2
 ) AND start_byte < $3 ORDER BY start_byte`, r.key, r.pos, end)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		pos := r.pos
		buf := make([]byte, 0, end-pos)
		for rows.Next() {
			var start int64
			var body []byte
			if err := rows.Scan(&start, &body); err != nil {
				return 0, err
			}
			off := pos - start
			if off < 0 || off >= int64(len(body)) {
				return 0, errTailMissing
			}
			part := body[off:min(int64(len(body)), end-start)]
			buf = append(buf, part...)
			pos += int64(len(part))
		}
		if err := rows.Err(); err != nil {
			return 0, err
		}
		if pos != end {
			if pos != r.pos {
				return 0, errTailMissing
			}
			next, err := r.db.compactedKey(r.ctx, r.key)
			if errors.Is(err, pgx.ErrNoRows) {
				return 0, errTailMissing
			}
			if err != nil {
				return 0, err
			}
			var rc io.ReadCloser
			var n int64
			if d2Key(next) {
				rc, n, err = r.db.redirectedD2(r.ctx, next, r.size, &byteSpan{pos, end - 1})
			} else {
				rc, n, err = r.db.openBody(r.ctx, next, &byteSpan{pos, end - 1})
			}
			if err != nil {
				return 0, err
			}
			defer rc.Close()
			if n != end-pos {
				return 0, errTailMissing
			}
			buf = buf[:n]
			if _, err := io.ReadFull(rc, buf); err != nil {
				return 0, err
			}
		}
		r.buf = buf
	}
	n := copy(p, r.buf)
	r.pos += int64(n)
	r.buf = r.buf[n:]
	return n, nil
}
