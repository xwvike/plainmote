package store

import (
	"context"
	"errors"
	"io"
)

var errTailMissing = errors.New("append range is incomplete")

// Bound every read by the size of the selected revision, even if another
// append commits while the caller is reading. Never pin a database connection
// to a slow HTTP client or fetch the object for a tail-only range.
func (d *Store) openSnapshot(ctx context.Context, key string, size, tail int64, span *byteSpan) (io.ReadCloser, int64, error) {
	if tail == 0 {
		return d.openBody(ctx, key, span)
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
		return d.openBody(ctx, key, span)
	}
	suffix := &tailReader{db: d, ctx: ctx, key: key, pos: max(start, base), end: end}
	if start >= base {
		return io.NopCloser(suffix), end - start, nil
	}
	var prefix *byteSpan
	if start > 0 {
		prefix = &byteSpan{start, base - 1}
	}
	rc, n, err := d.openBody(ctx, key, prefix)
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

type tailReader struct {
	db       *Store
	ctx      context.Context
	key      string
	pos, end int64
	buf      []byte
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
			return 0, errTailMissing
		}
		r.buf = buf
	}
	n := copy(p, r.buf)
	r.pos += int64(n)
	r.buf = r.buf[n:]
	return n, nil
}
