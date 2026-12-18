package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/blob"
)

func migrateBatch(t *testing.T, d *Store, to string, apply bool, limit, want int) {
	t.Helper()
	report, err := d.MigrateBodies(context.Background(), Migration{To: to, Apply: apply, Limit: limit})
	moved := 0
	if apply {
		moved = want
	}
	if err != nil || report.Moved != moved || report.Candidates != want {
		t.Fatalf("migration to %s: %+v %v", to, report, err)
	}
}

func TestLocalMigrationRoundTrip(t *testing.T) {
	db, u := localStorage(t, false)
	r, err := db.CreateResource(context.Background(), u.ID, "sample", "sample.md", []byte("hello 世界\r\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	migrationRoundTrip(t, db, u, r)
}

func TestMigrationRoundTrip(t *testing.T) {
	db, u, r := testDatabase(t)
	migrationRoundTrip(t, db, u, r)
}

func migrationRoundTrip(t *testing.T, db *Store, u User, r Resource) {
	ctx := context.Background()
	first, err := db.ReadContent(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	save(t, db, u, r, "second\n")
	before, _ := readCurrent(t, db, u, r.ID)
	usage, err := db.UsageForUser(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	link, err := db.CreateShare(ctx, u.ID, r.ID, "test", time.Hour, 1)
	if err != nil {
		t.Fatal(err)
	}
	migrateBatch(t, db, "inline", false, 10, 2)
	checkInlineRows(t, db, 0)
	migrateBatch(t, db, "inline", true, 1, 1)
	migrateBatch(t, db, "inline", true, 10, 1)
	migrateBatch(t, db, "inline", true, 10, 0)
	checkInlineRows(t, db, 2)
	if _, err = db.Prune(ctx, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	result, err := db.ConsumeToken(ctx, link.Token, RequestMeta{Method: "GET"}, time.Now())
	if err != nil || !result.Allowed || !inlineKey(result.Resource.ContentKey) {
		t.Fatalf("link: %v", err)
	}
	if got, err := db.ReadContent(ctx, result.Resource); err != nil || string(got) != "second\n" {
		t.Fatalf("shared content %q: %v", got, err)
	}
	if _, err = db.TrashResource(ctx, u.ID, r.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	migrateBatch(t, db, "object", false, 10, 2)
	migrateBatch(t, db, "object", true, 10, 2)
	migrateBatch(t, db, "object", true, 10, 0)
	checkInlineRows(t, db, 0)
	if _, err = db.RestoreResource(ctx, u.ID, r.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	after, got := readCurrent(t, db, u, r.ID)
	if after.Version != before.Version || after.ContentSHA256 != before.ContentSHA256 || got != "second\n" || inlineKey(after.ContentKey) {
		t.Fatal("head changed")
	}
	if now, err := db.UsageForUser(ctx, u.ID); err != nil || now != usage {
		t.Fatalf("quota changed: %+v %v", now, err)
	}
	if _, err = db.RestoreVersion(ctx, u.ID, r.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, got := readCurrent(t, db, u, r.ID); got != string(first) {
		t.Fatal("restored content differs")
	}
}

func TestMigrationConcurrentSave(t *testing.T) {
	db, u, r := testDatabase(t)
	db.blobs = &onOpenBlobs{Store: db.blobs, beforeOpen: func() { save(t, db, u, r, "edited") }}
	_, err := db.MigrateBodies(context.Background(), Migration{To: "inline", Apply: true, Limit: 1})
	if !errors.Is(err, errMigrationChanged) {
		t.Fatalf("expected stale snapshot, got %v", err)
	}
	checkInlineRows(t, db, 0)
	if _, got := readCurrent(t, db, u, r.ID); got != "edited" {
		t.Fatal("lost concurrent edit")
	}
	migrateBatch(t, db, "inline", true, 10, 2)
}

type corruptMigrationUpload struct{ blob.Store }

func (b corruptMigrationUpload) Put(ctx context.Context, key string, _ io.Reader, n int64) error {
	return b.Store.Put(ctx, key, bytes.NewReader(bytes.Repeat([]byte("!"), int(n))), n)
}

func TestMigrationRejectsCorruption(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	orig := db.blobs
	run := func(to string) {
		if _, err := db.MigrateBodies(ctx, Migration{To: to, Apply: true, Limit: 1}); err == nil {
			t.Fatal("corrupt body accepted")
		}
	}
	original, err := db.ReadContent(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if err := orig.Put(ctx, r.ContentKey, bytes.NewReader(bytes.Repeat([]byte("!"), len(original))), r.ContentSize); err != nil {
		t.Fatal(err)
	}
	run("inline")
	checkInlineRows(t, db, 0)
	if err := orig.Put(ctx, r.ContentKey, bytes.NewReader(original), r.ContentSize); err != nil {
		t.Fatal(err)
	}
	migrateBatch(t, db, "inline", true, 1, 1)
	db.blobs = corruptMigrationUpload{orig}
	run("object")
	checkInlineRows(t, db, 1)
	if _, got := readCurrent(t, db, u, r.ID); got != string(original) {
		t.Fatal("lost source")
	}
}

func TestMigrationSkipsIneligibleBodies(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	if _, _, err := db.CreateQuickShare(ctx, u.ID, "share.txt", []byte("text"), time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateResource(ctx, u.ID, "large", "big.md", bytes.Repeat([]byte("a"), maxInlineBytes+1), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SealResource(ctx, u.ID, r.ID, 1, sealedPart(1), nil, wrappedKey(1)); err != nil {
		t.Fatal(err)
	}
	migrateBatch(t, db, "inline", true, 100, 0)
	checkInlineRows(t, db, 0)
}

type expireUpload struct {
	blob.Store
	expire func()
}

func (e expireUpload) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if err := e.Store.Put(ctx, key, r, size); err != nil {
		return err
	}
	e.expire()
	return nil
}

func TestMigrationInterruptedUpload(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	migrateBatch(t, db, "inline", true, 1, 1)
	objects := db.blobs.(*memoryBlobs)
	db.blobs = expireUpload{objects, func() {
		tag, err := db.db.Exec(ctx, "UPDATE blob_garbage SET not_before=now()-interval '1 minute' WHERE not_before IS NOT NULL")
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("missing reservation: %v", err)
		}
	}}
	if _, err := db.MigrateBodies(ctx, Migration{To: "object", Apply: true, Limit: 1}); err == nil {
		t.Fatal("published expired upload")
	}
	db.blobs = objects
	if _, err := db.Prune(ctx, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	if objects.Count() != 0 {
		t.Fatal("unpublished object survived cleanup")
	}
	if _, got := readCurrent(t, db, u, r.ID); got != "answer=42\n" {
		t.Fatal("inline source lost")
	}
	migrateBatch(t, db, "object", true, 1, 1)
}

func TestMigrationRacesWithSeal(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	db.blobs = &sealDuringRead{Store: db.blobs, seal: func() {
		if _, err := db.SealResource(ctx, u.ID, r.ID, 1, sealedPart(1), nil, wrappedKey(1)); err != nil {
			t.Fatal(err)
		}
	}}
	if _, err := db.MigrateBodies(ctx, Migration{To: "inline", Apply: true, Limit: 1}); err == nil {
		t.Fatal("stale plaintext published")
	}
	checkInlineRows(t, db, 0)
	current, err := db.ResourceForOwner(ctx, u.ID, r.ID)
	if err != nil || !current.Sealed() {
		t.Fatalf("sealed head changed: %v", err)
	}
}

func TestLocalMigrationWithAppends(t *testing.T) {
	db, u := localStorage(t, false)
	ctx := context.Background()
	r, err := db.CreateResource(ctx, u.ID, "text", "text.md", []byte("base"), "")
	if err != nil {
		t.Fatal(err)
	}
	add := func(text string) {
		if _, err := db.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte(text), 1<<20); err != nil {
			t.Fatal(err)
		}
	}
	add(" plus")
	migrateBatch(t, db, "inline", true, 10, 1)
	checkInlineRows(t, db, 1)
	if _, got := readCurrent(t, db, u, r.ID); got != "base plus" {
		t.Fatal(got)
	}
	add(" again")
	save(t, db, u, r, "next")
	add(strings.Repeat("X", MaxAppendBytes))
	page, err := db.ReadIncrement(ctx, u.ID, r.ID, "", 4)
	if err != nil || page.Text != "next" {
		t.Fatal(page, err)
	}
	migrateBatch(t, db, "object", true, 10, 2)
	migrateBatch(t, db, "object", false, 10, 0)
	checkInlineRows(t, db, 0)
	var n int
	if err := db.db.QueryRow(ctx, "SELECT count(*) FROM content_appends").Scan(&n); err != nil || n != 0 {
		t.Fatalf("tail count %d %v", n, err)
	}
	if _, err := db.Prune(ctx, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	next, err := db.ReadIncrement(ctx, u.ID, r.ID, page.Cursor, MaxAppendBytes)
	if err != nil || next.Text != strings.Repeat("X", MaxAppendBytes) {
		t.Fatal("cursor invalidated", err)
	}
	if _, err := db.RestoreVersion(ctx, u.ID, r.ID, 3); err != nil {
		t.Fatal(err)
	}
	if _, got := readCurrent(t, db, u, r.ID); got != "base plus again" {
		t.Fatal(got)
	}
}
