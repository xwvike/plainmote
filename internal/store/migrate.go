package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"plainmote/internal/blob"
)

type Migration struct {
	ResourceID string
	After      string
	To         string
	Apply      bool
	Limit      int
}

type MigrationReport struct {
	Candidates int
	Bytes      int64
	Moved      int
}

type bodyRef struct {
	ID, Owner, Key, Hash, Type, Encoding string
	Size                                 int64
	Version                              int
	History                              bool
	Tail                                 int64
	ToObject                             bool
}

// MigrateBodies works on an initialized database in a maintenance window.
// Dry runs inspect metadata only. A new invocation skips committed moves.
func (d *Store) MigrateBodies(ctx context.Context, m Migration) (MigrationReport, error) {
	var report MigrationReport
	if (m.To != "inline" && m.To != "object" && m.To != "d2") || (m.ResourceID != "" && !validUUIDs(m.ResourceID)) || m.Limit < 1 || m.Limit > 1000 {
		return report, errors.New("invalid resource, destination (inline, object or d2) or limit (1..1000)")
	}
	// A failed source remains visible on a normal scan. Only an explicit
	// cursor can move past it and it cannot change the resource filter.
	var afterID string
	var afterVersion int64
	if m.After != "" {
		id, version, ok := strings.Cut(m.After, "/")
		n, err := strconv.ParseInt(version, 10, 32)
		if !ok || m.To != "d2" || !validUUIDs(id) || n <= 0 || err != nil || (m.ResourceID != "" && !strings.EqualFold(id, m.ResourceID)) {
			return report, errors.New("expected --after UUID/version in the selected D2 migration scope")
		}
		afterID, afterVersion = id, n
	}
	if m.To != "d2" {
		var active bool
		if err := d.db.QueryRow(ctx, "SELECT EXISTS(SELECT FROM d2_activation)").Scan(&active); err != nil {
			return report, err
		}
		if active || d.d2 {
			return report, errD2Permanent
		}
	}
	maxSize := int64(maxInlineBytes)
	if m.To == "d2" {
		maxSize = maxAppendDocument
	}
	rows, err := d.db.Query(ctx, `
 WITH bodies AS (
 SELECT id,content_key,content_sha256,content_type,content_encoding,content_size,version,false AS history,sealed_meta,append_bytes FROM resources
 UNION ALL
 SELECT resource_id,content_key,content_sha256,content_type,content_encoding,content_size,version,true,sealed_meta,append_bytes FROM resource_versions
 )
 SELECT b.id,r.owner_id,b.content_key,b.content_sha256,b.content_type,b.content_encoding,b.content_size,b.version,b.history,b.append_bytes,$1='object'
 FROM bodies b JOIN resources r ON r.id=b.id
 WHERE ($5='' OR b.id=NULLIF($5,'')::uuid)
 AND ($6='' OR (b.id,b.version)>(NULLIF($6,'')::uuid,$7::int))
 AND CASE WHEN $1<>'object' THEN
 b.content_key<>'' AND b.content_key NOT LIKE 'd2:%' AND ($1='d2' OR b.content_key NOT LIKE 'pg:%')
 AND r.owner_id<>$2 AND r.expires_at IS NULL AND r.deleted_at IS NULL AND r.taken_down_at IS NULL
 AND r.sealed_key IS NULL AND b.sealed_meta IS NULL
 AND b.content_size BETWEEN 1 AND $3 AND b.content_encoding='utf-8'
 AND (lower(split_part(b.content_type,';',1)) LIKE 'text/%' OR lower(split_part(b.content_type,';',1)) IN ('application/json','application/yaml','application/toml','application/xml'))
 ELSE b.content_key NOT LIKE 'd2:%' AND (b.content_key LIKE 'pg:%' OR b.append_bytes>0) END
 ORDER BY b.id,b.version LIMIT $4`, m.To, AnonymousUserID, maxSize, m.Limit, m.ResourceID, afterID, afterVersion)
	if err != nil {
		return report, err
	}
	refs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[bodyRef])
	if err != nil {
		return report, err
	}
	report.Candidates = len(refs)
	for _, ref := range refs {
		report.Bytes += ref.Size
	}
	if m.Apply {
		for _, ref := range refs {
			if err := d.moveBodyTo(ctx, ref, false, m.To == "d2"); err != nil {
				if m.To == "d2" {
					return report, fmt.Errorf("resource %s version %d (cursor %s/%d): %w", ref.ID, ref.Version, ref.ID, ref.Version, err)
				}
				return report, fmt.Errorf("resource %s version %d: %w", ref.ID, ref.Version, err)
			}
			report.Moved++
		}
	}
	return report, nil
}

func (d *Store) checkedBody(ctx context.Context, key string, ref bodyRef) ([]byte, error) {
	tail := int64(0)
	if key == ref.Key {
		tail = ref.Tail
	}
	if ref.Size <= 0 || ref.Size > maxAppendDocument {
		return nil, errors.New("invalid body size")
	}
	rc, _, err := d.openSnapshot(ctx, key, ref.Size, tail, nil)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	var buf bytes.Buffer
	buf.Grow(int(ref.Size) + 1)
	_, err = io.Copy(&buf, io.LimitReader(rc, ref.Size+1))
	b := buf.Bytes()
	if err != nil {
		return nil, err
	}
	if int64(len(b)) != ref.Size || ref.Hash != "" && contentSHA256(b) != ref.Hash {
		return nil, errors.New("body size or checksum mismatch")
	}
	return b, nil
}

var errD2Permanent = errors.New("D2 has been activated permanently, legacy migration is disabled")

var errMigrationChanged = errors.New("body changed during migration, rescan before retrying")

func (d *Store) moveBodyTo(ctx context.Context, ref bodyRef, online, toD2 bool) error {
	if d2Key(ref.Key) {
		return errD2Permanent
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	body, err := d.checkedBody(ctx, ref.Key, ref)
	if err != nil {
		return err
	}
	key := contentKey(ref.ID)
	if ref.ToObject {
		// Register before PUT so a killed worker leaves a recoverable key.
		// Claim the unexpired reservation in the same transaction as the switch.
		if _, err := d.db.Exec(ctx, `INSERT INTO blob_garbage(key,since,not_before)
 VALUES ($1,now(),now()+interval '1 hour')`, key); err != nil {
			return err
		}
		// Verify the complete object before retiring the database copy.
		if err = d.blobs.Put(ctx, key, bytes.NewReader(body), ref.Size); err != nil {
			d.dropObjects(ctx, []string{key})
			return err
		}
		got, err := d.checkedBody(ctx, key, ref)
		if err != nil || !bytes.Equal(got, body) {
			d.dropObjects(ctx, []string{key})
			if err != nil {
				return err
			}
			return errors.New("object readback differs")
		}
	} else {
		if !TextLike(ref.Type) || ref.Encoding != defaultTextEncoding || !utf8.Valid(body) {
			return errors.New("invalid UTF-8 text candidate")
		}
		if toD2 {
			key = newRoot()
		} else {
			key = inlinePrefix + key
		}
	}
	err = d.withTx(ctx, func(tx pgx.Tx) error {
		// Follow the same lock order as saves and uncertain-commit cleanup.
		var ok bool
		if online {
			if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout='500ms'"); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, "SELECT true FROM users WHERE id=$1 AND (NOT $2 OR suspended_at IS NULL) FOR UPDATE", ref.Owner, online).Scan(&ok); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT true FROM resources WHERE id=$1 AND owner_id=$2
 AND ($3 OR (deleted_at IS NULL AND expires_at IS NULL AND sealed_key IS NULL AND taken_down_at IS NULL)) FOR UPDATE`, ref.ID, ref.Owner, ref.ToObject && !online).Scan(&ok); err != nil {
			return err
		}
		if ref.ToObject {
			tag, err := tx.Exec(ctx, "DELETE FROM blob_garbage WHERE key=$1 AND not_before>clock_timestamp()", key)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return errors.New("object reservation expired")
			}
		}
		if toD2 {
			if _, err := tx.Exec(ctx, activateD2); err != nil {
				return err
			}
		} else {
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM d2_activation)").Scan(&ok); err != nil {
				return err
			}
			if ok {
				return errD2Permanent
			}
		}
		if online && toD2 {
			n := int64(len(body))
			if err := d2HotCheck(ctx, tx, ref.Owner, d2ChunkCount(n), n, false); err != nil {
				return err
			}
		}
		if err := publishBody(ctx, tx, ref.Owner, ref.ID, key, body); err != nil {
			return err
		}
		// Shadow read the private, uncommitted manifest before the CAS.
		if toD2 {
			reader := &d2Reader{query: tx, d: d, ctx: ctx, key: key, base: ref.Size, size: ref.Size, end: ref.Size}
			got, err := io.ReadAll(reader)
			if err != nil {
				return err
			}
			if !bytes.Equal(got, body) {
				return errD2Corrupt
			}
		}
		query := "UPDATE resources SET content_key=$1,content_sha256=$10 WHERE id=$2"
		if ref.History {
			query = "UPDATE resource_versions SET content_key=$1,content_sha256=$10 WHERE resource_id=$2"
		}
		tag, err := tx.Exec(ctx, query+` AND append_bytes=$9 AND version=$3 AND content_key=$4 AND content_size=$5 AND content_sha256=$6 AND content_type=$7 AND content_encoding=$8`,
			key, ref.ID, ref.Version, ref.Key, ref.Size, ref.Hash, ref.Type, ref.Encoding, ref.Tail, contentSHA256(body))
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errMigrationChanged
		}
		if toD2 {
			if err := redirectSnapshot(ctx, tx, ref.Key, key); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, "UPDATE blob_garbage SET not_before=clock_timestamp()+interval '24 hours' WHERE key=$1", ref.Key)
			return err
		}
		if ref.Tail > 0 && !d2Key(ref.Key) {
			if err := redirectSnapshot(ctx, tx, ref.Key, key); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE blob_garbage SET not_before=clock_timestamp()+interval '2 minutes' WHERE key=$1`, ref.Key); err != nil {
				return err
			}
		}
		return nil
	})
	// A rollback leaves the reservation for the collector. A commit removes
	// it and retires the old key through the standard trigger.
	return err
}

// RunMigration deliberately bypasses server startup. In particular, even
// opening a normal Store executes schema.sql, which would mutate a dry run.
func RunMigration(ctx context.Context, databaseURL string, objects blob.Store, m Migration) (MigrationReport, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return MigrationReport{}, errors.New("invalid migration database configuration")
	}
	if !m.Apply {
		cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return MigrationReport{}, err
	}
	defer pool.Close()
	var ready bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('inline_bodies') IS NOT NULL AND to_regclass('d2_nodes') IS NOT NULL AND to_regclass('d2_activation') IS NOT NULL AND
 (SELECT count(*) FROM pg_trigger WHERE tgrelid IN ('resources'::regclass,'resource_versions'::regclass)
 AND tgname IN ('queue_resource_replace','queue_version_replace') AND tgenabled IN ('O','A'))=2`).Scan(&ready); err != nil {
		return MigrationReport{}, err
	}
	if !ready {
		return MigrationReport{}, errors.New("initialize the D2-capable schema before migration")
	}
	d := Store{db: pool, blobs: objects}
	return d.MigrateBodies(ctx, m)
}
