package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Account is what the account page and the export say about the account itself.
type Account struct {
	User       User
	CreatedAt  time.Time
	Identities []Identity
}

func (d *Store) Account(ctx context.Context, userID string) (Account, error) {
	if !validUUIDs(userID) || userID == AnonymousUserID {
		return Account{}, ErrNotFound
	}
	var account Account
	err := d.db.QueryRow(ctx, `
SELECT id, COALESCE(github_id, ''), login, name, avatar_url, created_at FROM users WHERE id = $1
`, userID).Scan(&account.User.ID, &account.User.GitHubID, &account.User.Login,
		&account.User.Name, &account.User.AvatarURL, &account.CreatedAt)
	if err != nil {
		return Account{}, translateNotFound(err)
	}
	if account.Identities, err = identities(ctx, d.db, userID); err != nil {
		return Account{}, err
	}
	return account, nil
}

// ExportResources returns every resource the account owns, oldest first.
func (d *Store) ExportResources(ctx context.Context, ownerID string) ([]Resource, error) {
	if !validUUIDs(ownerID) {
		return nil, ErrNotFound
	}
	rows, err := d.db.Query(ctx, `
SELECT `+resourceColumns+`
FROM resources r WHERE r.owner_id = $1 AND `+liveResource+` ORDER BY r.created_at, r.id
	`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("export resources: %w: %w", ErrInternal, err)
	}
	resources, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Resource, error) {
		return scanResource(row)
	})
	if err != nil {
		return nil, fmt.Errorf("export resources: %w: %w", ErrInternal, err)
	}
	return resources, nil
}

// EachExportVersion fixes the upper bound at the exported head. Release
// each page's database connection before opening any content (which may
// itself need a connection) or waiting for the download client.
func (d *Store) EachExportVersion(ctx context.Context, ownerID string, head Resource, fn func(Version) error) error {
	if !validUUIDs(ownerID, head.ID) {
		return ErrNotFound
	}
	const pageSize = 128
	page := make([]Version, 0, pageSize)
	var value Version
	var sameKey bool
	fields := append(versionFields(&value), &sameKey)
	after := 0
	for after+1 < head.Version {
		rows, err := d.db.Query(ctx, `
 SELECT `+versionColumns+`,r.sealed_key IS NOT DISTINCT FROM $6::bytea
 FROM resource_versions v JOIN resources r ON r.id=v.resource_id
 WHERE r.owner_id=$1 AND r.id=$2 AND `+liveResource+`
 AND v.version>$3 AND v.version<$4
 ORDER BY v.version LIMIT $5`, ownerID, head.ID, after, head.Version, pageSize, head.SealedKey)
		if err != nil {
			return fmt.Errorf("export versions: %w: %w", ErrInternal, err)
		}
		page = page[:0]
		for rows.Next() {
			if err := rows.Scan(fields...); err != nil {
				rows.Close()
				return err
			}
			if !sameKey {
				rows.Close()
				return ErrVersionConflict
			}
			page = append(page, value)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, v := range page {
			if err = fn(v); err != nil {
				return err
			}
			after = v.Number
		}
		if len(page) < pageSize {
			break
		}
	}
	return nil
}

// EachAccessLog streams the account's access log, oldest first.
func (d *Store) EachAccessLog(ctx context.Context, ownerID string, fn func(AccessLog) error) error {
	if !validUUIDs(ownerID) {
		return ErrNotFound
	}
	rows, err := d.db.Query(ctx, `
SELECT
  id, COALESCE(resource_id::text, ''), resource_name, resource_file,
  COALESCE(link_id::text, ''), link_name, outcome, remote_ip, remote_addr,
  host, query, proto, user_agent, referer, forwarded, x_forwarded_for,
  cf_connecting_ip, cf_ray, content_length, tls, method, path, status,
  detail, hits, first_at, occurred_at, COALESCE(resource_version, 0),
  country, region, city
FROM access_logs WHERE owner_id = $1 ORDER BY occurred_at, id
`, ownerID)
	if err != nil {
		return fmt.Errorf("export access logs: %w: %w", ErrInternal, err)
	}
	defer rows.Close()
	for rows.Next() {
		var item AccessLog
		if err := rows.Scan(
			&item.ID, &item.ResourceID, &item.ResourceName, &item.ResourceFile,
			&item.LinkID, &item.LinkName, &item.Outcome, &item.RemoteIP, &item.RemoteAddr,
			&item.Host, &item.Query, &item.Proto, &item.UserAgent, &item.Referer,
			&item.Forwarded, &item.XForwardedFor, &item.CFConnectingIP, &item.CFRay,
			&item.ContentLength, &item.TLS, &item.Method, &item.Path, &item.Status,
			&item.Detail, &item.Hits, &item.FirstAt, &item.OccurredAt, &item.Version,
			&item.Location.Country, &item.Location.Region, &item.Location.City,
		); err != nil {
			return fmt.Errorf("export access logs: %w: %w", ErrInternal, err)
		}
		if err := fn(item); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("export access logs: %w: %w", ErrInternal, err)
	}
	return nil
}

// DeleteAccount removes the account and everything it owns: resources, their
// earlier versions, links, sessions, plan grants, pending quick-share claims
// and the access log all go with the user row, and the stored bodies after it.
//
// The user row is locked first. Every write that adds or replaces a body takes
// the same lock in quotaGate, so one that was already running finishes before
// the resources are read here, and one that starts after finds no account and
// removes the object it wrote. Reading the keys any earlier could miss a body
// written in between and leave it in the bucket for good.
func (d *Store) DeleteAccount(ctx context.Context, userID string) error {
	if !validUUIDs(userID) || userID == AnonymousUserID {
		return ErrNotFound
	}
	var keys []string
	now := time.Now().UTC()
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(&locked); err != nil {
			return translateNotFound(err)
		}
		rows, err := tx.Query(ctx, `
DELETE FROM resource_versions WHERE resource_id IN (SELECT id FROM resources WHERE owner_id = $1)
RETURNING content_key`, userID)
		if err != nil {
			return fmt.Errorf("delete account history: %w: %w", ErrInternal, err)
		}
		if keys, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return fmt.Errorf("delete account history: %w: %w", ErrInternal, err)
		}
		rows, err = tx.Query(ctx, `DELETE FROM resources WHERE owner_id = $1 RETURNING content_key`, userID)
		if err != nil {
			return fmt.Errorf("delete account resources: %w: %w", ErrInternal, err)
		}
		current, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("delete account resources: %w: %w", ErrInternal, err)
		}
		keys = append(keys, current...)
		// Collect staged upload keys before deleting the user, and keep a
		// deferred cleanup entry in blob_garbage covering any still-valid
		// presigned URL lifetime so late or in-flight PUTs are swept too.
		rows, err = tx.Query(ctx, `
WITH removed AS (
  DELETE FROM staged_uploads WHERE owner_id = $1
  RETURNING staging_key, expires_at
), queued AS (
  INSERT INTO blob_garbage(key, since, not_before)
  SELECT staging_key, $2, expires_at
  FROM removed
  ON CONFLICT (key) DO UPDATE
    SET not_before = GREATEST(COALESCE(blob_garbage.not_before, EXCLUDED.not_before), EXCLUDED.not_before)
)
SELECT staging_key FROM removed
`, userID, now)
		if err != nil {
			return fmt.Errorf("delete account staged uploads: %w: %w", ErrInternal, err)
		}
		stagedKeys, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("delete account staged uploads: %w: %w", ErrInternal, err)
		}
		keys = append(keys, stagedKeys...)
		if _, err := tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID); err != nil {
			return fmt.Errorf("delete account: %w: %w", ErrInternal, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// The account is gone at this point whatever happens below. A body that
	// fails to delete costs storage, not correctness, and failing the request
	// would tell someone whose account no longer exists to try again.
	d.dropObjects(ctx, keys)
	return nil
}

// An export reads every body in the account, so it is rationed per account.
const (
	ExportLimit  = 2
	ExportWindow = 24 * time.Hour
)

// ExportAllowance is where an account stands against the export limit.
// NextAt is when the oldest export in the window leaves it, and is only
// meaningful when nothing remains.
type ExportAllowance struct {
	Remaining int
	NextAt    time.Time
}

// ErrExportLimit is returned when the account has used every export the
// window allows.
var ErrExportLimit = refusal("export limit reached")

func (d *Store) ExportAllowance(ctx context.Context, userID string, now time.Time) (ExportAllowance, error) {
	if !validUUIDs(userID) {
		return ExportAllowance{}, ErrNotFound
	}
	return exportAllowance(ctx, d.db, userID, now)
}

func exportAllowance(ctx context.Context, q storeQuerier, userID string, now time.Time) (ExportAllowance, error) {
	var used int
	var oldest pgtype.Timestamptz
	if err := q.QueryRow(ctx, `
SELECT COUNT(*), MIN(created_at) FROM account_exports WHERE user_id = $1 AND created_at > $2
`, userID, now.Add(-ExportWindow)).Scan(&used, &oldest); err != nil {
		return ExportAllowance{}, fmt.Errorf("read export allowance: %w: %w", ErrInternal, err)
	}
	allowance := ExportAllowance{Remaining: max(ExportLimit-used, 0)}
	if oldest.Valid {
		allowance.NextAt = oldest.Time.Add(ExportWindow)
	}
	return allowance, nil
}

// ReserveExport spends one export, or returns ErrExportLimit with the time the
// next one becomes available. The user row is locked so that two requests at
// once cannot both see the last remaining export.
func (d *Store) ReserveExport(ctx context.Context, userID string, now time.Time) (ExportAllowance, error) {
	if !validUUIDs(userID) {
		return ExportAllowance{}, ErrNotFound
	}
	var allowance ExportAllowance
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id FROM users WHERE id = $1 FOR UPDATE`, userID).Scan(&locked); err != nil {
			return translateNotFound(err)
		}
		var err error
		allowance, err = exportAllowance(ctx, tx, userID, now)
		if err != nil {
			return err
		}
		if allowance.Remaining == 0 {
			return ErrExportLimit
		}
		if _, err := tx.Exec(ctx, `INSERT INTO account_exports(id, user_id, created_at) VALUES($1, $2, $3)`, uuid.NewString(), userID, now); err != nil {
			return fmt.Errorf("record export: %w: %w", ErrInternal, err)
		}
		allowance.Remaining--
		return nil
	})
	return allowance, err
}
