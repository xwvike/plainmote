package store

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Pack one file at a time. Never hold a SQL lock over object IO. A failed
// publication leaves a durable reservation for the existing garbage worker.
func (d *Store) packD2(ctx context.Context) (int64, error) {
	var id string
	err := d.db.QueryRow(ctx, `SELECT s.resource_id FROM d2_segments s JOIN resources r ON s.resource_id=r.id
 JOIN users u ON u.id=r.owner_id
 WHERE s.pack IS NULL AND s.created_at<now()-interval '5 minutes'
 AND r.deleted_at IS NULL AND r.sealed_key IS NULL AND r.taken_down_at IS NULL AND u.suspended_at IS NULL
 GROUP BY s.resource_id
 HAVING min(s.created_at)<now()-interval '24 hours' OR count(*)>=512 OR sum(s.hi-s.lo)>=262144
 ORDER BY min(s.created_at),s.resource_id LIMIT 1`).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	rows, err := d.db.Query(ctx, `WITH candidates AS MATERIALIZED (
  SELECT stream,lo,hi FROM d2_segments WHERE resource_id=$1
   AND pack IS NULL AND created_at<now()-interval '5 minutes'
   ORDER BY created_at,stream,lo LIMIT 2048
 ), batch AS (
  SELECT stream,lo,sum(hi-lo) OVER(ORDER BY stream,lo) bytes FROM candidates
 )
 SELECT s.stream,s.lo,s.body FROM batch b JOIN d2_segments s USING(stream,lo)
 WHERE s.resource_id=$1 AND (b.bytes<=1048576 OR b.bytes=s.hi-s.lo)
 ORDER BY s.stream,s.lo`, id)
	if err != nil {
		return 0, err
	}
	var streams []string
	var starts []int64
	var chunks [][]byte
	var data []byte
	for rows.Next() {
		var stream string
		var start int64
		var b []byte
		if err := rows.Scan(&stream, &start, &b); err != nil {
			rows.Close()
			return 0, err
		}
		streams = append(streams, stream)
		starts = append(starts, start)
		chunks = append(chunks, b)
		data = append(data, b...)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(data) == 0 {
		return 0, nil
	}
	p := d2Pack{contentKey(id), int64(len(data)), contentSHA256(data)}
	if _, err = d.db.Exec(ctx, `INSERT INTO blob_garbage(key,since,not_before) VALUES ($1,now(),now()+interval '1 hour')`, p.key); err != nil {
		return 0, err
	}
	if err = d.blobs.Put(ctx, p.key, bytes.NewReader(data), p.size); err != nil {
		return 0, err
	}
	if _, err = d.fetchPack(ctx, p); err != nil {
		return 0, err
	}
	err = d.withTx(ctx, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, "SELECT true FROM resources WHERE id=$1 AND sealed_key IS NULL AND deleted_at IS NULL AND taken_down_at IS NULL FOR UPDATE SKIP LOCKED", id).Scan(&ok); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM blob_garbage WHERE key=$1 AND not_before>clock_timestamp()`, p.key)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errMigrationChanged
		}
		if _, err = tx.Exec(ctx, "INSERT INTO d2_packs VALUES($1,$2,$3,$4)", id, p.key, p.size, p.hash); err != nil {
			return err
		}
		tag, err = tx.Exec(ctx, `DELETE FROM d2_segments s USING unnest($2::text[],$3::bigint[],$4::bytea[]) t(stream,lo,b)
   WHERE s.resource_id=$1 AND s.stream=t.stream AND s.lo=t.lo AND s.body=t.b`, id, streams, starts, chunks)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != int64(len(chunks)) {
			return errMigrationChanged
		}
		// Coalesce contiguous runs. Historical high water marks can fall inside a run.
		_, err = tx.Exec(ctx, `WITH parts AS (
    SELECT stream,lo,octet_length(b) n, sum(octet_length(b)) OVER(ORDER BY i)-octet_length(b) off_
    FROM unnest($2::text[],$3::bigint[],$4::bytea[]) WITH ORDINALITY AS t(stream,lo,b,i))
    INSERT INTO d2_segments(resource_id,stream,lo,hi,pack,at_)
    SELECT $1,stream,min(lo),max(lo+n),$5,min(off_) FROM parts GROUP BY stream,lo-off_`, id, streams, starts, chunks, p.key)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errMigrationChanged) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return p.size, nil
}

// A partially live pack is rehydrated outside the transaction. Never delete
// shared bytes on a missing object, failed checksum or changed selection.
const d2Partial = `SELECT p.key,p.n,p.digest FROM d2_packs p JOIN d2_segments s ON s.pack=p.key
 LEFT JOIN d2_needed($1) n ON n.stream=s.stream
 WHERE p.resource_id=$1 GROUP BY p.key
 HAVING bool_or(coalesce(n.live && int8range(s.lo,s.hi),false))
 AND NOT bool_and(coalesce(n.live @> int8range(s.lo,s.hi),false))
 ORDER BY p.key LIMIT 1`

func (d *Store) collectD2(ctx context.Context) error {
	var id string
	err := d.db.QueryRow(ctx, `UPDATE d2_gc SET queued=clock_timestamp() WHERE resource_id=(
 SELECT resource_id FROM d2_gc ORDER BY queued LIMIT 1 FOR UPDATE SKIP LOCKED) RETURNING resource_id`).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var p d2Pack
	var data []byte
	err = d.db.QueryRow(ctx, d2Partial, id).Scan(&p.key, &p.size, &p.hash)
	if err == nil {
		data, err = d.fetchPack(ctx, p)
		if err != nil {
			return err
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return d.withTx(ctx, func(tx pgx.Tx) error {
		var ok bool
		err := tx.QueryRow(ctx, "SELECT true FROM resources WHERE id=$1 FOR UPDATE SKIP LOCKED", id).Scan(&ok)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err = tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM d2_readers WHERE resource_id=$1 AND until_at>clock_timestamp())`, id).Scan(&ok); err != nil || !ok {
			return err
		}
		if len(data) > 0 {
			// Match immutable pack ID. If reclaimed by another worker, this is a no-op.
			if _, err := tx.Exec(ctx, `UPDATE d2_segments SET body=substring($3::bytea FROM at_::int+1 FOR (hi-lo)::int),pack=NULL,at_=0
    WHERE resource_id=$1 AND pack=$2`, id, p.key, data); err != nil {
				return err
			}
		}
		for _, q := range []string{
			`DELETE FROM d2_roots d WHERE resource_id=$1 AND NOT EXISTS(SELECT FROM resources WHERE content_key=d.root)
   AND NOT EXISTS(SELECT FROM resource_versions WHERE content_key=d.root)`,
			`DELETE FROM d2_pages p WHERE resource_id=$1 AND NOT EXISTS(SELECT FROM d2_branch WHERE resource_id=$1 AND page=p.page)`,
			`WITH needed AS MATERIALIZED (SELECT * FROM d2_needed($1)), dead AS (
     SELECT pack FROM d2_segments s LEFT JOIN needed n USING(stream) WHERE s.resource_id=$1 AND pack IS NOT NULL
     GROUP BY pack HAVING NOT bool_or(coalesce(n.live && int8range(s.lo,s.hi),false)))
    DELETE FROM d2_segments WHERE resource_id=$1 AND pack IN(SELECT pack FROM dead)`,
			`DELETE FROM d2_packs p WHERE resource_id=$1 AND NOT EXISTS(SELECT FROM d2_segments WHERE pack=p.key)`,
			`WITH needed AS MATERIALIZED (SELECT * FROM d2_needed($1)), removed AS (
    DELETE FROM d2_segments s WHERE resource_id=$1 AND pack IS NULL AND NOT EXISTS(
    SELECT FROM needed n WHERE n.stream=s.stream AND n.live @> int8range(s.lo,s.hi))
    RETURNING stream,lo,hi,body)
    INSERT INTO d2_segments(resource_id,stream,lo,hi,body)
    SELECT $1,s.stream,lower(span),upper(span),substring(body FROM (lower(span)-lo)::int+1 FOR (upper(span)-lower(span))::int)
    FROM removed s JOIN needed n USING(stream)
    CROSS JOIN LATERAL unnest(n.live * int8multirange(int8range(s.lo,s.hi))) span`,
			`DELETE FROM d2_gc WHERE resource_id=$1 AND NOT EXISTS (` + d2Partial + `)`,
		} {
			if _, err := tx.Exec(ctx, q, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// Sealing replaces every retained version in a single transaction. No
// plaintext stream may be left waiting for asynchronous reachability GC.
func clearD2(ctx context.Context, tx pgx.Tx, id string) error {
	for _, table := range []string{"d2_roots", "d2_pages", "d2_segments", "d2_packs", "d2_gc"} {
		if _, err := tx.Exec(ctx, "DELETE FROM "+table+" WHERE resource_id=$1", id); err != nil {
			return err
		}
	}
	return nil
}

func (d *Store) MaintainD2(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if _, err := d.db.Exec(ctx, "DELETE FROM d2_readers WHERE until_at<=clock_timestamp()"); err != nil {
		return 0, err
	}
	// A damaged pack pending GC must not stop archival on healthy files.
	gcErr := d.collectD2(ctx)
	if !d.d2 {
		return 0, gcErr
	}
	n, packErr := d.packD2(ctx)
	return n, errors.Join(gcErr, packErr)
}
