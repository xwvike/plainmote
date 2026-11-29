package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestDeletionQueueSurvivesCommitWithoutBlobCleanup(t *testing.T) {
	db, _, r := testDatabase(t)
	ctx := context.Background()
	// Simulate the process stopping after COMMIT, before its eager R2 delete.
	remove := func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "DELETE FROM resources WHERE id=$1", r.ID)
		return err
	}
	rollback := errors.New("roll back")
	err := db.withTx(ctx, func(tx pgx.Tx) error {
		if err := remove(tx); err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	assertQueued := func(want bool) {
		t.Helper()
		var queued bool
		if err := db.db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM blob_garbage WHERE key=$1)", r.ContentKey).Scan(&queued); err != nil || queued != want {
			t.Fatalf("queued=%v want=%v error=%v", queued, want, err)
		}
	}
	assertQueued(false)
	if err := db.withTx(ctx, remove); err != nil {
		t.Fatal(err)
	}
	assertQueued(true)
	if _, err := db.Prune(ctx, 0, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	assertQueued(false)
	if db.blobs.(*memoryBlobs).Count() != 0 {
		t.Fatal("deleted body survived collection")
	}
}

func TestReconcileIsReadOnly(t *testing.T) {
	db, user, r := testDatabase(t)
	ctx := context.Background()
	missing, err := db.CreateResource(ctx, user.ID, "missing", "missing.txt", []byte("data"), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.blobs.Delete(ctx, missing.ContentKey); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"unreferenced", "queued", r.ContentKey} {
		if err := db.blobs.Put(ctx, key, strings.NewReader("abc"), 3); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.db.Exec(ctx, "INSERT INTO blob_garbage(key,since) VALUES ('queued',now()),('already-absent',now())"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		result, err := db.Reconcile(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if result.Bucket != (ObjectTotals{3, 9}) || result.Unreferenced != (ObjectTotals{1, 3}) || result.Missing != (ObjectTotals{1, 4}) || result.SizeMismatches != 1 {
			t.Fatalf("unexpected reconciliation: %+v", result)
		}
	}
}
