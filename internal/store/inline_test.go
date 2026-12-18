package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"plainmote/internal/blob"
)

func checkInlineRows(t *testing.T, db *Store, want int) {
	t.Helper()
	var n, queued int
	if err := db.db.QueryRow(context.Background(), "SELECT count(*),(SELECT count(*) FROM blob_garbage WHERE key LIKE 'pg:%') FROM inline_bodies").Scan(&n, &queued); err != nil || n != want || queued != 0 {
		t.Fatalf("inline=%d want=%d queued=%d err=%v", n, want, queued, err)
	}
}

func TestInlineMixedHistory(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	db.inlineText = true
	small := bytes.Repeat([]byte("x"), maxInlineBytes)
	large := append(bytes.Clone(small), 'y')
	save := func(body []byte, base int) {
		t.Helper()
		if _, err := db.SaveResource(ctx, u.ID, r.ID, ResourceEdit{Name: "test", Filename: "test.txt", Content: body, BaseVersion: base}); err != nil {
			t.Fatal(err)
		}
	}
	save(small, 1)
	save(small, 2)
	checkInlineRows(t, db, 1)
	if db.blobs.(*memoryBlobs).Count() != 1 {
		t.Fatal("inline save uploaded an object")
	}
	if _, err := db.SaveResource(ctx, u.ID, r.ID, ResourceEdit{Name: "test", Filename: "test.txt", Content: []byte("stale"), BaseVersion: 1}); !errors.Is(err, ErrVersionConflict) {
		t.Fatal(err)
	}
	save(large, 2)
	checkInlineRows(t, db, 1)
	v, err := db.VersionForOwner(ctx, u.ID, r.ID, 2)
	if err != nil || !inlineKey(v.ContentKey) {
		t.Fatalf("expected inline history: %v", err)
	}
	db.inlineText = false
	reader, n, err := db.OpenVersionRange(ctx, v, maxInlineBytes-2, maxInlineBytes-1)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || n != 2 || string(data) != "xx" {
		t.Fatalf("range %q %d %v", data, n, err)
	}
	if _, err = db.RestoreVersion(ctx, u.ID, r.ID, 2); err != nil {
		t.Fatal(err)
	}
	current, err := db.ResourceForOwner(ctx, u.ID, r.ID)
	if err != nil || inlineKey(current.ContentKey) {
		t.Fatal("disabled mode should restore into object storage")
	}
	if got, err := db.ReadContent(ctx, current); err != nil || !bytes.Equal(got, small) {
		t.Fatal("restore changed content")
	}
	db.inlineText = true
	if _, err = db.RestoreVersion(ctx, u.ID, r.ID, 1); err != nil {
		t.Fatal(err)
	}
	checkInlineRows(t, db, 2)
	stats, err := db.Reconcile(ctx)
	if err != nil || stats.Missing.Objects != 0 || stats.Unreferenced.Objects != 0 || stats.Bucket.Objects != 3 {
		t.Fatalf("reconciliation %+v %v", stats, err)
	}
	if _, err := db.TrashResource(ctx, u.ID, r.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	checkInlineRows(t, db, 2)
	if err := db.PurgeResource(ctx, u.ID, r.ID); err != nil {
		t.Fatal(err)
	}
	checkInlineRows(t, db, 0)
	if db.blobs.(*memoryBlobs).Count() != 0 {
		t.Fatal("objects survived purge")
	}
}

func TestInlineSealAndDelete(t *testing.T) {
	db, u, _ := testDatabase(t)
	db.inlineText = true
	ctx := context.Background()
	r, err := db.CreateResource(ctx, u.ID, "note", "note.md", []byte("first"), "")
	if err != nil || !inlineKey(r.ContentKey) {
		t.Fatalf("inline create: %v", err)
	}
	if err = db.UpdateResource(ctx, u.ID, r.ID, r.Name, r.Filename, []byte("second"), ""); err != nil {
		t.Fatal(err)
	}
	checkInlineRows(t, db, 2)
	if _, err = db.SealResource(ctx, u.ID, r.ID, 2, sealedPart(1), map[int]SealedPart{1: sealedPart(2)}, wrappedKey(1)); err != nil {
		t.Fatal(err)
	}
	checkInlineRows(t, db, 0)
	if _, err = db.ReadContent(ctx, r); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("plaintext survived sealing: %v", err)
	}
	if _, err = db.CreateResource(ctx, u.ID, "another", "another.txt", []byte("abc"), ""); err != nil {
		t.Fatal(err)
	}
	if err = db.DeleteAccount(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	checkInlineRows(t, db, 0)
}
