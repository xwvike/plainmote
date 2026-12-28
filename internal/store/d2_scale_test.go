package store

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Pause an actual sweep after retirement but before its commit fence. A new
// writer must not wait for the sweep, and its change must invalidate the plan.
func TestD2SweepRechecksWriters(t *testing.T) {
	for _, kind := range []string{"append", "delete", "reader"} {
		t.Run(kind, func(t *testing.T) {
			d, u, _ := testDatabase(t)
			d.d2 = true
			ctx := t.Context()
			r, err := d.CreateResource(ctx, u.ID, "file", "file.txt", []byte("first"), "")
			requireD2(t, err)
			save(t, d, u, r, "second")
			final := strings.Repeat("z", 300<<10)
			save(t, d, u, r, final)
			requireD2(t, d.DeleteVersion(ctx, u.ID, r.ID, 1))
			_, err = d.db.Exec(ctx, `CREATE SEQUENCE sweep_started;
 CREATE FUNCTION pause_sweep() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
  PERFORM nextval('sweep_started');
  PERFORM pg_advisory_xact_lock('sweep_started'::regclass::oid::bigint);
  RETURN OLD;
 END $$;
 CREATE TRIGGER pause_sweep AFTER DELETE ON d2_roots FOR EACH ROW EXECUTE FUNCTION pause_sweep()`)
			requireD2(t, err)
			gate, err := d.db.Begin(ctx)
			requireD2(t, err)
			defer gate.Rollback(ctx)
			_, err = gate.Exec(ctx, "SELECT pg_advisory_xact_lock('sweep_started'::regclass::oid::bigint)")
			requireD2(t, err)
			short, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- d.collectD2(short) }()
			for {
				var ready bool
				requireD2(t, gate.QueryRow(short, "SELECT is_called FROM sweep_started").Scan(&ready))
				if ready {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			switch kind {
			case "append":
				_, err = d.AppendResource(short, u.ID, r.ID, uuid.NewString(), []byte("!"), maxAppendDocument)
				requireD2(t, err)
				final += "!"
			case "delete":
				requireD2(t, d.DeleteVersion(short, u.ID, r.ID, 2))
			case "reader":
				h, err := d.ResourceForOwner(short, u.ID, r.ID)
				requireD2(t, err)
				rc, _, err := d.OpenContent(short, h)
				requireD2(t, err)
				defer rc.Close()
				requireD2(t, gate.Commit(ctx))
				requireD2(t, <-done)
				requireD2(t, rc.Close())
			}
			if kind != "reader" {
				requireD2(t, gate.Commit(ctx))
				requireD2(t, <-done)
			}
			var pending bool
			requireD2(t, d.db.QueryRow(ctx, "SELECT EXISTS(SELECT FROM d2_gc) AND EXISTS(SELECT FROM d2_roots WHERE root=$1)", r.ContentKey).Scan(&pending))
			if !pending {
				t.Fatal("stale sweep committed")
			}
			requireD2(t, d.collectD2(ctx))
			if _, got := readCurrent(t, d, u, r.ID); got != final {
				t.Fatal("wrong head")
			}
		})
	}
}

func TestD2SparseReplacement(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := t.Context()
	d.d2 = true
	original := strings.Repeat("a", 1<<20)
	r, err := d.CreateResource(ctx, u.ID, "file", "z.txt", []byte(original), "")
	requireD2(t, err)
	for _, s := range []string{"B", "C", "D"} {
		save(t, d, u, r, s+original[1:len(original)-1]+s)
	}
	var n int
	requireD2(t, d.db.QueryRow(ctx, "SELECT sum(hi-lo) FROM d2_segments").Scan(&n))
	if n != len(original)+6 {
		t.Fatal("sparse edits copied unchanged text", n)
	}
	rng := rand.New(rand.NewSource(17))
	text := func() string {
		b := make([]byte, 6000)
		for i := range b {
			b[i] = byte('a' + rng.Intn(26))
		}
		return string(b)
	}
	first, second := text(), text()
	save(t, d, u, r, "old"+first+"note"+second+"footer")
	want := "更新" + first + "changed" + second + "X"
	save(t, d, u, r, want)
	h, got := readCurrent(t, d, u, r.ID)
	if got != want {
		t.Fatal("shifted middle")
	}
	requireD2(t, d.db.QueryRow(ctx, "SELECT sum(hi-lo) FROM d2_segments WHERE stream=$1", h.ContentKey).Scan(&n))
	if n != len("更新changedX") {
		t.Fatal("missed interior reuse", n)
	}
	_, err = d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("!"), maxAppendDocument)
	requireD2(t, err)
	requireD2(t, d.DeleteVersion(ctx, u.ID, r.ID, 5))
	requireD2(t, d.collectD2(ctx))
	if _, got = readCurrent(t, d, u, r.ID); got != want+"!" {
		t.Fatal("collected reused span")
	}
}

func TestD2ConsolidateSmallHead(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := t.Context()
	d.d2 = true
	data := bytes.Repeat([]byte("a"), 8192)
	r, err := d.CreateResource(ctx, u.ID, "file", "z.txt", data, "")
	requireD2(t, err)
	for i := range 8 {
		if i > 0 {
			data[i*100] = 'b'
			save(t, d, u, r, string(data))
		}
		_, err = d.db.Exec(ctx, "UPDATE d2_segments SET created_at=now()-interval '2 days' WHERE pack IS NULL")
		requireD2(t, err)
		_, err = d.packD2(ctx)
		requireD2(t, err)
	}
	h, err := d.ResourceForOwner(ctx, u.ID, r.ID)
	requireD2(t, err)
	_, n, err := d.readForSplice(ctx, h)
	requireD2(t, err)
	if n != 8 {
		t.Fatal(n)
	}
	for _, value := range []string{string(data) + "!", string(data[:8])} {
		save(t, d, u, r, value)
		h, err = d.ResourceForOwner(ctx, u.ID, r.ID)
		requireD2(t, err)
		b, n, err := d.readForSplice(ctx, h)
		requireD2(t, err)
		if n != 0 || string(b) != value {
			t.Fatal("scattered head", n)
		}
		var height int
		requireD2(t, d.db.QueryRow(ctx, "SELECT height FROM d2_roots JOIN d2_nodes USING(resource_id,node) WHERE root=$1", h.ContentKey).Scan(&height))
		if height != 1 {
			t.Fatal("fragmented small head")
		}
	}
}

func TestD2ExportCursor(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := t.Context()
	d.d2 = true
	r, err := d.CreateResource(ctx, u.ID, "file", "z.txt", []byte("A"), "")
	requireD2(t, err)
	appendOne := func() {
		_, err = d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("a"), maxAppendDocument)
		requireD2(t, err)
	}
	for range 132 {
		appendOne()
	}
	requireD2(t, d.DeleteVersion(ctx, u.ID, r.ID, 12))
	h, err := d.ResourceForOwner(ctx, u.ID, r.ID)
	requireD2(t, err)
	count := 0
	requireD2(t, d.EachExportVersion(ctx, u.ID, h, func(v Version) error {
		count++
		if count == 1 {
			appendOne()
		}
		if v.Number >= h.Version || v.Number == 12 {
			t.Fatal("wrong version", v.Number)
		}
		return nil
	}))
	if count != 131 {
		t.Fatal("incomplete export", count)
	}
	err = d.EachExportVersion(ctx, u.ID, h, func(Version) error { return context.Canceled })
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestD2SweepResumesAfterBatch(t *testing.T) {
	d, u, _ := testDatabase(t)
	d.d2 = true
	ctx := t.Context()
	f, err := d.CreateResource(ctx, u.ID, "file", "x.txt", []byte("abc"), "")
	requireD2(t, err)
	// Unreachable nodes may outlive a previous partial sweep. Retain the live leaf.
	_, err = d.db.Exec(ctx, `INSERT INTO d2_nodes(resource_id,node,n,height,stream,lo,l,r,split)
 SELECT $1,nextval('d2_node_ids'),1,1,$2,0,0,0,0 FROM generate_series(1,8193)`, f.ID, f.ContentKey)
	requireD2(t, err)
	_, err = d.db.Exec(ctx, "INSERT INTO d2_gc(resource_id) VALUES($1)", f.ID)
	requireD2(t, err)
	for _, want := range []int{2, 1} {
		requireD2(t, d.collectD2(ctx))
		var got int
		var pending bool
		requireD2(t, d.db.QueryRow(ctx, "SELECT count(*),exists(select from d2_gc) FROM d2_nodes").Scan(&got, &pending))
		if got != want || pending != (want > 1) {
			t.Fatal(got, pending)
		}
		if _, s := readCurrent(t, d, u, f.ID); s != "abc" {
			t.Fatal(s)
		}
	}
}

func TestD2ConversionAcrossPages(t *testing.T) {
	d, u, _ := testDatabase(t)
	d.d2 = true
	ctx := t.Context()
	f, err := d.CreateResource(ctx, u.ID, "file", "x.txt", []byte("start"), "")
	requireD2(t, err)
	const last = 131
	for i := 1; i < last; i++ {
		_, err = d.AppendResource(ctx, u.ID, f.ID, uuid.NewString(), []byte("!"), 1024)
		requireD2(t, err)
	}
	batch := uuid.NewString()
	for i := last - 1; i >= 1; i-- {
		p := sealedPart(byte(i))
		requireD2(t, d.StageConversion(ctx, u.ID, f.ID, batch, last, i, true, p.Content, p.Meta, ""))
	}
	_, err = d.SealResourceBatch(ctx, u.ID, f.ID, last, batch, sealedPart(last), nil, wrappedKey(1))
	requireD2(t, err)
	h, err := d.ResourceForOwner(ctx, u.ID, f.ID)
	requireD2(t, err)
	n := 0
	requireD2(t, d.EachExportVersion(ctx, u.ID, h, func(v Version) error {
		n++
		if v.Number != n || !bytes.Equal(v.SealedMeta, sealedPart(byte(n)).Meta) {
			t.Fatal("bad sealed version", n)
		}
		return nil
	}))
	if n != last-1 {
		t.Fatal(n)
	}
	if err = d.EachExportVersion(ctx, u.ID, f, func(Version) error { return nil }); err != nil {
		t.Fatal(err)
	}
	h.SealedKey = nil
	if err = d.EachExportVersion(ctx, u.ID, h, func(Version) error { return nil }); !errors.Is(err, ErrVersionConflict) {
		t.Fatal("export mixed key states", err)
	}
}
