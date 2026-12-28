// Command pmbackup runs independently of the stateless HTTP server.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"plainmote/internal/blob"
	"plainmote/internal/config"
	"plainmote/internal/store"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "pmbackup:", err)
		os.Exit(1)
	}
}

type target struct {
	dsn    string
	key    []byte
	bucket *blob.S3
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) != 2 || args[1] == "" || (args[0] != "create" && args[0] != "check" && args[0] != "restore") {
		return errors.New("usage: pmbackup create|check|restore DIRECTORY")
	}
	key, err := config.ParseTokenKey(os.Getenv("PLAINMOTE_TOKEN_KEY"))
	if err != nil {
		return err
	}
	a := archive(filepath.Clean(args[1]))
	var m manifest
	if args[0] != "create" {
		m, err = a.check(key)
		if err != nil {
			return err
		}
	}
	if args[0] != "check" {
		prefix := "PLAINMOTE_BLOB_"
		dsn := os.Getenv("DATABASE_URL")
		if args[0] == "restore" {
			prefix = "RESTORE_BLOB_"
			dsn = os.Getenv("RESTORE_DATABASE_URL")
		}
		if dsn == "" {
			return errors.New("missing database URL for selected operation")
		}
		bucket, err := blob.NewS3(blob.S3Config{
			Endpoint: os.Getenv(prefix + "ENDPOINT"), Bucket: os.Getenv(prefix + "BUCKET"),
			AccessKey: os.Getenv(prefix + "ACCESS_KEY"), SecretKey: os.Getenv(prefix + "SECRET_KEY"),
			Region: os.Getenv(prefix + "REGION"),
		})
		if err != nil {
			return err
		}
		t := target{dsn, key, bucket}
		if args[0] == "create" {
			m, err = t.create(ctx, a)
		} else {
			var removed int64
			var r store.VerificationReport
			removed, r, err = t.restore(ctx, a, m)
			if err == nil {
				fmt.Fprintf(out, "restored_resources=%d restored_bodies=%d expired_anonymous_removed=%d restored_sha256=%s\n", r.Resources, r.Bodies, removed, r.Digest)
			}
		}
		if err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "snapshot=%s objects=%d resources=%d bodies=%d links=%d skipped_anonymous=%d content_sha256=%s\n", m.Snapshot.UTC().Format(time.RFC3339Nano), len(m.Objects), m.Verified.Resources, m.Verified.Bodies, m.Verified.Links, m.SkippedAnonymous, m.Verified.Digest)
	return nil
}

func (t target) connect(ctx context.Context) (*pgx.Conn, error) {
	c, err := pgx.Connect(ctx, t.dsn)
	if err != nil {
		return nil, errors.New("cannot connect to PostgreSQL")
	}
	return c, nil
}

func (t target) create(ctx context.Context, dest archive) (manifest, error) {
	m := manifest{Format: 1}
	if _, err := os.Lstat(string(dest)); !errors.Is(err, os.ErrNotExist) {
		return m, errors.New("backup destination exists or is inaccessible")
	}
	parent := filepath.Dir(string(dest))
	tmp, err := os.MkdirTemp(parent, ".partial-")
	if err != nil {
		return m, err
	}
	defer os.RemoveAll(tmp)
	a := archive(tmp)
	db, err := t.connect(ctx)
	if err != nil {
		return m, err
	}
	defer db.Close(context.Background())
	err = pgx.BeginTxFunc(ctx, db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT transaction_timestamp()").Scan(&m.Snapshot); err != nil {
			return err
		}
		if err := dump(ctx, tx, t.dsn, a); err != nil {
			return err
		}
		m.Database, err = a.inspect("")
		if err != nil {
			return err
		}
		m.SkippedAnonymous, err = store.ExpiredPasteCount(ctx, tx, m.Snapshot)
		if err != nil {
			return err
		}
		err = store.BackupObjects(ctx, tx, m.Snapshot, func(k string, size int64) error {
			rc, n, e := t.bucket.Open(ctx, k)
			if e != nil {
				return fmt.Errorf("cannot read source object %d", len(m.Objects)+1)
			}
			defer rc.Close()
			if n != size || n < 0 {
				return errors.New("source object length mismatch")
			}
			if err := saveFile(a.object(k), func(w io.Writer) error {
				copied, err := io.Copy(w, rc)
				if err != nil || copied != n {
					return errors.New("incomplete object download")
				}
				return nil
			}); err != nil {
				return err
			}
			file, err := a.inspect(k)
			if err != nil {
				return err
			}
			m.Objects = append(m.Objects, file)
			return nil
		})
		if err != nil {
			return err
		}
		// Reassemble every version from the captured files, without a second R2 read.
		m.Verified, err = store.VerifyBackup(ctx, tx, t.key, a, m.Snapshot)
		return err
	})
	if err != nil {
		return m, err
	}
	if err = a.seal(m, t.key); err != nil {
		return m, err
	}
	if _, err = a.check(t.key); err != nil {
		return m, err
	}
	if err = ctx.Err(); err != nil {
		return m, err
	}
	if err = os.Rename(tmp, string(dest)); err != nil {
		return m, err
	}
	return m, syncDir(parent)
}

func (t target) restore(ctx context.Context, a archive, m manifest) (removed int64, report store.VerificationReport, err error) {
	db, err := t.connect(ctx)
	if err != nil {
		return
	}
	defer db.Close(context.Background())
	var empty bool
	err = db.QueryRow(ctx, `SELECT NOT EXISTS (
 SELECT FROM pg_namespace WHERE nspname NOT IN ('public','information_schema') AND left(nspname,3)<>'pg_'
 UNION ALL SELECT FROM pg_class WHERE relnamespace='public'::regnamespace
 UNION ALL SELECT FROM pg_proc WHERE pronamespace='public'::regnamespace
 UNION ALL SELECT FROM pg_type WHERE typnamespace='public'::regnamespace
 )`).Scan(&empty)
	if err != nil || !empty {
		return 0, report, errors.New("restore requires an empty database")
	}
	err = t.bucket.WalkObjects(ctx, func(string, int64) error { return errors.New("nonempty") })
	if err != nil {
		return 0, report, errors.New("restore requires an empty, listable bucket")
	}
	if err = restoreDB(ctx, t.dsn, a); err != nil {
		return
	}
	// No public server or collector may use this isolated target until success.
	err = pgx.BeginTxFunc(ctx, db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		baseline, e := store.VerifyBackup(ctx, tx, t.key, a, m.Snapshot)
		if e != nil || baseline != m.Verified {
			return errors.New("restored database does not match captured content")
		}
		var now time.Time
		if e = tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); e != nil || now.Before(m.Snapshot) {
			return errors.New("invalid restore clock")
		}
		removed, e = store.PruneRestoredPastes(ctx, tx, now)
		if e != nil {
			return e
		}
		// Never publish an expired anonymous object to the replacement bucket.
		report, e = store.VerifyBackup(ctx, tx, t.key, a, now)
		if e != nil {
			return e
		}
		return store.BackupObjects(ctx, tx, now, func(k string, size int64) error {
			f, e := os.Open(a.object(k))
			if e != nil {
				return e
			}
			defer f.Close()
			if e = t.bucket.PutNew(ctx, k, f, size); e != nil {
				return errors.New("restore upload failed, discard the isolated target")
			}
			return nil
		})
	})
	if err != nil {
		return
	}
	readback, e := store.VerifyStorage(ctx, t.dsn, t.key, t.bucket, store.Verification{})
	if e != nil || readback != report {
		return 0, report, errors.New("restore readback failed, discard the isolated target")
	}
	return
}
