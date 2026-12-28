package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/jackc/pgx/v5"

	"plainmote/internal/blob"
)

// VerifyBackup checks the archive against the same snapshot used for pg_dump.
// The raw dump can contain paste metadata awaiting the next cleanup pass.
func VerifyBackup(ctx context.Context, tx pgx.Tx, key []byte, objects blob.Store, at time.Time) (VerificationReport, error) {
	cipher, err := newTokenCipher(key)
	if err != nil {
		return VerificationReport{}, err
	}
	c := verifier{tx: tx, store: Store{blobs: objects, cipher: cipher}, digest: sha256.New(), cutoff: &at}
	if err := c.scan(ctx, Verification{}); err != nil {
		return VerificationReport{}, err
	}
	c.report.Digest = hex.EncodeToString(c.digest.Sum(nil))
	return c.report, nil
}

// BackupObjects visits only published object bases and whole packs. Staging,
// in-flight conversions, garbage and PG keys are not external dependencies.
func BackupObjects(ctx context.Context, tx pgx.Tx, at time.Time, visit func(string, int64) error) error {
	var d2 bool
	if err := tx.QueryRow(ctx, "SELECT to_regclass('d2_packs') IS NOT NULL").Scan(&d2); err != nil {
		return err
	}
	q := `WITH refs(id,k,n) AS (
 SELECT id, content_key, content_size-append_bytes FROM resources
 UNION ALL SELECT resource_id,content_key,content_size-append_bytes FROM resource_versions`
	if d2 {
		q += ` UNION ALL SELECT resource_id,key,n FROM d2_packs`
	}
	rows, err := tx.Query(ctx, q+`)
 SELECT DISTINCT k COLLATE "C",n FROM refs JOIN resources r USING(id)
 WHERE k<>'' AND k NOT LIKE 'pg:%' AND k NOT LIKE 'd2:%'
 AND NOT (`+expiredAnonymous("$1")+`) ORDER BY 1,2`, at)
	if err != nil {
		return err
	}
	var k string
	var n int64
	_, err = pgx.ForEachRow(rows, []any{&k, &n}, func() error { return visit(k, n) })
	return err
}

// PruneRestoredPastes is only for a disposable restore target before startup.
// Do not touch a signed-in owner's file just because its share expired.
func PruneRestoredPastes(ctx context.Context, tx pgx.Tx, at time.Time) (int64, error) {
	tag, err := tx.Exec(ctx, "DELETE FROM resources r WHERE "+expiredAnonymous("$1"), at)
	return tag.RowsAffected(), err
}

func ExpiredPasteCount(ctx context.Context, tx pgx.Tx, at time.Time) (int64, error) {
	var n int64
	err := tx.QueryRow(ctx, "SELECT count(*) FROM resources r WHERE "+expiredAnonymous("$1"), at).Scan(&n)
	return n, err
}
