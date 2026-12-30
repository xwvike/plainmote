package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Pack one eligible file at a time, adapting cooldown to backlog pressure and
// rotating across resources for fairness. Never hold a SQL lock over object IO.
func (d *Store) packD2(ctx context.Context) (int64, error) {
	_, n, err := d.packD2Excluding(ctx, nil)
	return n, err
}

func (d *Store) packD2Excluding(ctx context.Context, exclude []string) (string, int64, error) {
	var globalEntries, globalBytes int64
	if err := d.db.QueryRow(ctx, `SELECT coalesce(entries,0),coalesce(bytes,0) FROM d2_hot_usage WHERE scope=''`).Scan(&globalEntries, &globalBytes); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", 0, err
	}
	now := time.Now().UTC()
	normalCutoff := now.Add(-d2PackNormalCooldown)
	fastCutoff := now.Add(-d2PackFastCooldown)
	ageCutoff := now.Add(-24 * time.Hour)
	globalPressured := d2Pressured(globalEntries, globalBytes)
	globalElevated := globalPressured || globalBytes >= d2GlobalHotBytes/4 || globalEntries >= d2GlobalHotEntries/4
	// Under elevated deployment backlog, shorten the coalescing wait so
	// archival catches up before backpressure triggers.
	if globalPressured {
		normalCutoff, fastCutoff = now, now
	} else if globalElevated {
		normalCutoff = fastCutoff
	}
	acctWarnBytes, acctUrgentBytes := d2AccountHotBytes/2, (d2AccountHotBytes*3)/4
	acctWarnEntries, acctUrgentEntries := d2AccountHotEntries/2, (d2AccountHotEntries*3)/4
	// Include trashed, taken-down and suspended resources so hot segments in
	// any unsealed state can offload to object storage instead of wedging an
	// account or the deployment at the hot ceiling. Access/governance flags
	// remain untouched. When an account or the deployment is under pressure,
	// allow small files (<256 KiB) to pack immediately rather than waiting 24h.
	var id string
	var mode int
	err := d.db.QueryRow(ctx, `SELECT s.resource_id,
 CASE
  WHEN $6 OR coalesce(au.bytes,0)>=$9 OR coalesce(au.entries,0)>=$10 THEN 2
  WHEN coalesce(au.bytes,0)>=$7 OR coalesce(au.entries,0)>=$8
    OR sum(s.hi-s.lo) FILTER (WHERE s.created_at<=$2) >= $4 THEN 1
  ELSE 0
 END AS mode
 FROM d2_segments s JOIN resources r ON s.resource_id=r.id
 LEFT JOIN d2_hot_usage au ON au.scope=r.owner_id::text
 WHERE s.pack IS NULL
 AND ($5::uuid[] IS NULL OR NOT (s.resource_id = ANY($5::uuid[])))
 AND NOT EXISTS(SELECT FROM d2_pack_backoff x WHERE x.resource_id=s.resource_id AND x.until_at>clock_timestamp())
 AND r.sealed_key IS NULL
 AND (
   $6 OR coalesce(au.bytes,0)>=$9 OR coalesce(au.entries,0)>=$10
   OR s.created_at<=$2
 )
 GROUP BY s.resource_id,au.bytes,au.entries
 HAVING $6 OR coalesce(au.bytes,0)>=$9 OR coalesce(au.entries,0)>=$10
  OR ((coalesce(au.bytes,0)>=$7 OR coalesce(au.entries,0)>=$8) AND count(*) FILTER (WHERE s.created_at<=$2) > 0)
  OR (sum(s.hi-s.lo) FILTER (WHERE s.created_at<=$2) >= $4)
  OR (count(*) FILTER (WHERE s.created_at<=$1) >= 512)
  OR (sum(s.hi-s.lo) FILTER (WHERE s.created_at<=$1) >= 262144)
  OR (min(s.created_at) FILTER (WHERE s.created_at<=$1) < $3)
 ORDER BY (CASE WHEN $6 OR coalesce(au.bytes,0)>=$7 OR coalesce(au.entries,0)>=$8 THEN 0 ELSE 1 END),
   min(s.created_at),s.resource_id LIMIT 1`,
		normalCutoff, fastCutoff, ageCutoff, d2PackFastResourceBytes, exclude,
		globalPressured, acctWarnBytes, acctWarnEntries, acctUrgentBytes, acctUrgentEntries).Scan(&id, &mode)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	cutoff := normalCutoff
	switch mode {
	case 2:
		cutoff = now
	case 1:
		cutoff = fastCutoff
	}
	n, err := d.packD2Resource(ctx, id, cutoff)
	if err != nil || n == 0 {
		// Skip an unavailable object or busy resource on the next pass.
		record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, deferErr := d.db.Exec(record, `INSERT INTO d2_pack_backoff SELECT id,clock_timestamp()+interval '10 minutes' FROM resources WHERE id=$1
 ON CONFLICT(resource_id) DO UPDATE SET until_at=excluded.until_at`, id)
		err = errors.Join(err, deferErr)
	}
	return id, n, err
}

func (d *Store) packD2Resource(ctx context.Context, id string, cutoff time.Time) (int64, error) {
	rows, err := d.db.Query(ctx, `WITH candidates AS MATERIALIZED (
  SELECT stream,lo,hi FROM d2_segments WHERE resource_id=$1
   AND pack IS NULL AND created_at<=$2
   ORDER BY created_at,stream,lo LIMIT 2048
 ), batch AS (
  SELECT stream,lo,sum(hi-lo) OVER(ORDER BY stream,lo) bytes FROM candidates
 )
 SELECT s.stream,s.lo,s.body,s.digest=sha256(s.body) FROM batch b JOIN d2_segments s USING(stream,lo)
 WHERE s.resource_id=$1 AND (b.bytes<=1048576 OR b.bytes=s.hi-s.lo)
 ORDER BY s.stream,s.lo`, id, cutoff)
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
		var valid bool
		if err := rows.Scan(&stream, &start, &b, &valid); err != nil {
			rows.Close()
			return 0, err
		}
		if !valid {
			rows.Close()
			return 0, errD2Corrupt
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
	hashes := d2BlockHashes(data)
	err = d.withTx(ctx, func(tx pgx.Tx) error {
		var ownerID string
		if err := tx.QueryRow(ctx, "SELECT owner_id::text FROM resources WHERE id=$1 AND sealed_key IS NULL FOR UPDATE SKIP LOCKED", id).Scan(&ownerID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE d2_gc SET ticket=gen_random_uuid() WHERE resource_id=$1", id); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM blob_garbage WHERE key=$1 AND not_before>clock_timestamp()`, p.key)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errMigrationChanged
		}
		if _, err = tx.Exec(ctx, "INSERT INTO d2_packs(resource_id,key,n,digest,block_hashes) VALUES($1,$2,$3,$4,$5)", id, p.key, p.size, p.hash, hashes); err != nil {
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
    INSERT INTO d2_segments(resource_id,stream,lo,hi,pack,at_,mapping,owner_id)
    SELECT $1,stream,min(lo),max(lo+n),$5,min(off_),
      d2_mapping($1,stream,min(lo),max(lo+n),$5,min(off_)::bigint),$6::uuid
    FROM parts GROUP BY stream,lo-off_`, id, streams, starts, chunks, p.key, ownerID)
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
 LEFT JOIN d2_needed($1,$2) n ON n.stream=s.stream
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
	err = d.db.QueryRow(ctx, d2Partial, id, true).Scan(&p.key, &p.size, &p.hash)
	if err == nil {
		data, err = d.fetchPack(ctx, p)
		if err != nil {
			return err
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	// Sweep tentatively. Other transactions see the old layout until commit.
	// The head identifies appends/edits, the ticket covers retirements and
	// repacking without a head change. Never publish on a stale generation.
	err = d.withTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			return err
		}
		var ok bool
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended($1,92017))", id).Scan(&ok); err != nil || !ok {
			return err
		}
		var version int
		var key, ticket string
		err := tx.QueryRow(ctx, `SELECT r.version,r.content_key,g.ticket
 FROM resources r JOIN d2_gc g ON g.resource_id=r.id WHERE r.id=$1
 AND NOT EXISTS(SELECT FROM d2_readers WHERE resource_id=r.id AND until_at>clock_timestamp())`, id).Scan(&version, &key, &ticket)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Lock only for the visibility change. The lease check must be a
		// separate READ COMMITTED statement after acquiring the resource lock.
		finish := func(more bool) error {
			err := tx.QueryRow(ctx, `SELECT true FROM resources r JOIN d2_gc g ON g.resource_id=r.id
 WHERE r.id=$1 AND r.version=$2 AND r.content_key=$3 AND g.ticket=$4 FOR UPDATE OF r,g SKIP LOCKED`, id, version, key, ticket).Scan(&ok)
			if errors.Is(err, pgx.ErrNoRows) {
				return errMigrationChanged
			}
			if err != nil {
				return err
			}
			if err = tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM d2_readers WHERE resource_id=$1 AND until_at>clock_timestamp())`, id).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return errMigrationChanged
			}
			if !more {
				_, err = tx.Exec(ctx, "DELETE FROM d2_gc WHERE resource_id=$1", id)
			}
			return err
		}
		if err = tx.QueryRow(ctx, "SELECT d2_intact($1)", id).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return errD2Corrupt
		}
		// Remove parents before children. A partial sweep must leave every
		// remaining branch structurally valid for the next integrity check.
		const batch = 8192
		for _, q := range []string{
			`DELETE FROM d2_roots WHERE root IN (SELECT d.root FROM d2_roots d WHERE resource_id=$1
  AND NOT EXISTS(SELECT FROM resources WHERE content_key=d.root)
  AND NOT EXISTS(SELECT FROM resource_versions WHERE content_key=d.root) LIMIT $2)`,
			`WITH live AS MATERIALIZED (SELECT node FROM d2_live_nodes($1)), candidates AS (
 SELECT p.node FROM d2_nodes p WHERE resource_id=$1 AND NOT EXISTS(SELECT FROM live WHERE node=p.node)
 ORDER BY p.node DESC LIMIT $2)
 DELETE FROM d2_nodes WHERE resource_id=$1 AND node IN(SELECT node FROM candidates)`,
		} {
			tag, err := tx.Exec(ctx, q, id, batch)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == batch {
				return finish(true)
			}
		}
		if len(data) > 0 {
			// Match immutable pack ID. If reclaimed by another worker, this is a no-op.
			if _, err := tx.Exec(ctx, `UPDATE d2_segments SET body=substring($3::bytea FROM at_::int+1 FOR (hi-lo)::int),digest=sha256(substring($3::bytea FROM at_::int+1 FOR (hi-lo)::int)),pack=NULL,at_=0,mapping=NULL
    WHERE resource_id=$1 AND pack=$2`, id, p.key, data); err != nil {
				return err
			}
		}
		for _, q := range []string{
			`WITH needed AS MATERIALIZED (SELECT * FROM d2_needed($1,false)), dead AS (
     SELECT pack FROM d2_segments s LEFT JOIN needed n USING(stream) WHERE s.resource_id=$1 AND pack IS NOT NULL
     GROUP BY pack HAVING NOT bool_or(coalesce(n.live && int8range(s.lo,s.hi),false)))
    DELETE FROM d2_segments WHERE resource_id=$1 AND pack IN(SELECT pack FROM dead)`,
			`DELETE FROM d2_packs p WHERE resource_id=$1 AND NOT EXISTS(SELECT FROM d2_segments WHERE pack=p.key)`,
			`WITH needed AS MATERIALIZED (SELECT * FROM d2_needed($1,false)), removed AS (
    DELETE FROM d2_segments s WHERE resource_id=$1 AND pack IS NULL AND NOT EXISTS(
    SELECT FROM needed n WHERE n.stream=s.stream AND n.live @> int8range(s.lo,s.hi))
    RETURNING stream,lo,hi,body,owner_id)
    INSERT INTO d2_segments(resource_id,stream,lo,hi,body,digest,owner_id)
    SELECT $1,s.stream,lower(span),upper(span),part,sha256(part),s.owner_id
    FROM removed s JOIN needed n USING(stream)
    CROSS JOIN LATERAL unnest(n.live * int8multirange(int8range(s.lo,s.hi))) span
    CROSS JOIN LATERAL (SELECT substring(body FROM (lower(span)-lo)::int+1 FOR (upper(span)-lower(span))::int) part) q`,
		} {
			if _, err := tx.Exec(ctx, q, id); err != nil {
				return err
			}
		}
		var more bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS (`+d2Partial+`)`, id, false).Scan(&more); err != nil {
			return err
		}
		return finish(more)
	})
	if errors.Is(err, errMigrationChanged) {
		return nil
	}
	return err
}

// d2PackGrace matches the 5-minute not_before window in d2_release_pack()
// that protects concurrent no-lease D2 reads. d2PackWakePad adds a small buffer
// before the delayed sweeper fires.
var (
	d2PackGrace   = 5 * time.Minute
	d2PackWakePad = 2 * time.Second
)

// Sealing replaces every retained version in a single transaction. No
// plaintext stream may be left waiting for asynchronous reachability GC.
func clearD2(ctx context.Context, tx pgx.Tx, id string) (int64, error) {
	var packs int64
	for _, table := range []string{"d2_roots", "d2_nodes", "d2_pack_backoff", "d2_segments", "d2_packs", "d2_gc"} {
		tag, err := tx.Exec(ctx, "DELETE FROM "+table+" WHERE resource_id=$1", id)
		if err != nil {
			return 0, err
		}
		if table == "d2_packs" {
			packs = tag.RowsAffected()
		}
	}
	return packs, nil
}

func (d *Store) MaintainD2(ctx context.Context) (packed int64, passErr error) {
	started := time.Now()
	// Only keep IDs for this bounded pass. The overview receives counts.
	var files map[string]struct{}
	defer func() { d.metrics.finishPass(started, len(files), packed, passErr) }()
	parent := ctx
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	if _, err := d.db.Exec(ctx, "DELETE FROM d2_pack_backoff WHERE until_at<=clock_timestamp()"); err != nil {
		return 0, err
	}
	if _, err := d.db.Exec(ctx, "DELETE FROM d2_readers WHERE until_at<=clock_timestamp()"); err != nil {
		return 0, err
	}
	// A damaged pack pending GC must not stop archival on healthy files.
	gcErr := d.collectD2(ctx)
	if !d.d2 {
		return 0, gcErr
	}
	packCtx, done := context.WithTimeout(parent, 45*time.Second)
	defer done()
	deadline := time.Now().Add(d2PackBudget)
	var total, roundBytes int64
	var packErr error
	var seen []string
	for batches := 0; batches < d2PackMaxBatches && time.Now().Before(deadline) && packCtx.Err() == nil; batches++ {
		id, n, err := d.packD2Excluding(packCtx, seen)
		if err != nil {
			packErr = err
			break
		}
		if id == "" {
			if len(seen) == 0 || roundBytes == 0 {
				break
			}
			// Every other eligible resource had a turn; start another round.
			seen, roundBytes = nil, 0
			batches--
			continue
		}
		seen = append(seen, id)
		roundBytes += n
		if n > 0 {
			if files == nil {
				files = make(map[string]struct{})
			}
			files[id] = struct{}{}
		}
		total += n
	}
	return total, errors.Join(gcErr, packErr)
}

func d2BlockHashes(data []byte) []byte {
	var hashes []byte
	for off := 0; off < len(data); off += d2Block {
		sum := sha256.Sum256(data[off:min(off+d2Block, len(data))])
		hashes = append(hashes, sum[:]...)
	}
	return hashes
}
