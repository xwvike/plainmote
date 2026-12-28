package store

import (
	"context"
	"encoding/hex"
	"io"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"
)

// Resolve a bounded window in one MVCC snapshot. A layout change can repack
// consecutive rows between windows without changing any logical offsets.
const d2Window = `
WITH RECURSIVE root AS (
 SELECT * FROM d2_roots WHERE root=$1 AND base=$2
), walk(resource_id,node,pos) AS (
 SELECT resource_id,node,0::bigint FROM root WHERE $3<base
 UNION ALL
 SELECT w.resource_id,c.child,w.pos+c.off_ FROM walk w JOIN d2_nodes n USING(resource_id,node)
 CROSS JOIN LATERAL (VALUES (n.l,0::bigint,n.split),(n.r,n.split,n.n)) c(child,off_,stop)
 WHERE n.height>1 AND w.pos+c.stop>$3 AND w.pos+c.off_<$4
), pieces AS (
 SELECT w.pos,n.stream,n.lo,n.lo+n.n AS hi FROM walk w JOIN d2_nodes n USING(resource_id,node)
 WHERE n.height=1
 UNION ALL SELECT base,root,base,$5 FROM root WHERE $5>base
), spans AS (
 SELECT pos,stream,lo,greatest(lo,lo+$3-pos) x,least(hi,lo+$4-pos) y
 FROM pieces WHERE pos<$4 AND pos+hi-lo>$3
), parts AS (
 SELECT s.pos+greatest(g.lo,s.x)-s.lo p,greatest(g.lo,s.x)-g.lo off_,
 least(g.hi,s.y)-greatest(g.lo,s.x) n,CASE WHEN sha256(g.body)=g.digest THEN g.body END AS body,
 CASE WHEN g.mapping=d2_mapping(g.resource_id,g.stream,g.lo,g.hi,g.pack,g.at_) THEN g.pack END AS pack,
 g.at_,g.resource_id
 FROM root r CROSS JOIN spans s CROSS JOIN LATERAL (
   SELECT * FROM d2_segments g WHERE g.stream=s.stream AND g.resource_id=r.resource_id
   AND g.lo >= (SELECT max(lo) FROM d2_segments WHERE resource_id=r.resource_id AND stream=s.stream AND lo<=s.x)
   AND g.lo<s.y AND g.hi>s.x ORDER BY g.lo LIMIT 512
 ) g
 ORDER BY p LIMIT 512
)
SELECT p,parts.n,substring(body FROM off_::int+1 FOR parts.n::int),
 coalesce(pack,''),at_+off_,coalesce(pk.n,0),coalesce(pk.digest,''),
 CASE WHEN $4-$3<=65536 AND pk.n>65536 THEN
 substring(pk.block_hashes FROM (((at_+off_)/65536)*32)::int+1 FOR 32) END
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
	window               int64
	downloads            int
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
	// Even the most fragmented valid snapshot fits 512 bytes in one
	// query. Tiny ranges never need to write a lease.
	if r.end-r.pos <= 512 {
		if err := r.fill(); err != nil {
			return nil, 0, err
		}
		if int64(len(r.buf)) != r.end-r.pos {
			return nil, 0, errD2Corrupt
		}
		return r, r.end - r.pos, nil
	}
	// Register before resolving bytes. The resource lock serializes this
	// short transaction with GC. Never hold the lock during object I/O.
	r.token = uuid.NewString()
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		var id string
		if err := tx.QueryRow(ctx, `SELECT r.id FROM resources r JOIN d2_roots a ON r.id=a.resource_id
     WHERE a.root=$1 AND a.base=$2 FOR KEY SHARE OF r`, key, r.base).Scan(&id); err != nil {
			if err == pgx.ErrNoRows {
				return errD2Corrupt
			}
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO d2_readers SELECT $1,$2,clock_timestamp()+interval '2 minutes'
    WHERE EXISTS(SELECT FROM d2_heads($2) WHERE k=$3 AND sz>=$4)`, r.token, id, key, size)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errD2Corrupt
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	r.renew = time.Now().Add(time.Minute)
	if err := r.fill(); err != nil {
		r.Close()
		return nil, 0, err
	}
	if int64(len(r.buf)) == r.end-r.pos {
		r.Close()
		r.token = ""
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

const d2Block = 64 << 10

var d2Downloads = make(chan struct{}, 12)

func (d *Store) fetchPack(ctx context.Context, p d2Pack) ([]byte, error) {
	return d.fetchPackBytes(ctx, p, 0, p.size, p.hash)
}

// A small read can verify one aligned block without downloading a full pack.
// Whole-object reads and GC always verify the original pack digest.
func (d *Store) fetchPackBytes(ctx context.Context, p d2Pack, from, size int64, hash string) ([]byte, error) {
	if p.size <= 0 || p.size > maxAppendDocument || size <= 0 || from < 0 || from > p.size-size {
		return nil, errD2Corrupt
	}
	select {
	case d2Downloads <- struct{}{}:
		defer func() { <-d2Downloads }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var rc io.ReadCloser
	var n int64
	var err error
	if size == p.size {
		rc, n, err = d.blobs.Open(ctx, p.key)
	} else {
		rc, n, err = d.blobs.OpenRange(ctx, p.key, from, from+size-1)
	}
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	if n != size {
		return nil, errD2Corrupt
	}
	b := make([]byte, n)
	_, err = io.ReadFull(rc, b)
	if err != nil {
		return nil, err
	}
	if hash != "" && contentSHA256(b) != hash {
		return nil, errD2Corrupt
	}
	return b, nil
}

func (r *d2Reader) fill() error {
	if r.window == 0 {
		r.window = 256 << 10
	}
	end := min(r.pos+r.window, r.end)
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
		p         d2Pack
		parts     []fragment
		blockHash []byte
	}
	var jobs []*download
	byKey := map[string]*download{}
	buf := make([]byte, end-r.pos)
	pos := r.pos
	for rows.Next() {
		var start, n, off int64
		var body, blockHash []byte
		var p d2Pack
		if err := rows.Scan(&start, &n, &body, &p.key, &off, &p.size, &p.hash, &blockHash); err != nil {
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
				j = &download{p: p, blockHash: blockHash}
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
		if r.last != j.p.key {
			r.downloads++
		}
		group.Go(func() error {
			// Only a final window may bypass the full-pack cache.
			if pos == r.end && r.last != j.p.key && len(j.blockHash) == 32 {
				part := j.parts[0]
				start := part.off / d2Block * d2Block
				size := min(int64(d2Block), j.p.size-start)
				sameBlock := true
				for _, f := range j.parts {
					if f.off < start || f.off+int64(len(f.to)) > start+size {
						sameBlock = false
						break
					}
				}
				if sameBlock {
					b, err := r.d.fetchPackBytes(ctx, j.p, start, size, hex.EncodeToString(j.blockHash))
					if err != nil {
						return err
					}
					for _, f := range j.parts {
						copy(f.to, b[f.off-start:])
					}
					return nil
				}
			}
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
	if last != nil && pos < r.end {
		r.last, r.cached = jobs[len(jobs)-1].p.key, last
	}
	if pos == r.end {
		r.cached = nil
	}
	// When the fragment limit wins, avoid walking the rest of the same
	// dense subtree on every subsequent window.
	r.window = min(256<<10, 2*(pos-r.pos))
	r.buf = buf[:pos-r.pos]
	return nil
}

// A save already reads the old document for comparison. Use its observed
// cost, without a second read, to decide when to consolidate a small head.
func (d *Store) readForSplice(ctx context.Context, r Resource) ([]byte, int, error) {
	rc, _, err := d.openD2(ctx, r.ContentKey, r.ContentSize, r.AppendBytes, nil)
	if err != nil {
		return nil, 0, err
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	return body, rc.(*d2Reader).downloads, err
}
