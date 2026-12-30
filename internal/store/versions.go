package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrVersionConflict marks a save made against a version that is no longer
// current: the content was saved from somewhere else in the meantime.
var ErrVersionConflict = errors.New("store: version conflict")

// VersionConflict says what the content moved on to. Nothing was written.
type VersionConflict struct {
	Current int
	At      time.Time
}

func (e *VersionConflict) Is(target error) bool { return target == ErrVersionConflict }

func (e *VersionConflict) Error() string {
	return fmt.Sprintf("此资源已在别处更新为 v%d", e.Current)
}

// SaveResult retains Trimmed for replay of legacy staged upload receipts.
type SaveResult struct {
	Version    int
	NewVersion bool
	Trimmed    int
}

func contentSHA256(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// currentContent is a resource's content as it stands under its row lock.
type currentContent struct {
	Key            string
	AppendBytes    int64
	Size           int64
	Type           string
	Encoding       string
	SHA256         string
	Version        int
	VersionAt      time.Time
	RestoredFrom   int
	VersionMessage string
	Name           string
	Filename       string
	FolderID       string
	SealedMeta     []byte
	Sealed         bool
	QuickShare     bool
	TakenDown      bool
}

// lockContentTx locks the resource row and reads its content. Everything that
// replaces content goes through here after quotaGate, so the version a save
// is checked against, the one it retires and the one it writes are the same.
func lockContentTx(ctx context.Context, tx pgx.Tx, ownerID, id string) (currentContent, error) {
	var current currentContent
	err := tx.QueryRow(ctx, `
SELECT content_key, append_bytes, content_size, content_type, content_encoding, content_sha256,
       version, COALESCE(version_at, updated_at), COALESCE(restored_from, 0), version_message, name, filename, COALESCE(folder_id::text, ''), sealed_meta,
       sealed_key IS NOT NULL, expires_at IS NOT NULL,taken_down_at IS NOT NULL
FROM resources WHERE id = $1 AND owner_id = $2 AND deleted_at IS NULL
FOR UPDATE
`, id, ownerID).Scan(&current.Key, &current.AppendBytes, &current.Size, &current.Type, &current.Encoding, &current.SHA256,
		&current.Version, &current.VersionAt, &current.RestoredFrom, &current.VersionMessage, &current.Name, &current.Filename, &current.FolderID, &current.SealedMeta,
		&current.Sealed, &current.QuickShare, &current.TakenDown)
	if err != nil {
		return currentContent{}, translateNotFound(err)
	}
	return current, nil
}

// retireTx files the current content as a version of its own. Its object is
// not copied: the key simply moves from the resource row to the history row,
// which is why a save no longer deletes the object it replaces.
func retireTx(ctx context.Context, tx pgx.Tx, id string, current currentContent, now time.Time) error {
	if current.Key == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `
INSERT INTO resource_versions(
  resource_id, version, content_key, content_size, content_type, content_encoding,
  content_sha256, restored_from, saved_at, replaced_at, filename, sealed_meta, append_bytes, version_message
)
VALUES($1, $2, $3, $4, $5, $6, $7, NULLIF($8, 0), $9, $10, $11, $12, $13, $14)
`, id, current.Version, current.Key, current.Size, current.Type, current.Encoding,
		current.SHA256, current.RestoredFrom, current.VersionAt, now, current.Filename, current.SealedMeta, current.AppendBytes, current.VersionMessage)
	if err != nil {
		return fmt.Errorf("keep version %d: %w: %w", current.Version, ErrInternal, err)
	}
	return nil
}

// dropObjects deletes objects no row points at any more. It runs after the
// commit that let go of them, detached from the request: once the rows are
// gone a client hanging up must not leave the objects behind. A failure costs
// storage, not correctness: the key is kept in blob_garbage and the prune
// tries it again.
func (d *Store) dropObjects(ctx context.Context, keys []string) {
	if len(keys) == 0 {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	var deleted, failed []string
	for _, key := range keys {
		if key == "" || inlineKey(key) || d2Key(key) {
			continue
		}
		if err := d.blobs.Delete(cleanupCtx, key); err != nil {
			fmt.Fprintf(os.Stderr, "delete object %s: %v\n", key, err)
			failed = append(failed, key)
		} else {
			deleted = append(deleted, key)
		}
	}
	recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelRecord()
	if len(deleted) > 0 {
		// Presigned staging keys can be written again until expiry.
		if _, err := d.db.Exec(recordCtx, `DELETE FROM blob_garbage WHERE key = ANY($1) AND not_before IS NULL`, deleted); err != nil {
			fmt.Fprintf(os.Stderr, "acknowledge deleted objects: %v\n", err)
		}
	}
	if len(failed) == 0 {
		return
	}
	if _, err := d.db.Exec(recordCtx, `
INSERT INTO blob_garbage(key, since) SELECT unnest($1::text[]), now()
ON CONFLICT (key) DO NOTHING
`, failed); err != nil {
		fmt.Fprintf(os.Stderr, "keep %d undeleted objects for the prune: %v\n", len(failed), err)
	}
}

// A failed COMMIT may still be running on PostgreSQL. Record its account
// with the candidate keys so the collector can wait for the writer's lock.
func (d *Store) dropPublishedOnError(ctx context.Context, ownerID string, rolledBack bool, keys ...string) {
	if rolledBack {
		d.dropObjects(ctx, keys)
		return
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_, err := d.db.Exec(recordCtx, `
INSERT INTO blob_garbage(key, since, wait_owner)
SELECT DISTINCT k, now(), $2::uuid FROM unnest($1::text[]) AS k WHERE k <> '' AND k NOT LIKE 'pg:%' AND k NOT LIKE 'd2:%'
ON CONFLICT (key) DO UPDATE SET wait_owner = EXCLUDED.wait_owner
`, keys, ownerID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "queue uncertain publication: %v\n", err)
	}
}

// SweepGarbage verifies and deletes blob_garbage entries that are currently
// eligible at now (not_before IS NULL or <= now). Safe to call concurrently
// with writers and periodic Prune.
func (d *Store) SweepGarbage(ctx context.Context, now time.Time) (int64, error) {
	conn, err := d.db.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Release()
	return d.retryGarbage(ctx, conn, now)
}

// retryGarbage only processes the keys it inspected. Every published key is
// unique. After its originating writer finishes, an unreferenced key cannot
// be published again. Object storage I/O can then run outside the SQL locks.
func (d *Store) retryGarbage(ctx context.Context, conn *pgxpool.Conn, now time.Time) (int64, error) {
	var total int64
	after := ""
	for {
		rows, err := conn.Query(ctx, `
SELECT key FROM blob_garbage WHERE key > $1 AND (not_before IS NULL OR not_before <= $2)
ORDER BY key LIMIT $3`, after, now, pruneBatch)
		if err != nil {
			return total, err
		}
		batch, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(batch) == 0 {
			return total, err
		}
		after = batch[len(batch)-1]
		var garbage []string
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			// This statement may block. Read references in the NEXT statement
			// so READ COMMITTED obtains a snapshot after all writers finish.
			if _, err := tx.Exec(ctx, `
SELECT id FROM users WHERE id IN (SELECT wait_owner FROM blob_garbage WHERE key = ANY($1))
ORDER BY id FOR UPDATE`, batch); err != nil {
				return err
			}
			// Serialize with transactions retiring a previously live candidate.
			if _, err := tx.Exec(ctx, `SELECT key FROM blob_garbage WHERE key = ANY($1) ORDER BY key FOR UPDATE`, batch); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `
WITH live AS (
  DELETE FROM blob_garbage g WHERE g.key = ANY($1)
    AND (EXISTS (SELECT 1 FROM resources r WHERE r.content_key = g.key)
      OR EXISTS (SELECT 1 FROM resource_versions v WHERE v.content_key = g.key)
      OR EXISTS (SELECT 1 FROM d2_packs p WHERE p.key=g.key))
  RETURNING g.key
)
SELECT g.key FROM blob_garbage g WHERE g.key = ANY($1)
  AND (g.not_before IS NULL OR g.not_before <= $2)
  AND NOT EXISTS (SELECT 1 FROM live WHERE live.key = g.key)`, batch, now)
			if err != nil {
				return err
			}
			garbage, err = pgx.CollectRows(rows, pgx.RowTo[string])
			return err
		})
		if err != nil {
			return total, err
		}
		var deleted []string
		for _, key := range garbage {
			if err := d.blobs.Delete(ctx, key); err == nil {
				deleted = append(deleted, key)
			}
		}
		if len(deleted) > 0 {
			tag, err := conn.Exec(ctx, `DELETE FROM blob_garbage WHERE key = ANY($1)
AND (not_before IS NULL OR not_before <= $2)`, deleted, now)
			if err != nil {
				return total, err
			}
			total += tag.RowsAffected()
		}
		if len(batch) < pruneBatch {
			return total, nil
		}
	}
}

const versionColumns = `v.resource_id, v.version, v.content_key, v.append_bytes, v.content_size, v.content_type, v.content_encoding,
       v.content_sha256, COALESCE(v.restored_from, 0), v.version_message, v.saved_at, v.replaced_at, v.filename, v.sealed_meta`

func scanVersion(row rowScanner) (Version, error) {
	var v Version
	err := row.Scan(versionFields(&v)...)
	return v, err
}

// Keep versionColumns and its scan targets together. Exports reuse these
// pointers across pages and append one key-consistency check.
func versionFields(v *Version) []any {
	return []any{&v.ResourceID, &v.Number, &v.ContentKey, &v.AppendBytes, &v.ContentSize, &v.ContentType, &v.ContentEncoding,
		&v.ContentSHA256, &v.RestoredFrom, &v.VersionMessage, &v.SavedAt, &v.ReplacedAt, &v.Filename, &v.SealedMeta}
}

// ListVersions returns a resource's earlier versions, newest first. The
// current content is not among them; it is the resource itself.
func (d *Store) ListVersions(ctx context.Context, ownerID, resourceID string) ([]Version, error) {
	return d.versionsBefore(ctx, ownerID, resourceID, nil, nil)
}

// VersionsBefore uses an exclusive upper bound. New writes cannot move a
// previously issued cursor, and deletes can leave gaps between results.
func (d *Store) VersionsBefore(ctx context.Context, ownerID, resourceID string, before, limit int) ([]Version, error) {
	if before < 1 || before > 1<<31-1 || limit < 1 || limit > 101 {
		return nil, ErrNotFound
	}
	return d.versionsBefore(ctx, ownerID, resourceID, before, limit)
}

func (d *Store) versionsBefore(ctx context.Context, ownerID, resourceID string, before, limit any) ([]Version, error) {
	if !validUUIDs(ownerID, resourceID) {
		return nil, ErrNotFound
	}
	params := []any{resourceID, ownerID, before, limit}
	clause := projectClause(ctx, &params)
	rows, err := d.db.Query(ctx, `
SELECT `+versionColumns+`
FROM resource_versions v JOIN resources r ON r.id = v.resource_id
WHERE v.resource_id = $1 AND r.owner_id = $2 AND r.deleted_at IS NULL AND ($3::int IS NULL OR v.version<$3)`+clause+`
ORDER BY v.version DESC LIMIT $4
`, params...)
	if err != nil {
		return nil, fmt.Errorf("list versions: %w: %w", ErrInternal, err)
	}
	versions, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Version, error) { return scanVersion(row) })
	if err != nil {
		return nil, fmt.Errorf("list versions: %w: %w", ErrInternal, err)
	}
	return versions, nil
}

// NextVersion returns the nearest newer retained version for the owner UI.
func (d *Store) NextVersion(ctx context.Context, owner, id string, number int) (int, error) {
	var next int
	err := d.db.QueryRow(ctx, `SELECT coalesce((SELECT min(version) FROM resource_versions WHERE resource_id=r.id AND version>$3),r.version)
 FROM resources r WHERE r.owner_id=$1 AND r.id=$2 AND r.deleted_at IS NULL`, owner, id, number).Scan(&next)
	return next, translateNotFound(err)
}

// HistoryCount is how many earlier versions a resource has.
func (d *Store) HistoryCount(ctx context.Context, ownerID, resourceID string) (int, error) {
	if !validUUIDs(ownerID, resourceID) {
		return 0, ErrNotFound
	}
	var count int
	err := d.db.QueryRow(ctx, `
SELECT COUNT(*) FROM resource_versions v JOIN resources r ON r.id = v.resource_id
WHERE v.resource_id = $1 AND r.owner_id = $2 AND r.deleted_at IS NULL
`, resourceID, ownerID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count versions: %w: %w", ErrInternal, err)
	}
	return count, nil
}

// VersionForOwner reads one earlier version of a resource the owner holds.
func (d *Store) VersionForOwner(ctx context.Context, ownerID, resourceID string, number int) (Version, error) {
	if !validUUIDs(ownerID, resourceID) || number <= 0 {
		return Version{}, ErrNotFound
	}
	params := []any{resourceID, ownerID, number}
	clause := projectClause(ctx, &params)
	v, err := scanVersion(d.db.QueryRow(ctx, `
SELECT `+versionColumns+`
FROM resource_versions v JOIN resources r ON r.id = v.resource_id
WHERE v.resource_id = $1 AND r.owner_id = $2 AND r.deleted_at IS NULL AND v.version = $3`+clause, params...))
	if err != nil {
		return Version{}, translateNotFound(err)
	}
	return v, nil
}

// RestoreVersion makes an earlier version's content current again, as a new
// version on top of the one it replaces. Nothing is rewritten: the version
// restored stays where it was, and the content it replaces joins the history,
// so a restore is undone by restoring again.
func (d *Store) RestoreVersion(ctx context.Context, ownerID, resourceID string, number int) (SaveResult, error) {
	return d.restoreVersion(ctx, ownerID, resourceID, number, 0, 0)
}

var (
	ErrRestoreTextOnly = errors.New("restore requires unencrypted text")
	ErrRestoreTooLarge = errors.New("version exceeds the current file size limit")
)

// RestoreTextVersion restores bytes without accepting replacement text from
// a client. Only the web owner flow may restore without a base or change type.
func (d *Store) RestoreTextVersion(ctx context.Context, ownerID, resourceID string, number, base int, maxBytes int64) (SaveResult, error) {
	if number < 1 || base <= number || base > 2147483647 {
		return SaveResult{}, ErrNotFound
	}
	return d.restoreVersion(ctx, ownerID, resourceID, number, base, maxBytes)
}

func (d *Store) restoreVersion(ctx context.Context, ownerID, resourceID string, number, base int, maxBytes int64) (SaveResult, error) {
	source, err := d.VersionForOwner(ctx, ownerID, resourceID, number)
	if err != nil {
		return SaveResult{}, err
	}
	resource, err := d.ResourceForOwner(ctx, ownerID, resourceID)
	if err != nil {
		return SaveResult{}, err
	}
	if err := refuseQuickShare(resource); err != nil {
		return SaveResult{}, err
	}
	if base != 0 {
		if resource.Sealed() || resource.Encrypted() || !TextLike(resource.ContentType) ||
			len(source.SealedMeta) != 0 || !TextLike(source.ContentType) {
			return SaveResult{}, ErrRestoreTextOnly
		}
		// A retry can only acknowledge the exact successor of the caller's
		// base. Never replay a restore over a subsequent edit or append.
		if resource.Version-1 == base && resource.RestoredFrom == number {
			return SaveResult{Version: resource.Version}, nil
		}
		if resource.Version != base {
			return SaveResult{}, &VersionConflict{Current: resource.Version, At: resource.VersionAt}
		}
		if source.ContentSize > maxBytes {
			return SaveResult{}, ErrRestoreTooLarge
		}
	}
	body, err := d.ReadVersion(ctx, source)
	if err != nil {
		return SaveResult{}, fmt.Errorf("read version %d: %w: %w", number, ErrInternal, err)
	}
	// The name stays unless it would misname what comes back, and the type is
	// read from the bytes under that name, the way a save reads it - not taken
	// from the row, which may predate what detection knows now.
	filename := resource.Filename
	if base == 0 {
		filename = RefitFilename(filename, source.Filename, body)
	}
	contentType, encoding := DetectContent(filename, body, source.ContentEncoding)
	if base != 0 && !TextLike(contentType) {
		return SaveResult{}, ErrRestoreTextOnly
	}
	// An encrypted version comes back as it is, with the name it had: the
	// service cannot read either, and needs to read neither.
	if resource.Sealed() {
		filename, contentType, encoding = "", SealedContentType, ""
	}
	sha := contentSHA256(body)
	if int64(len(body)) != source.ContentSize || source.ContentSHA256 != "" && source.ContentSHA256 != sha {
		if d2Key(source.ContentKey) {
			return SaveResult{}, errD2Corrupt
		}
		return SaveResult{}, fmt.Errorf("restore: source integrity check failed: %w", ErrInternal)
	}
	// D2 restores share the source ranges but start a fresh append stream.
	var key string
	if d2Key(source.ContentKey) {
		key = newRoot()
	} else {
		key, err = d.prepareBody(ctx, resourceID, contentType, encoding, body)
	}
	if err != nil {
		return SaveResult{}, err
	}
	now := time.Now().UTC()
	var result SaveResult
	rolledBack, err := d.withTxStatus(ctx, func(tx pgx.Tx) error {
		limit, usage, err := quotaGate(ctx, tx, ownerID, resourceID, now)
		if err != nil {
			return err
		}
		if err := checkProjectTx(ctx, tx, ownerID, resourceID); err != nil {
			return err
		}
		current, err := lockContentTx(ctx, tx, ownerID, resourceID)
		if err != nil {
			return err
		}
		// Gone between the read above and the lock: explicitly deleted.
		var sourceKey string
		if err := tx.QueryRow(ctx, `SELECT content_key FROM resource_versions WHERE resource_id = $1 AND version = $2 FOR UPDATE`,
			resourceID, number).Scan(&sourceKey); err != nil {
			return translateNotFound(err)
		}
		// Sealing or unsealing replaces every key without advancing version numbers.
		// Do not publish a body prepared under a different encryption state.
		if sourceKey != source.ContentKey || current.Version != resource.Version || current.Key != resource.ContentKey || current.Filename != resource.Filename || current.Sealed != resource.Sealed() {
			return &VersionConflict{Current: current.Version, At: current.VersionAt}
		}
		if base != 0 && (current.QuickShare || !TextLike(current.Type)) {
			return ErrRestoreTextOnly
		}
		if usage.StorageBytes+source.ContentSize > limit.StorageBytes {
			if project(ctx).FolderID != "" {
				return refusal("project storage limit reached")
			}
			return storageQuotaError(limit.StorageBytes, usage.StorageBytes, source.ContentSize)
		}
		if d2Key(source.ContentKey) {
			plan := splice{source: source.ContentKey, size: source.ContentSize, tail: source.AppendBytes, at: source.ContentSize}
			err = plan.publish(ctx, tx, ownerID, resourceID, key)
		} else {
			if d2Key(key) {
				n := int64(len(body))
				if err := d.checkWritePressure(ctx, tx, ownerID, d2ChunkCount(n), n, false); err != nil {
					return err
				}
			}
			err = publishBody(ctx, tx, ownerID, resourceID, key, body)
		}
		if err != nil {
			return err
		}
		if err := retireTx(ctx, tx, resourceID, current, now); err != nil {
			return err
		}
		result.Version = current.Version + 1
		result.NewVersion = true
		if _, err := tx.Exec(ctx, `
UPDATE resources
SET content_key = $1, content_size = $2, content_type = $3, content_encoding = $4, content_sha256 = $5,
    version = $6, version_at = $7, restored_from = $8, version_message = '', updated_at = $7, filename = $9,
    sealed_meta = COALESCE($12, sealed_meta)
WHERE id = $10 AND owner_id = $11
`, key, source.ContentSize, contentType, encoding, sha,
			result.Version, now, number, filename, resourceID, ownerID, source.SealedMeta); err != nil {
			return fmt.Errorf("restore version: %w: %w", ErrInternal, err)
		}
		if err := downgradeNonTextLinks(ctx, tx, resourceID, filename, contentType, encoding); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		d.dropPublishedOnError(ctx, ownerID, rolledBack, key)
		return SaveResult{}, err
	}
	return result, nil
}

// CopyVersion starts a new resource from an earlier version: its own content,
// its own links, its own history. It is how two variants that have to live
// side by side are kept, rather than as branches of one resource.
func (d *Store) CopyVersion(ctx context.Context, ownerID, resourceID string, number int, name string) (Resource, error) {
	source, err := d.VersionForOwner(ctx, ownerID, resourceID, number)
	if err != nil {
		return Resource{}, err
	}
	resource, err := d.ResourceForOwner(ctx, ownerID, resourceID)
	if err != nil {
		return Resource{}, err
	}
	// A copy would be a new resource, free of the takedown: one click around
	// it. The owner can still edit or delete what was taken down.
	if resource.TakenDown {
		return Resource{}, ErrCopyTakenDown
	}
	// Its encryption is bound to this resource; a copy is a new resource,
	// encrypted anew in the browser.
	if resource.Sealed() {
		return Resource{}, errSealedCopy
	}
	body, err := d.ReadVersion(ctx, source)
	if err != nil {
		return Resource{}, fmt.Errorf("read version %d: %w: %w", number, ErrInternal, err)
	}
	return d.createResourceInternal(ctx, ownerID, resource.FolderID, "", name, RefitFilename(resource.Filename, source.Filename, body), body, source.ContentEncoding, true)
}

// DeleteVersion removes one earlier version and its object for good - for a
// secret that was saved by mistake, the one way to be rid of it short of
// deleting the resource. The current content is not a version and cannot be
// removed here.
func (d *Store) DeleteVersion(ctx context.Context, ownerID, resourceID string, number int) error {
	if !validUUIDs(ownerID, resourceID) || number <= 0 {
		return ErrNotFound
	}
	var key string
	err := d.db.QueryRow(ctx, `
WITH locked AS (SELECT * FROM resources WHERE id=$1 AND owner_id=$2 AND deleted_at IS NULL FOR UPDATE)
DELETE FROM resource_versions v
USING locked r
WHERE v.resource_id = r.id AND v.resource_id = $1 AND r.owner_id = $2 AND r.deleted_at IS NULL AND v.version = $3
RETURNING v.content_key
`, resourceID, ownerID, number).Scan(&key)
	if err != nil {
		return translateNotFound(err)
	}
	d.dropObjects(ctx, []string{key})
	return nil
}

// ErrCopyTakenDown refuses a new resource made from one the operator took down.
var ErrCopyTakenDown = refusal("此资源已被下架，不能另存为新资源")

// LinkVersion is the version a live link last delivered.
type LinkVersion struct {
	LinkID   string
	LinkName string
	Version  int
}

// LastDelivered reports, for each live link of a resource, which version its
// most recent delivery carried. A link that has delivered nothing yet, or only
// before versions were recorded, is left out.
func (d *Store) LastDelivered(ctx context.Context, ownerID, resourceID string, now time.Time) ([]LinkVersion, error) {
	if !validUUIDs(ownerID, resourceID) {
		return nil, ErrNotFound
	}
	// One index probe per live link rather than a sort of the resource's
	// whole log: a machine polling every minute leaves a lot of rows.
	rows, err := d.db.Query(ctx, `
SELECT l.id::text, l.name, last.resource_version
FROM links l
JOIN resources r ON r.id = l.resource_id
CROSS JOIN LATERAL (
  SELECT a.resource_version FROM access_logs a
  WHERE a.link_id = l.id AND a.resource_version IS NOT NULL AND a.outcome = $4
  ORDER BY a.occurred_at DESC
  LIMIT 1
) last
WHERE l.resource_id = $1 AND r.owner_id = $2 AND r.deleted_at IS NULL
  AND l.revoked_at IS NULL AND (l.expires_at IS NULL OR l.expires_at > $3)
  AND (l.max_uses = 0 OR l.used_count < l.max_uses)
ORDER BY l.created_at, l.id
`, resourceID, ownerID, now, OutcomeSuccess)
	if err != nil {
		return nil, fmt.Errorf("last delivered: %w: %w", ErrInternal, err)
	}
	links, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (LinkVersion, error) {
		var link LinkVersion
		err := row.Scan(&link.LinkID, &link.LinkName, &link.Version)
		return link, err
	})
	if err != nil {
		return nil, fmt.Errorf("last delivered: %w: %w", ErrInternal, err)
	}
	return links, nil
}
