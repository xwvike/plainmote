package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/blob"
)

type lostConversionResponse struct {
	blob.Store
	key string
}

func (b *lostConversionResponse) Put(ctx context.Context, key string, r io.Reader, n int64) error {
	b.key = key
	if err := b.Store.Put(ctx, key, r, n); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func TestD2LostUnsealResponse(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := t.Context()
	d.d2 = true
	id, batch := uuid.NewString(), uuid.NewString()
	_, err := d.CreateSealedResource(ctx, u.ID, id, sealedPart(1), wrappedKey(1))
	requireD2(t, err)
	_, err = d.SaveSealedResource(ctx, u.ID, id, 1, sealedPart(2))
	requireD2(t, err)
	requireD2(t, d.StageConversion(ctx, u.ID, id, batch, 2, 1, false, []byte("old plaintext"), nil, "a.txt"))
	b := &lostConversionResponse{Store: d.blobs}
	d.blobs = b
	err = d.UnsealResourceBatch(ctx, u.ID, id, 2, batch, PlainPart{Name: "file", Filename: "a.txt", Content: []byte("private current")}, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) || b.key == "" {
		t.Fatal(err)
	}
	d.blobs = b.Store
	// Simulate a restart without the browser's abort request.
	requireD2(t, d.initializeSchema(ctx))
	_, err = d.Prune(ctx, 0, time.Now().Add(48*time.Hour))
	requireD2(t, err)
	if _, _, err = b.Open(ctx, b.key); !errors.Is(err, blob.ErrNotFound) {
		t.Fatal("plaintext escaped collection", err)
	}
	h, got := readCurrent(t, d, u, id)
	if !h.Sealed() || got != string(sealedPart(2).Content) {
		t.Fatal("changed head")
	}
	v, err := d.VersionForOwner(ctx, u.ID, id, 1)
	requireD2(t, err)
	data, err := d.ReadVersion(ctx, v)
	requireD2(t, err)
	if !bytes.Equal(data, sealedPart(1).Content) {
		t.Fatal("lost original")
	}
}

type openConversionPart struct {
	blob.Store
	key string
	run func()
}

func (b *openConversionPart) Open(ctx context.Context, k string) (io.ReadCloser, int64, error) {
	if k == b.key && b.run != nil {
		run := b.run
		b.run = nil
		run()
	}
	return b.Store.Open(ctx, k)
}

func TestD2ConversionBeforeCommit(t *testing.T) {
	for _, fault := range []string{"missing", "corruptHistory", "corruptHead", "restage", "expiredHead"} {
		t.Run(fault, func(t *testing.T) {
			d, u, _ := testDatabase(t)
			ctx := t.Context()
			d.d2 = true
			r, err := d.CreateResource(ctx, u.ID, "file", "z.txt", []byte("original text"), "")
			requireD2(t, err)
			save(t, d, u, r, "new content")
			batch := uuid.NewString()
			stage := func(mark byte) error {
				p := sealedPart(mark)
				return d.StageConversion(ctx, u.ID, r.ID, batch, 2, 1, true, p.Content, p.Meta, "")
			}
			requireD2(t, stage(1))
			var key string
			requireD2(t, d.db.QueryRow(ctx, "SELECT key FROM conversion_parts WHERE batch=$1", batch).Scan(&key))
			orig := d.blobs
			var injected error
			switch fault {
			case "missing":
				requireD2(t, d.blobs.Delete(ctx, key))
			case "corruptHistory":
				size := len(sealedPart(1).Content)
				requireD2(t, d.blobs.Put(ctx, key, bytes.NewReader(sealedPart(3).Content), int64(size)))
			case "corruptHead":
				d.blobs = corruptMigrationUpload{orig}
			case "restage":
				d.blobs = &openConversionPart{orig, key, func() { injected = stage(3) }}
			case "expiredHead":
				d.blobs = &openConversionPart{orig, key, func() { _, injected = d.db.Exec(ctx, "UPDATE blob_garbage SET not_before=now() WHERE key<>$1", key) }}
			}
			seal := func() error {
				_, err := d.SealResourceBatch(ctx, u.ID, r.ID, 2, batch, sealedPart(2), nil, wrappedKey(1))
				return err
			}
			err = seal()
			d.blobs = orig
			requireD2(t, injected)
			if err == nil {
				t.Fatal("published invalid conversion")
			}
			h, got := readCurrent(t, d, u, r.ID)
			if h.Sealed() || got != "new content" {
				t.Fatal("lost head")
			}
			v, err := d.VersionForOwner(ctx, u.ID, r.ID, 1)
			requireD2(t, err)
			b, err := d.ReadVersion(ctx, v)
			requireD2(t, err)
			if string(b) != "original text" {
				t.Fatal("lost history")
			}
			requireD2(t, stage(1))
			requireD2(t, seal())
			// A lost success response may cause a browser abort after commit.
			requireD2(t, d.AbortConversion(ctx, u.ID, r.ID, batch))
			_, err = d.Prune(ctx, 0, time.Now().Add(48*time.Hour))
			requireD2(t, err)
			h, got = readCurrent(t, d, u, r.ID)
			if !h.Sealed() || got != string(sealedPart(2).Content) {
				t.Fatal("lost published head")
			}
			v, err = d.VersionForOwner(ctx, u.ID, r.ID, 1)
			requireD2(t, err)
			b, err = d.ReadVersion(ctx, v)
			requireD2(t, err)
			if !bytes.Equal(b, sealedPart(1).Content) {
				t.Fatal("lost published history")
			}
		})
	}
}

func TestD2PackMappingRecovery(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := t.Context()
	d.d2 = true
	r, err := d.CreateResource(ctx, u.ID, "file", "z.txt", []byte("aaaa"), "")
	requireD2(t, err)
	save(t, d, u, r, "bbbb")
	_, err = d.db.Exec(ctx, "UPDATE d2_segments SET created_at=now()-interval '30 hours'")
	requireD2(t, err)
	_, err = d.packD2(ctx)
	requireD2(t, err)
	// Exercise the upgrade of an existing package without mapping checks.
	_, err = d.db.Exec(ctx, "ALTER TABLE d2_segments DROP COLUMN mapping CASCADE")
	requireD2(t, err)
	requireD2(t, d.initializeSchema(ctx))
	h, got := readCurrent(t, d, u, r.ID)
	if got != "bbbb" {
		t.Fatal(got)
	}
	const swap = "UPDATE d2_segments SET at_=4-at_"
	if _, err = d.db.Exec(ctx, swap); err == nil {
		t.Fatal("unchecked offset")
	}
	_, err = d.db.Exec(ctx, "ALTER TABLE d2_segments DROP CONSTRAINT d2_mapping_valid; "+swap)
	requireD2(t, err)
	if _, err = d.ReadContent(ctx, h); !errors.Is(err, errD2Corrupt) {
		t.Fatal("wrong bytes served", err)
	}
	if _, _, err = d.OpenContentRange(ctx, h, 1, 1); !errors.Is(err, errD2Corrupt) {
		t.Fatal("range accepted", err)
	}
	requireD2(t, d.DeleteVersion(ctx, u.ID, r.ID, 1))
	if err = d.collectD2(ctx); !errors.Is(err, errD2Corrupt) {
		t.Fatal("wrong mapping collected", err)
	}
	if err = d.initializeSchema(ctx); err == nil {
		t.Fatal("restart re-blessed bad mapping")
	}
	var intact bool
	requireD2(t, d.db.QueryRow(ctx, "SELECT EXISTS(SELECT FROM d2_gc) AND EXISTS(SELECT FROM d2_packs)").Scan(&intact))
	if !intact {
		t.Fatal("lost recovery data")
	}
	_, err = d.db.Exec(ctx, swap)
	requireD2(t, err)
	requireD2(t, d.initializeSchema(ctx))
	requireD2(t, d.collectD2(ctx))
	if _, got = readCurrent(t, d, u, r.ID); got != "bbbb" {
		t.Fatal(got)
	}
}

func TestD2GCCancelAndRestart(t *testing.T) {
	d, u, _ := testDatabase(t)
	d.d2 = true
	ctx := t.Context()
	f, e := d.CreateResource(ctx, u.ID, "file", "z.txt", []byte("version-1"), "")
	requireD2(t, e)
	save(t, d, u, f, "alternate-2")
	save(t, d, u, f, "version-3")
	_, e = d.db.Exec(ctx, "UPDATE d2_segments SET created_at=now()-interval '30 hours'")
	requireD2(t, e)
	_, e = d.packD2(ctx)
	requireD2(t, e)
	requireD2(t, d.DeleteVersion(ctx, u.ID, f.ID, 2))
	_, e = d.db.Exec(ctx, `CREATE FUNCTION review_pause() RETURNS trigger LANGUAGE plpgsql AS $body$ BEGIN perform pg_sleep(3); RETURN OLD; END $body$;
 CREATE TRIGGER review_pause AFTER DELETE ON d2_packs FOR EACH ROW EXECUTE FUNCTION review_pause();`)
	requireD2(t, e)
	short, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	e = d.collectD2(short)
	if e == nil {
		t.Fatal("expected canceled transaction")
	}
	requireD2(t, d.initializeSchema(ctx))
	var p, q int
	requireD2(t, d.db.QueryRow(ctx, "SELECT (SELECT count(*) FROM d2_packs),(SELECT count(*) FROM d2_gc)").Scan(&p, &q))
	if p != 1 || q != 1 {
		t.Fatal("lost intent", p, q)
	}
	_, e = d.db.Exec(ctx, "DROP TRIGGER review_pause ON d2_packs")
	requireD2(t, e)
	requireD2(t, d.collectD2(ctx))
	v, e := d.VersionForOwner(ctx, u.ID, f.ID, 1)
	requireD2(t, e)
	b, e := d.ReadVersion(ctx, v)
	requireD2(t, e)
	_, h := readCurrent(t, d, u, f.ID)
	if h != "version-3" || string(b) != "version-1" {
		t.Fatal("bad bytes")
	}
	requireD2(t, d.db.QueryRow(ctx, "SELECT (SELECT count(*) FROM d2_packs),(SELECT count(*) FROM d2_gc)").Scan(&p, &q))
	if p != 0 || q != 0 {
		t.Fatal("still queued", p, q)
	}
}

func TestLocalD2ConversionRustFS(t *testing.T) {
	d, u := localStorage(t, false)
	d.d2 = true
	ctx := t.Context()
	f, err := d.CreateResource(ctx, u.ID, "file", "x.txt", []byte("old content"), "")
	requireD2(t, err)
	save(t, d, u, f, "new content")
	batch := uuid.NewString()
	p := sealedPart(1)
	requireD2(t, d.StageConversion(ctx, u.ID, f.ID, batch, 2, 1, true, p.Content, p.Meta, ""))
	var key string
	requireD2(t, d.db.QueryRow(ctx, "SELECT key FROM conversion_parts WHERE batch=$1", batch).Scan(&key))
	requireD2(t, d.blobs.Delete(ctx, key))
	if _, err = d.SealResourceBatch(ctx, u.ID, f.ID, 2, batch, sealedPart(2), nil, wrappedKey(1)); err == nil {
		t.Fatal("published missing history")
	}
	if _, got := readCurrent(t, d, u, f.ID); got != "new content" {
		t.Fatal(got)
	}
	requireD2(t, d.StageConversion(ctx, u.ID, f.ID, batch, 2, 1, true, p.Content, p.Meta, ""))
	_, err = d.SealResourceBatch(ctx, u.ID, f.ID, 2, batch, sealedPart(2), nil, wrappedKey(1))
	requireD2(t, err)
	_, err = d.Prune(ctx, 0, time.Now().Add(2*time.Hour))
	requireD2(t, err)
	v, err := d.VersionForOwner(ctx, u.ID, f.ID, 1)
	requireD2(t, err)
	body, err := d.ReadVersion(ctx, v)
	requireD2(t, err)
	if !bytes.Equal(body, p.Content) {
		t.Fatal("wrong history")
	}
}
