package store

import (
	"context"
	"io"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

// Resolve a bounded window in one MVCC snapshot. A layout change can repack
// consecutive rows between windows without changing any logical offsets.
const d2Window = `
WITH root AS (
 SELECT * FROM d2_roots WHERE root=$1 AND base=$2
), pieces AS (
 SELECT b.pos+l.off_ AS pos,l.stream,l.lo,l.hi
 FROM root r JOIN d2_branch b USING(resource_id,root) JOIN d2_leaf l USING(resource_id,page)
 WHERE b.pos >= (SELECT max(pos) FROM d2_branch WHERE root=$1 AND pos<=least($3,r.base))
 AND b.pos<$4 AND b.pos+b.n>$3
 UNION ALL SELECT base,root,base,$5 FROM root WHERE $5>base
), spans AS (
 SELECT pos,stream,lo,greatest(lo,lo+$3-pos) x,least(hi,lo+$4-pos) y
 FROM pieces WHERE pos<$4 AND pos+hi-lo>$3
), parts AS (
 SELECT s.pos+greatest(g.lo,s.x)-s.lo p,greatest(g.lo,s.x)-g.lo off_,
 least(g.hi,s.y)-greatest(g.lo,s.x) n,g.body,g.pack,g.at_,g.resource_id
 FROM root r CROSS JOIN spans s CROSS JOIN LATERAL (
   SELECT * FROM d2_segments g WHERE g.stream=s.stream AND g.resource_id=r.resource_id
   AND g.lo >= (SELECT max(lo) FROM d2_segments WHERE resource_id=r.resource_id AND stream=s.stream AND lo<=s.x)
   AND g.lo<s.y AND g.hi>s.x ORDER BY g.lo LIMIT 512
 ) g
 ORDER BY p LIMIT 512
)
SELECT p,parts.n,substring(body FROM off_::int+1 FOR parts.n::int),
 coalesce(pack,''),at_+off_,coalesce(pk.n,0),coalesce(pk.digest,'')
 FROM parts LEFT JOIN d2_packs pk ON pk.resource_id=parts.resource_id AND pk.key=parts.pack
 ORDER BY p`

type d2Reader struct {
	token                string
	renew                time.Time
	query                storeQuerier
	d                    *Store
	ctx                  context.Context
	key                  string
	base, size, pos, end int64
	buf                  []byte
	last                 string
	cached               []byte
}

func (d *Store) openD2(ctx context.Context, key string, size, tail int64, span *byteSpan) (io.ReadCloser, int64, error) {
	r := &d2Reader{d: d, query: d.db, ctx: ctx, key: key, base: size - tail, size: size, end: size}
	if span != nil {
		r.pos, r.end = span.start, span.end+1
	}
	if size <= 0 || tail >= size || r.base <= 0 || tail < 0 || r.pos < 0 || r.end > size || r.pos >= r.end || size > maxAppendDocument {
		return nil, 0, errD2Corrupt
	}
	if err := r.fill(); err != nil {
		return nil, 0, err
	}
	// A single window is already detached from storage. Longer reads pin
	// this file without holding a database connection while the client waits.
	if int64(len(r.buf)) < r.end-r.pos {
		r.token = uuid.NewString()
		tag, err := d.db.Exec(ctx, `INSERT INTO d2_readers SELECT $1,resource_id,clock_timestamp()+interval '2 minutes'
    FROM d2_roots WHERE root=$2`, r.token, key)
		if err != nil {
			return nil, 0, err
		}
		if tag.RowsAffected() != 1 {
			return nil, 0, errD2Corrupt
		}
		r.renew = time.Now().Add(time.Minute)
	}
	return r, r.end - r.pos, nil
}

func (r *d2Reader) Close() error {
	if r.token == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), 2*time.Second)
	defer cancel()
	_, err := r.d.db.Exec(ctx, "DELETE FROM d2_readers WHERE token=$1", r.token)
	return err
}

func (r *d2Reader) Read(p []byte) (int, error) {
	if r.pos == r.end {
		return 0, io.EOF
	}
	if len(r.buf) == 0 {
		if r.token != "" && time.Now().After(r.renew) {
			tag, err := r.d.db.Exec(r.ctx, "UPDATE d2_readers SET until_at=clock_timestamp()+interval '2 minutes' WHERE token=$1 AND until_at>clock_timestamp()", r.token)
			if err != nil {
				return 0, err
			}
			if tag.RowsAffected() != 1 {
				return 0, errD2Corrupt
			}
			r.renew = time.Now().Add(time.Minute)
		}
		if err := r.fill(); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	r.pos += int64(n)
	return n, nil
}

type d2Pack struct {
	key  string
	size int64
	hash string
}

var d2Downloads = make(chan struct{}, 12)

func (d *Store) fetchPack(ctx context.Context, p d2Pack) ([]byte, error) {
	if p.size <= 0 || p.size > maxAppendDocument {
		return nil, errD2Corrupt
	}
	select {
	case d2Downloads <- struct{}{}:
		defer func() { <-d2Downloads }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	rc, n, err := d.blobs.Open(ctx, p.key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	if n != p.size {
		return nil, errD2Corrupt
	}
	b := make([]byte, n)
	_, err = io.ReadFull(rc, b)
	if err != nil {
		return nil, err
	}
	if p.hash != "" && contentSHA256(b) != p.hash {
		return nil, errD2Corrupt
	}
	return b, nil
}

func (r *d2Reader) fill() error {
	end := min(r.pos+256<<10, r.end)
	rows, err := r.query.Query(r.ctx, d2Window, r.key, r.base, r.pos, end, r.size)
	if err != nil {
		return err
	}
	defer rows.Close()
	type fragment struct {
		off int64
		to  []byte
	}
	type download struct {
		p     d2Pack
		parts []fragment
	}
	var jobs []*download
	byKey := map[string]*download{}
	buf := make([]byte, end-r.pos)
	pos := r.pos
	for rows.Next() {
		var start, n, off int64
		var body []byte
		var p d2Pack
		if err := rows.Scan(&start, &n, &body, &p.key, &off, &p.size, &p.hash); err != nil {
			return err
		}
		if start != pos || n <= 0 || n > end-pos {
			return errD2Corrupt
		}
		dest := buf[pos-r.pos : pos-r.pos+n]
		if p.key == "" {
			if int64(len(body)) != n {
				return errD2Corrupt
			}
			copy(dest, body)
		} else {
			if off < 0 || off > p.size-n {
				return errD2Corrupt
			}
			j := byKey[p.key]
			if j == nil {
				j = &download{p: p}
				byKey[p.key] = j
				jobs = append(jobs, j)
			}
			j.parts = append(j.parts, fragment{off, dest})
		}
		pos += n
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if pos == r.pos {
		return errD2Corrupt
	}
	group, ctx := errgroup.WithContext(r.ctx)
	group.SetLimit(4)
	var last []byte
	for i, j := range jobs {
		group.Go(func() error {
			b := r.cached
			if r.last != j.p.key {
				var err error
				b, err = r.d.fetchPack(ctx, j.p)
				if err != nil {
					return err
				}
			}
			for _, f := range j.parts {
				copy(f.to, b[f.off:])
			}
			if i == len(jobs)-1 {
				last = b
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	if last != nil {
		r.last, r.cached = jobs[len(jobs)-1].p.key, last
	}
	r.buf = buf[:pos-r.pos]
	return nil
}
