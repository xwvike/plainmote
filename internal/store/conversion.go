package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"
)

// StageConversion stores one transformed version without changing any
// published bytes. Only one candidate per version can be pending. A newer
// attempt invalidates the older batch and queues its object for cleanup.
func (d *Store) StageConversion(ctx context.Context, owner, id, batch string, base, number int, sealing bool, body, meta []byte, filename string) error {
	return d.StageConversionWithGate(ctx, owner, id, batch, base, number, sealing, body, meta, filename, nil)
}

// StageConversionWithGate checks admission after validating the owner, source
// version and payload, before reserving or uploading an object. The gate gets
// the canonical resource ID. Publication still rechecks the source under lock.
func (d *Store) StageConversionWithGate(ctx context.Context, owner, id, batch string, base, number int, sealing bool, body, meta []byte, filename string, gate func(resourceID string) error) error {
	if !validUUIDs(batch) || number <= 0 || number >= base || base > 1<<31-1 {
		return errSealedShape
	}
	r, err := d.ResourceForOwner(ctx, owner, id)
	if err != nil {
		return err
	}
	if r.Sealed() == sealing || r.TakenDown || r.QuickShare() || r.Version != base {
		return errSealedVersions
	}
	v, err := d.VersionForOwner(ctx, owner, id, number)
	if err != nil {
		return err
	}
	typ, encoding := SealedContentType, ""
	if sealing {
		if !validSealedContent(body) || !validSealedMeta(meta) {
			return errSealedShape
		}
		filename = ""
	} else {
		in, err := normalizeResourceInput(filename, filename, body, "")
		if err != nil {
			return err
		}
		typ, encoding, filename, meta = in.ContentType, in.Encoding, in.Filename, nil
	}
	// Allow expansion during legacy text transcoding, but do not turn a
	// one-byte historical version into an arbitrary large staging slot.
	if int64(len(body)) > 4*v.ContentSize+sealedHeaderBytes {
		return errSealedShape
	}
	if gate != nil {
		if err := gate(r.ID); err != nil {
			return err
		}
	}
	key, digest, err := d.uploadConversion(ctx, id, body)
	if err != nil {
		d.metrics.stageFailures.Add(1)
		return err
	}
	var replaced bool
	rolledBack, err := d.withTxStatus(ctx, func(tx pgx.Tx) error {
		h, err := lockContentTx(ctx, tx, owner, id)
		if err != nil {
			return err
		}
		if h.Key != r.ContentKey || h.Version != base || h.TakenDown || h.QuickShare || h.Sealed == sealing {
			return errSealedVersions
		}
		if err := renewConversion(ctx, tx, id, batch, number); err != nil {
			return err
		}
		superseded, err := tx.Exec(ctx, `UPDATE blob_garbage SET not_before=NULL WHERE key IN
    (SELECT key FROM conversion_parts WHERE resource_id=$1 AND version=$2)`, id, number)
		if err != nil {
			return err
		}
		replaced = superseded.RowsAffected() > 0
		tag, err := tx.Exec(ctx, `INSERT INTO conversion_parts(resource_id,version,batch,head,base,source,sealing,key,n,digest,typ,encoding,filename,meta)
 SELECT $1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14
 WHERE EXISTS(SELECT FROM resource_versions WHERE resource_id=$1 AND version=$2 AND content_key=$6)
 AND EXISTS(SELECT FROM blob_garbage WHERE key=$8 AND not_before>clock_timestamp())
 ON CONFLICT(resource_id,version) DO UPDATE SET batch=excluded.batch,head=excluded.head,base=excluded.base,source=excluded.source,
 sealing=excluded.sealing,key=excluded.key,n=excluded.n,digest=excluded.digest,typ=excluded.typ,encoding=excluded.encoding,
 filename=excluded.filename,meta=excluded.meta`, id, number, batch, h.Key, base, v.ContentKey, sealing, key, len(body), digest, typ, encoding, filename, meta)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errSealedVersions
		}
		return nil
	})
	if err != nil {
		d.metrics.stageFailures.Add(1)
		// On a definite rollback, the uploaded object was never attached to
		// conversion_parts; release its reservation for immediate sweeping.
		if rolledBack {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if tag, relErr := d.db.Exec(releaseCtx, `UPDATE blob_garbage SET not_before=NULL WHERE key=$1`, key); relErr == nil {
				if tag.RowsAffected() == 1 {
					d.metrics.stageReleased.Add(1)
				}
				d.scheduleGarbageSweep(0)
			}
		}
		return err
	}
	if replaced {
		d.scheduleGarbageSweep(0)
	}
	return nil
}

// The browser stages newest to oldest. Check the first reservation and the
// low watermark by index, so even a long history needs no batch scan on an
// ordinary upload. Only forward progress can extend the cleanup deadline.
func renewConversion(ctx context.Context, tx pgx.Tx, id, batch string, number int) error {
	var renew bool
	err := tx.QueryRow(ctx, `SELECT COALESCE((
 SELECT g.not_before < clock_timestamp()+interval '30 minutes'
 FROM blob_garbage g WHERE g.key=(
  SELECT key FROM conversion_parts WHERE resource_id=$1 AND batch=$2 ORDER BY version DESC LIMIT 1
 )),false) AND NOT EXISTS(
 SELECT FROM conversion_parts WHERE resource_id=$1 AND batch=$2 AND version<=$3
 )`, id, batch, number).Scan(&renew)
	if err != nil || !renew {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE blob_garbage g SET not_before=clock_timestamp()+interval '1 hour'
 FROM conversion_parts p WHERE p.resource_id=$1 AND p.batch=$2 AND p.key=g.key
 AND g.not_before>clock_timestamp()`, id, batch)
	return err
}

// The object may already exist even if PUT fails or the process dies. Never
// depend on a response or a browser abort to learn what needs collecting.
func (d *Store) uploadConversion(ctx context.Context, id string, body []byte) (string, string, error) {
	key := contentKey(id)
	digest := contentSHA256(body)
	if _, err := d.db.Exec(ctx, `INSERT INTO blob_garbage(key,since,not_before) VALUES($1,now(),clock_timestamp()+interval '1 hour')`, key); err != nil {
		return "", "", err
	}
	if err := d.blobs.Put(ctx, key, bytes.NewReader(body), int64(len(body))); err != nil {
		return "", "", fmt.Errorf("upload conversion: %w: %w", ErrInternal, err)
	}
	if err := d.checkedConversion(ctx, key, int64(len(body)), digest); err != nil {
		return "", "", err
	}
	return key, digest, nil
}

// Direct uploads (head and legacy multipart) have the same lifetime as
// staged versions. A rollback restores every reservation automatically.
func claimConversion(ctx context.Context, tx pgx.Tx, keys map[int]string) error {
	all := make([]string, 0, len(keys))
	for _, key := range keys {
		all = append(all, key)
	}
	tag, err := tx.Exec(ctx, `DELETE FROM blob_garbage WHERE key=ANY($1) AND not_before>clock_timestamp()`, all)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(len(all)) {
		return errSealedVersions
	}
	return nil
}

type conversionProof struct {
	count int
	sum   [sha256.Size]byte
}

// Bind the verified objects to all publication metadata, including the
// source keys. Fetch in bounded pages without holding a connection over I/O.
// Under the resource lock replay only the SQL scan. A restage, even in the
// same batch with an unchanged count, invalidates the proof.
func (d *Store) conversionManifest(ctx context.Context, q storeQuerier, id, batch string, verify bool) (conversionProof, error) {
	var proof conversionProof
	if batch == "" {
		return proof, nil
	}
	type item struct {
		version     int
		key         string
		size        int64
		digest      string
		fingerprint []byte
	}
	hash := sha256.New()
	after := 0
	for {
		rows, err := q.Query(ctx, `SELECT p.version,p.key,p.n,p.digest,sha256(convert_to(to_jsonb(p)::text,'UTF8'))
 FROM conversion_parts p JOIN blob_garbage g USING(key)
 WHERE p.resource_id=$1 AND p.batch=$2 AND p.version>$3 AND g.not_before>clock_timestamp()
 ORDER BY p.version LIMIT 128`, id, batch, after)
		if err != nil {
			return proof, err
		}
		page, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (item, error) {
			var v item
			err := row.Scan(&v.version, &v.key, &v.size, &v.digest, &v.fingerprint)
			return v, err
		})
		if err != nil {
			return proof, err
		}
		group, work := errgroup.WithContext(ctx)
		group.SetLimit(4)
		for _, v := range page {
			hash.Write(v.fingerprint)
			proof.count++
			after = v.version
			if verify {
				group.Go(func() error { return d.checkedConversion(work, v.key, v.size, v.digest) })
			}
		}
		if err := group.Wait(); err != nil {
			return proof, err
		}
		if len(page) < 128 {
			break
		}
	}
	if proof.count == 0 {
		return proof, errSealedVersions
	}
	copy(proof.sum[:], hash.Sum(nil))
	return proof, nil
}

// The body size limit is enforced by the web endpoint. Unlike D2 text, an
// encrypted version may exceed 10 MiB. Verify without buffering another copy.
func (d *Store) checkedConversion(ctx context.Context, key string, n int64, digest string) error {
	rc, size, err := d.blobs.Open(ctx, key)
	if err != nil {
		return err
	}
	defer rc.Close()
	if size != n {
		return errSealedShape
	}
	hash := sha256.New()
	got, err := io.Copy(hash, io.LimitReader(rc, n+1))
	if err != nil {
		return err
	}
	if got != n || hex.EncodeToString(hash.Sum(nil)) != digest {
		return errSealedShape
	}
	return nil
}

// The resource lock serializes history changes and stage replacements.
// Version triggers durably queue retired objects, even after a lost commit.
func (d *Store) publishConversion(ctx context.Context, tx pgx.Tx, id, batch string, h currentContent, proof conversionProof) error {
	locked, err := d.conversionManifest(ctx, tx, id, batch, false)
	if err != nil {
		return err
	}
	if locked != proof {
		return errSealedVersions
	}
	var count int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM resource_versions WHERE resource_id=$1", id).Scan(&count); err != nil {
		return err
	}
	if count != proof.count {
		return errSealedVersions
	}
	tag, err := tx.Exec(ctx, `UPDATE resource_versions v SET content_key=p.key,content_size=p.n,content_type=p.typ,
 content_encoding=p.encoding,content_sha256=p.digest,filename=p.filename,version_message='',sealed_meta=p.meta
 FROM conversion_parts p WHERE p.resource_id=$1 AND p.batch=$2 AND p.base=$3 AND p.head=$4 AND p.sealing=$5
 AND v.resource_id=p.resource_id AND v.version=p.version AND v.content_key=p.source`, id, batch, h.Version, h.Key, !h.Sealed)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(count) {
		return errSealedVersions
	}
	tag, err = tx.Exec(ctx, `DELETE FROM blob_garbage g USING conversion_parts p,resource_versions v
 WHERE v.resource_id=p.resource_id AND v.version=p.version AND v.content_key=p.key AND p.resource_id=$1 AND p.batch=$2 AND p.key=g.key AND g.not_before>clock_timestamp()`, id, batch)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != int64(count) {
		return errSealedVersions
	}
	return nil
}

// AbortConversion unpublishes only private reservations. Serialize against
// finalization so a lost HTTP response can never delete a committed object.
func (d *Store) AbortConversion(ctx context.Context, owner, id, batch string) error {
	if !validUUIDs(owner, id, batch) {
		return ErrNotFound
	}
	var keys []string
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		if _, err := lockContentTx(ctx, tx, owner, id); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `WITH discarded AS (
   DELETE FROM conversion_parts WHERE resource_id=$1 AND batch=$2 RETURNING key
  ) UPDATE blob_garbage SET not_before=NULL WHERE key IN(SELECT key FROM discarded) RETURNING key`, id, batch)
		if err != nil {
			return err
		}
		keys, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	if err != nil {
		return err
	}
	d.dropObjects(ctx, keys)
	return nil
}
