package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func ageTail(t *testing.T, d *Store, r Resource, age string) {
	t.Helper()
	ctx := context.Background()
	if _, err := d.db.Exec(ctx, "UPDATE resources SET version_at=now()-$1::interval WHERE id=$2", age, r.ID); err != nil {
		t.Fatal(err)
	}
	resetSweep(t, d)
}
func resetSweep(t *testing.T, d *Store) {
	t.Helper()
	if _, err := d.db.Exec(context.Background(), "UPDATE append_sweep SET next_run='-infinity'"); err != nil {
		t.Fatal(err)
	}
}
func sweep(t *testing.T, d *Store, want int64) {
	t.Helper()
	if got, err := d.CompactAppends(context.Background()); err != nil || got != want {
		t.Fatalf("merged %d want %d: %v", got, want, err)
	}
}

func TestCompactAppends(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	id := uuid.NewString()
	add := func(key string) AppendResult {
		a, err := db.AppendResource(ctx, u.ID, r.ID, key, []byte("你好"), maxAppendDocument)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	add(id)
	sweep(t, db, 0)
	ageTail(t, db, r, "6 minutes")
	sweep(t, db, 0)
	ageTail(t, db, r, "25 hours")
	page, err := db.ReadIncrement(ctx, u.ID, r.ID, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	link, err := db.CreateShare(ctx, u.ID, r.ID, "read", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	before, want := readCurrent(t, db, u, r.ID)
	db.inlineText = true
	var wg sync.WaitGroup
	var results [8]int64
	for i := range results {
		wg.Go(func() {
			got, err := db.CompactAppends(ctx)
			if err != nil {
				t.Error(err)
			}
			results[i] = got
		})
	}
	wg.Wait()
	var total int64
	for _, n := range results {
		total += n
	}
	head, got := readCurrent(t, db, u, r.ID)
	if total != 6 || head.AppendBytes != 0 || got != want || head.Version != before.Version || !head.UpdatedAt.Equal(before.UpdatedAt) || !inlineKey(head.ContentKey) || head.ContentSHA256 != contentSHA256([]byte(want)) {
		t.Fatal("unexpected merge", total, got)
	}
	if !add(id).Replayed {
		t.Fatal("duplicate append")
	}
	add(uuid.NewString())
	p, err := db.ReadIncrement(ctx, u.ID, r.ID, page.Cursor, 64)
	if err != nil || p.Text != "你好你好" {
		t.Fatal(p, err)
	}
	shared, err := db.ConsumeToken(ctx, link.Token, RequestMeta{Method: "GET"}, time.Now())
	if err != nil || !shared.Allowed {
		t.Fatal(err)
	}
	if content, err := db.ReadContent(ctx, shared.Resource); err != nil || string(content) != want+"你好" {
		t.Fatal(err)
	}
	save(t, db, u, r, "next")
	if _, err := db.db.Exec(ctx, "UPDATE resource_versions SET replaced_at=now()-interval '25 hours'"); err != nil {
		t.Fatal(err)
	}
	sweep(t, db, 0)
	resetSweep(t, db)
	sweep(t, db, 6)
	if _, err := db.RestoreVersion(ctx, u.ID, r.ID, 3); err != nil {
		t.Fatal(err)
	}
	if _, got := readCurrent(t, db, u, r.ID); got != want+"你好" {
		t.Fatal(got)
	}
}

func TestCompactConflictAndCorruption(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	part := strings.Repeat("X", 65536)
	add := func() {
		if _, err := db.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte(part), maxAppendDocument); err != nil {
			t.Fatal(err)
		}
	}
	for range 4 {
		add()
	}
	ageTail(t, db, r, "6 minutes")
	objects := db.blobs
	db.blobs = &onOpenBlobs{Store: objects, beforeOpen: add}
	sweep(t, db, 0)
	ageTail(t, db, r, "6 minutes")
	db.blobs = corruptMigrationUpload{objects}
	if _, err := db.CompactAppends(ctx); err == nil {
		t.Fatal("accepted corrupt upload")
	}
	db.blobs = objects
	if h, got := readCurrent(t, db, u, r.ID); h.AppendBytes != 5*65536 || got != "answer=42\n"+strings.Repeat(part, 5) {
		t.Fatal("lost append")
	}
	resetSweep(t, db)
	sweep(t, db, 5*65536)
	if _, err := db.Prune(ctx, 0, time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if stats, err := db.Reconcile(ctx); err != nil || stats.Bucket.Objects != 1 || stats.SizeMismatches != 0 {
		t.Fatal(stats, err)
	}
}

func TestCompactSkipsTrash(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	if _, err := db.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("x"), 1024); err != nil {
		t.Fatal(err)
	}
	ageTail(t, db, r, "25 hours")
	if _, err := db.TrashResource(ctx, u.ID, r.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	sweep(t, db, 0)
	if _, err := db.ResourceForOwner(ctx, u.ID, r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}
