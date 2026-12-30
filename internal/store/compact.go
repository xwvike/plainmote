package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// CompactAppends claims at most one immutable snapshot per minute across
// instances. Keep object I/O outside transactions. The final conditional
// update in moveBody is the publication barrier even after a lease expires.
func (d *Store) CompactAppends(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var last string
	err := d.db.QueryRow(ctx, `UPDATE append_sweep SET next_run=clock_timestamp()+interval '1 minute'
 WHERE next_run<=clock_timestamp() RETURNING last_key`).Scan(&last)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	// Bound the row probe by the threshold. Rotate past a failed object
	// instead of retrying it ahead of every other candidate.
	rows, err := d.db.Query(ctx, `
 WITH bodies AS (
 SELECT id,content_key,content_sha256,content_type,content_encoding,content_size,version,false AS history,append_bytes,version_at AS touched FROM resources WHERE append_bytes>0 AND content_key NOT LIKE 'd2:%'
 UNION ALL
 SELECT resource_id,content_key,content_sha256,content_type,content_encoding,content_size,version,true,append_bytes,replaced_at FROM resource_versions WHERE append_bytes>0 AND content_key NOT LIKE 'd2:%' AND sealed_meta IS NULL
 )
 SELECT b.id,r.owner_id,b.content_key,b.content_sha256,b.content_type,b.content_encoding,b.content_size,b.version,b.history,b.append_bytes,true
 FROM bodies b JOIN resources r ON r.id=b.id JOIN users u ON u.id=r.owner_id
 WHERE r.owner_id<>$1 AND u.suspended_at IS NULL AND r.deleted_at IS NULL AND r.expires_at IS NULL
 AND r.taken_down_at IS NULL AND r.sealed_key IS NULL AND b.content_size BETWEEN 1 AND $2
 AND b.touched<=now()-interval '5 minutes'
 AND (b.append_bytes>=262144 OR b.touched<=now()-interval '24 hours'
 OR EXISTS (SELECT FROM content_appends a WHERE a.content_key=b.content_key OFFSET 511 LIMIT 1))
 ORDER BY (b.content_key<=$3),b.content_key LIMIT 1`, AnonymousUserID, maxAppendDocument, last)
	if err != nil {
		return 0, err
	}
	ref, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[bodyRef])
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if _, err := d.db.Exec(ctx, "UPDATE append_sweep SET last_key=$1", ref.Key); err != nil {
		return 0, err
	}
	// Respect inline opt-in for small texts. Never upload small inline files
	// merely to reduce row count on installations using inline storage.
	ref.ToObject = !d.d2 && !(d.inlineText && ref.Size <= maxInlineBytes && TextLike(ref.Type) && ref.Encoding == defaultTextEncoding)
	if err := d.moveBodyTo(ctx, ref, true, d.d2); err != nil {
		if errors.Is(err, errMigrationChanged) || errors.Is(err, pgx.ErrNoRows) || errors.Is(err, ErrStorageBusy) {
			return 0, nil
		}
		return 0, err
	}
	return ref.Tail, nil
}
