package store

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestVerifyStorageMigration(t *testing.T) {
	ctx := t.Context()
	url := testDatabaseURL(t)
	key := bytes.Repeat([]byte{7}, 32)
	blobs := newMemoryBlobs()
	d, err := Open(ctx, url, key, blobs)
	requireD2(t, err)
	defer d.Close()
	u, err := d.UpsertUser(ctx, "200", "bob", "Bob", "")
	requireD2(t, err)
	create := func(name string) Resource {
		r, err := d.CreateResource(ctx, u.ID, name, name+".txt", []byte("text"), "")
		requireD2(t, err)
		return r
	}
	r := create("object")
	d.inlineText = true
	tail := create("inline")
	_, err = d.AppendResource(ctx, u.ID, tail.ID, uuid.NewString(), []byte("!"), maxAppendDocument)
	requireD2(t, err)
	verify := func(v Verification) VerificationReport {
		t.Helper()
		report, err := VerifyStorage(ctx, url, key, blobs, v)
		requireD2(t, err)
		return report
	}
	if _, err = VerifyStorage(ctx, url, key, blobs, Verification{RequireKey: true}); err == nil {
		t.Fatal("claimed to verify absent token")
	}
	l, err := d.CreateShare(ctx, u.ID, r.ID, "private", 0, 1)
	requireD2(t, err)
	_, err = VerifyStorage(ctx, url, bytes.Repeat([]byte{8}, 32), blobs, Verification{})
	if err == nil || strings.Contains(err.Error(), l.Token) {
		t.Fatal("wrong key accepted or token leaked")
	}
	if _, err = VerifyStorage(ctx, url, key, blobs, Verification{ResourceID: uuid.NewString()}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	page := verify(Verification{Limit: 1})
	if !page.More || page.After == "" || page.Resources != 1 {
		t.Fatal(page)
	}
	next := verify(Verification{After: page.After, Limit: 1})
	if next.More || next.Resources != 1 || page.Bytes+next.Bytes != 9 {
		t.Fatal(page, next)
	}
	// A read-only scan must not rely on the ordinary D2 reader lease.
	_, err = d.db.Exec(ctx, `ALTER FUNCTION d2_intact(uuid) RENAME TO previous_intact;
 CREATE FUNCTION d2_intact(rid uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT current_setting('transaction_read_only')='on' AND previous_intact(rid)
 $$`)
	requireD2(t, err)
	before := verify(Verification{RequireKey: true})
	_, err = d.db.Exec(ctx, "DROP FUNCTION d2_intact(uuid); ALTER FUNCTION previous_intact(uuid) RENAME TO d2_intact")
	requireD2(t, err)
	if before.Links != 1 || before.Bodies != 2 || before.WithoutHash != 1 || before.Bytes != 9 {
		t.Fatal(before)
	}
	requireD2(t, blobs.Put(ctx, r.ContentKey, strings.NewReader("fake"), 4))
	if _, err = VerifyStorage(ctx, url, key, blobs, Verification{}); err == nil {
		t.Fatal("same-size replacement accepted")
	}
	requireD2(t, blobs.Put(ctx, r.ContentKey, strings.NewReader("text"), 4))
	var active bool
	var used int
	requireD2(t, d.db.QueryRow(ctx, "SELECT EXISTS(SELECT FROM d2_activation),used_count FROM links").Scan(&active, &used))
	if active || used != 0 {
		t.Fatal("verification changed state")
	}
	_, err = RunMigration(ctx, url, blobs, Migration{To: "d2", Apply: true, Limit: 10})
	requireD2(t, err)
	after := verify(Verification{})
	if before.Digest != after.Digest || after.WithoutHash != 0 {
		t.Fatal(before, after)
	}
}

func TestVerifyStorageHistory(t *testing.T) {
	ctx := t.Context()
	url := testDatabaseURL(t)
	key := bytes.Repeat([]byte{9}, 32)
	blobs := newMemoryBlobs()
	d, err := OpenWithOptions(ctx, url, key, blobs, Options{D2: true})
	requireD2(t, err)
	defer d.Close()
	u, err := d.UpsertUser(ctx, "300", "test", "Test", "")
	requireD2(t, err)
	r, err := d.CreateResource(ctx, u.ID, "doc", "doc.txt", bytes.Repeat([]byte("A"), d2Block+1), "")
	requireD2(t, err)
	for range 130 {
		_, err = d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("!"), maxAppendDocument)
		requireD2(t, err)
	}
	verify := func(want string) VerificationReport {
		t.Helper()
		report, err := VerifyStorage(ctx, url, key, blobs, Verification{ResourceID: r.ID})
		if want == "" {
			requireD2(t, err)
		} else if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %q, got %v", want, err)
		}
		return report
	}
	hot := verify("")
	if hot.Bodies != 131 || hot.Packs != 0 {
		t.Fatal(hot)
	}
	_, err = d.db.Exec(ctx, "UPDATE d2_segments SET created_at=now()-interval '2 days'")
	requireD2(t, err)
	n, err := d.packD2(ctx)
	requireD2(t, err)
	cold := verify("")
	if cold.Packs != 1 || hot.Digest != cold.Digest {
		t.Fatal(hot, cold)
	}
	var pack string
	requireD2(t, d.db.QueryRow(ctx, "SELECT key FROM d2_packs").Scan(&pack))
	_, err = d.db.Exec(ctx, "UPDATE d2_packs SET block_hashes=set_byte(block_hashes,0,255-get_byte(block_hashes,0))")
	requireD2(t, err)
	verify("pack")
	_, err = d.db.Exec(ctx, "UPDATE d2_packs SET block_hashes=NULL")
	requireD2(t, err)
	if verify("").Digest != hot.Digest {
		t.Fatal("legacy pack")
	}
	_, err = d.db.Exec(ctx, "UPDATE resource_versions SET content_sha256=repeat('0',64) WHERE version=129")
	requireD2(t, err)
	verify("version 129")
	requireD2(t, blobs.Put(ctx, pack, bytes.NewReader(bytes.Repeat([]byte("X"), int(n))), n))
	verify("pack")
	requireD2(t, blobs.Delete(ctx, pack))
	verify("pack")
}

func TestVerifyStorageDoesNotInitializeSchema(t *testing.T) {
	ctx := t.Context()
	url := testDatabaseURL(t)
	key := bytes.Repeat([]byte{5}, 32)
	blobs := newMemoryBlobs()
	if _, err := VerifyStorage(ctx, url, key, blobs, Verification{}); err == nil {
		t.Fatal("accepted empty schema")
	}
	d, err := Open(ctx, url, key, blobs)
	requireD2(t, err)
	defer d.Close()
	_, err = d.db.Exec(ctx, "DROP TABLE d2_roots CASCADE")
	requireD2(t, err)
	if _, err = VerifyStorage(ctx, url, key, blobs, Verification{}); err == nil {
		t.Fatal("accepted partial schema")
	}
	var absent bool
	requireD2(t, d.db.QueryRow(ctx, "SELECT to_regclass('d2_roots') IS NULL").Scan(&absent))
	if !absent {
		t.Fatal("verification initialized schema")
	}
}
