package store

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func requireD2(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestD2MixedGrowth(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		d, u, _ := testDatabase(t)
		d.d2 = true
		ctx := t.Context()
		s := "end"
		f, e := d.CreateResource(ctx, u.ID, "test", "file.txt", []byte(s), "")
		requireD2(t, e)
		expected := []string{s}
		for i := 1; i <= 500; i++ {
			_, e = d.AppendResource(ctx, u.ID, f.ID, uuid.NewString(), []byte("!"), maxAppendDocument)
			requireD2(t, e)
			s += "!"
			expected = append(expected, s)
			if mixed {
				s = string('a'+rune(i%2)) + s
				save(t, d, u, f, s)
				expected = append(expected, s)
			}
			if i == 100 || i == 250 || i == 500 {
				var n, sz, b int64
				requireD2(t, d.db.QueryRow(ctx, "SELECT count(*),pg_total_relation_size('d2_nodes'),(select sum(hi-lo) from d2_segments) FROM d2_nodes").Scan(&n, &sz, &b))
				if (!mixed && n != 1) || n > int64(25*i) {
					t.Fatalf("unexpected tree size %d after %d edits", n, i)
				}
				t.Log("mixed", mixed, "rounds", i, "rows", n, "bytes with indexes", sz, "payload", b)
			}
		}
		_, e = d.db.Exec(ctx, "UPDATE d2_segments SET created_at=now()-interval '2 days'")
		requireD2(t, e)
		_, e = d.packD2(ctx)
		requireD2(t, e)
		for n := 2; n < len(expected); n += 3 {
			requireD2(t, d.DeleteVersion(ctx, u.ID, f.ID, n))
		}
		start := time.Now()
		requireD2(t, d.collectD2(ctx))
		t.Log("GC elapsed", time.Since(start))
		for n := 1; n < len(expected); n++ {
			if n%3 == 2 {
				continue
			}
			v, e := d.VersionForOwner(ctx, u.ID, f.ID, n)
			requireD2(t, e)
			body, e := d.ReadVersion(ctx, v)
			requireD2(t, e)
			if string(body) != expected[n-1] {
				t.Fatalf("v%d mismatch", n)
			}
		}
		_, got := readCurrent(t, d, u, f.ID)
		if got != s {
			t.Fatal("head mismatch")
		}
	}
}

func TestD2ActivationIsPermanent(t *testing.T) {
	ctx := t.Context()
	d, u, r := testDatabase(t)
	d.d2 = true
	requireD2(t, d.initializeSchema(ctx))
	save(t, d, u, r, "new")
	// Simulate a restart without the original deployment flag.
	d.d2 = false
	requireD2(t, d.initializeSchema(ctx))
	if !d.d2 {
		t.Fatal("activation lost")
	}
	_, err := d.RestoreVersion(ctx, u.ID, r.ID, 1)
	requireD2(t, err)
	_, err = d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("extra"), 1024)
	requireD2(t, err)
	v, err := d.VersionForOwner(ctx, u.ID, r.ID, 3)
	requireD2(t, err)
	got, err := d.ReadVersion(ctx, v)
	requireD2(t, err)
	if string(got) != "answer=42\n" || !d2Key(v.ContentKey) {
		t.Fatal("lost restored history")
	}
	requireD2(t, d.DeleteResource(ctx, u.ID, r.ID))
	d.d2 = false
	requireD2(t, d.initializeSchema(ctx))
	if !d.d2 {
		t.Fatal("deleting the last file must not reset activation")
	}
}

func TestD2AdoptionRequiresValidSnapshot(t *testing.T) {
	for _, fault := range []string{"missing", "bad hash", "invalid UTF-8", "concurrent save"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			d, u, r := testDatabase(t)
			d.d2 = true
			switch fault {
			case "missing":
				requireD2(t, d.blobs.Delete(ctx, r.ContentKey))
			case "bad hash":
				requireD2(t, d.blobs.Put(ctx, r.ContentKey, strings.NewReader("answer=43\n"), 10))
			case "invalid UTF-8":
				d.blobs = &presignTestBlobs{memoryBlobs: d.blobs.(*memoryBlobs)}
				p := append(bytes.Repeat([]byte("s"), sniffPrefixMaxBytes), 0xff)
				_, _, tk, err := d.BeginStagedUpload(ctx, u.ID, "resource_create", uuid.NewString(), "", int64(len(p)), 1, contentSHA256(p), 10*time.Minute, 15*time.Minute, time.Now())
				requireD2(t, err)
				requireD2(t, d.blobs.Put(ctx, tk.StagingKey, bytes.NewReader(p), int64(len(p))))
				r, err = d.CreateResourceFromUpload(ctx, u.ID, tk, "test", "test.txt", "test.txt", "")
				requireD2(t, err)
				if r.ContentEncoding != "utf-8" {
					t.Fatal("fixture must be classified using prefix")
				}
			case "concurrent save":
				d.blobs = &onOpenBlobs{Store: d.blobs, beforeOpen: func() { save(t, d, u, r, "independent") }}
			}
			_, err := d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("!"), maxAppendDocument)
			if fault == "concurrent save" {
				requireD2(t, err)
				if _, got := readCurrent(t, d, u, r.ID); got != "independent!" {
					t.Fatal(got)
				}
				return
			}
			if err == nil {
				t.Fatal("adopted an invalid snapshot")
			}
			var receipts int
			requireD2(t, d.db.QueryRow(ctx, "SELECT count(*) FROM append_receipts").Scan(&receipts))
			h, err := d.ResourceForOwner(ctx, u.ID, r.ID)
			requireD2(t, err)
			if receipts != 0 || h.Version != 1 || h.ContentKey != r.ContentKey {
				t.Fatal("partial adoption")
			}
		})
	}
}

func TestD2DamagedTreeBlocksGC(t *testing.T) {
	ctx := t.Context()
	d, u, _ := testDatabase(t)
	d.d2 = true
	f, err := d.CreateResource(ctx, u.ID, "test", "file.txt", []byte("alpha"), "")
	requireD2(t, err)
	save(t, d, u, f, "alpha!")
	h, _ := readCurrent(t, d, u, f.ID)
	tag, err := d.db.Exec(ctx, "DELETE FROM d2_nodes WHERE stream=$1", h.ContentKey)
	requireD2(t, err)
	if tag.RowsAffected() != 1 {
		t.Fatal("fixture")
	}
	requireD2(t, d.DeleteVersion(ctx, u.ID, f.ID, 1))
	if err = d.collectD2(ctx); !errors.Is(err, errD2Corrupt) {
		t.Fatal("collected damaged tree", err)
	}
	var n, g int
	requireD2(t, d.db.QueryRow(ctx, "SELECT count(*),(SELECT count(*) FROM d2_gc) FROM d2_segments").Scan(&n, &g))
	if n != 2 || g != 1 {
		t.Fatal(n, g)
	}
}

func TestD2HotIntegrity(t *testing.T) {
	ctx := t.Context()
	d, u, r := testDatabase(t)
	d.d2 = true
	_, err := d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("hello"), 1024)
	requireD2(t, err)
	h, _ := readCurrent(t, d, u, r.ID)
	const damage = "UPDATE d2_segments SET body='world'::bytea WHERE body='hello'::bytea"
	if _, err = d.db.Exec(ctx, damage); err == nil {
		t.Fatal("digest constraint missing")
	}
	// Simulate damage below SQL constraints in this disposable schema.
	_, err = d.db.Exec(ctx, "ALTER TABLE d2_segments DROP CONSTRAINT d2_hot_digest; "+damage+"; UPDATE d2_segments SET created_at=now()-interval '2 days'")
	requireD2(t, err)
	if _, err = d.ReadContent(ctx, h); !errors.Is(err, errD2Corrupt) {
		t.Fatal(err)
	}
	if _, err = d.packD2(ctx); !errors.Is(err, errD2Corrupt) {
		t.Fatal(err)
	}
}

func TestD2LeaseBeforeFirstDownload(t *testing.T) {
	d, u, _ := testDatabase(t)
	d.d2 = true
	ctx := t.Context()
	start := strings.Repeat("X", 256<<10)
	f, err := d.CreateResource(ctx, u.ID, "test", "file.txt", []byte(start), "")
	requireD2(t, err)
	_, err = d.AppendResource(ctx, u.ID, f.ID, uuid.NewString(), []byte("Y"), maxAppendDocument)
	requireD2(t, err)
	save(t, d, u, f, "abc")
	v, err := d.VersionForOwner(ctx, u.ID, f.ID, 2)
	requireD2(t, err)
	_, err = d.db.Exec(ctx, "UPDATE d2_segments SET created_at=now()-interval '2 days'")
	requireD2(t, err)
	_, err = d.packD2(ctx)
	requireD2(t, err)
	var opErr error
	d.blobs = &onOpenBlobs{Store: d.blobs, beforeOpen: func() {
		opErr = d.DeleteVersion(ctx, u.ID, f.ID, 2)
		if opErr == nil {
			opErr = d.collectD2(ctx)
		}
	}}
	rc, n, err := d.OpenVersion(ctx, v)
	requireD2(t, opErr)
	requireD2(t, err)
	b, err := io.ReadAll(rc)
	requireD2(t, err)
	requireD2(t, rc.Close())
	if string(b) != start+"Y" || int64(len(b)) != n {
		t.Fatal("truncated history")
	}
	requireD2(t, d.collectD2(ctx))
}

func TestD2UpgradeFlatDirectory(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	// Recreate the old two-page layout without changing the published data.
	d.d2 = true
	save(t, d, u, r, "abcdef")
	h, _ := readCurrent(t, d, u, r.ID)
	save(t, d, u, r, "temporary")
	var err error
	// Leave the two fixtures on the same stream with a distinct root.
	_, err = d.RestoreVersion(ctx, u.ID, r.ID, 2)
	requireD2(t, err)
	requireD2(t, d.DeleteVersion(ctx, u.ID, r.ID, 3))
	requireD2(t, d.collectD2(ctx))
	_, err = d.db.Exec(ctx, `ALTER TABLE d2_roots DROP COLUMN node;
 DROP TABLE d2_nodes CASCADE;
 CREATE TABLE d2_branch AS SELECT resource_id,root,0::bigint pos,1 page,3 n FROM d2_roots
 UNION ALL SELECT resource_id,root,3,2,3 FROM d2_roots;
 CREATE TABLE d2_pages AS SELECT DISTINCT resource_id,page FROM d2_branch;
 CREATE TABLE d2_leaf AS SELECT resource_id,page,0 off_,root stream,pos lo,pos+n hi FROM d2_branch
 WHERE root=(SELECT content_key FROM resource_versions WHERE version=2);
 UPDATE d2_leaf SET off_=1 WHERE page=2`)
	requireD2(t, err)
	d.d2 = false
	if !errors.Is(d.initializeSchema(ctx), errD2Corrupt) {
		t.Fatal("accepted a hole")
	}
	_, err = d.db.Exec(ctx, "UPDATE d2_leaf SET off_=0")
	requireD2(t, err)
	requireD2(t, d.initializeSchema(ctx))
	var n int
	requireD2(t, d.db.QueryRow(ctx, "SELECT count(DISTINCT node) FROM d2_roots").Scan(&n))
	if n != 1 {
		t.Fatal("identical flat directories did not share the same tree")
	}
	if !d.d2 {
		t.Fatal("old D2 was downgraded")
	}
	if got, err := d.ReadContent(ctx, h); err != nil || string(got) != "abcdef" {
		t.Fatal(string(got), err)
	}
	save(t, d, u, r, "abc-XYZ-def")
	if _, got := readCurrent(t, d, u, r.ID); got != "abc-XYZ-def" {
		t.Fatal(got)
	}
}

func TestD2RangeVerifiesOneBlock(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := t.Context()
	f, err := d.CreateResource(ctx, u.ID, "test", "range.txt", bytes.Repeat([]byte("x"), 2<<20), "")
	requireD2(t, err)
	d.d2 = true
	_, err = d.AppendResource(ctx, u.ID, f.ID, uuid.NewString(), []byte("!"), maxAppendDocument)
	requireD2(t, err)
	h, err := d.ResourceForOwner(ctx, u.ID, f.ID)
	requireD2(t, err)
	_, err = d.db.Exec(ctx, "UPDATE d2_segments SET created_at=now()-interval '2 days'")
	requireD2(t, err)
	n, err := d.packD2(ctx)
	requireD2(t, err)
	if n != 1<<20 {
		t.Fatal(n)
	}
	var key string
	requireD2(t, d.db.QueryRow(ctx, "SELECT key FROM d2_packs").Scan(&key))
	full := false
	d.blobs = &onOpenBlobs{Store: d.blobs, beforeOpen: func() { full = true }}
	rc, _, err := d.OpenContentRange(ctx, h, 70000, 70000)
	requireD2(t, err)
	b, err := io.ReadAll(rc)
	requireD2(t, err)
	requireD2(t, rc.Close())
	if full || string(b) != "x" {
		t.Fatal(full, string(b))
	}
	requireD2(t, d.blobs.Put(ctx, key, strings.NewReader(strings.Repeat("y", int(n))), n))
	if _, _, err = d.OpenContentRange(ctx, h, 70000, 70000); !errors.Is(err, errD2Corrupt) {
		t.Fatal("corrupt range", err)
	}
}

func TestD2PackBackoff(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := t.Context()
	d.d2 = true
	f, err := d.CreateResource(ctx, u.ID, "first", "old.txt", []byte("old"), "")
	requireD2(t, err)
	_, err = d.CreateResource(ctx, u.ID, "second", "new.txt", []byte("second"), "")
	requireD2(t, err)
	_, err = d.db.Exec(ctx, "UPDATE d2_segments SET created_at=now()-CASE WHEN resource_id=$1 THEN interval '3 days' ELSE interval '2 days' END", f.ID)
	requireD2(t, err)
	orig := d.blobs
	d.blobs = corruptMigrationUpload{orig}
	if _, err = d.packD2(ctx); !errors.Is(err, errD2Corrupt) {
		t.Fatal(err)
	}
	d.blobs = orig
	if n, err := d.packD2(ctx); err != nil || n != 6 {
		t.Fatal("healthy file blocked", n, err)
	}
}

func TestD2ConversionProgress(t *testing.T) {
	ctx := t.Context()
	d, u, r := testDatabase(t)
	d.d2 = true
	for _, body := range []string{"second version", "third version", "fourth version"} {
		save(t, d, u, r, body)
	}
	batch := uuid.NewString()
	stage := func(number int) {
		t.Helper()
		requireD2(t, d.StageConversion(ctx, u.ID, r.ID, batch, 4, number, true,
			append([]byte("PMr1"), bytes.Repeat([]byte{1}, 40)...),
			append([]byte("PMm1"), bytes.Repeat([]byte{1}, 40)...), ""))
	}
	stage(3)
	_, err := d.db.Exec(ctx, `UPDATE blob_garbage SET not_before=now()+interval '10 minutes'
 WHERE key IN (SELECT key FROM conversion_parts WHERE batch=$1)`, batch)
	requireD2(t, err)
	stage(2)
	var renewed bool
	requireD2(t, d.db.QueryRow(ctx, `SELECT not_before>now()+interval '55 minutes'
 FROM blob_garbage JOIN conversion_parts USING(key) WHERE version=3 AND batch=$1`, batch).Scan(&renewed))
	if !renewed {
		t.Fatal("long conversion timed out despite progress")
	}
	_, err = d.db.Exec(ctx, `UPDATE blob_garbage SET not_before=now()-interval '1 minute'
 WHERE key IN (SELECT key FROM conversion_parts WHERE batch=$1 AND version=3)`, batch)
	requireD2(t, err)
	stage(1)
	var expired bool
	requireD2(t, d.db.QueryRow(ctx, `SELECT not_before<now()
 FROM blob_garbage JOIN conversion_parts USING(key) WHERE version=3 AND batch=$1`, batch).Scan(&expired))
	if !expired {
		t.Fatal("expired reservation revived")
	}
}

func TestD2ConversionReservations(t *testing.T) {
	ctx := t.Context()
	d, u, r := testDatabase(t)
	d.d2 = true
	save(t, d, u, r, "changed")
	batch := uuid.NewString()
	part := SealedPart{Content: append([]byte("PMr1"), bytes.Repeat([]byte{1}, 40)...), Meta: append([]byte("PMm1"), bytes.Repeat([]byte{1}, 40)...)}
	stage := func() {
		requireD2(t, d.StageConversion(ctx, u.ID, r.ID, batch, 2, 1, true, part.Content, part.Meta, ""))
	}
	blobs := d.blobs.(*memoryBlobs)
	stage()
	if err := d.AbortConversion(ctx, uuid.NewString(), r.ID, batch); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if blobs.Count() != 2 {
		t.Fatal("reservation not held")
	}
	requireD2(t, d.AbortConversion(ctx, u.ID, r.ID, batch))
	if blobs.Count() != 1 {
		t.Fatal("abort did not remove object")
	}
	stage()
	_, err := d.db.Exec(ctx, "UPDATE blob_garbage SET not_before=now()-interval '1 minute' WHERE key IN (SELECT key FROM conversion_parts)")
	requireD2(t, err)
	if _, err = d.SealResourceBatch(ctx, u.ID, r.ID, 2, batch, part, nil, wrappedKey(1)); !errors.Is(err, errSealedVersions) {
		t.Fatal("published expired part", err)
	}
	_, err = d.Prune(ctx, 0, time.Now())
	requireD2(t, err)
	if blobs.Count() != 1 {
		t.Fatal("expired object retained")
	}
	if h, s := readCurrent(t, d, u, r.ID); h.Sealed() || s != "changed" {
		t.Fatal("changed current")
	}
}

// Exercise cuts inside both subtrees and rotations at arbitrary positions.
// The byte oracle is independent of the tree and old snapshots stay live.
func TestD2SplicePaths(t *testing.T) {
	rng := rand.New(rand.NewSource(17))
	tree := d2Tree{}
	var flatten func(*d2Node) string
	flatten = func(n *d2Node) string {
		if n.height == 1 {
			return n.stream[n.lo : n.lo+n.n]
		}
		a, b := n.left, n.right
		if n.n != a.n+b.n || n.height != 1+max(a.height, b.height) || max(a.height, b.height)-min(a.height, b.height) > 1 {
			t.Fatal("unbalanced directory")
		}
		return flatten(a) + flatten(b)
	}
	want := "initial"
	root := leaf(want, 0, int64(len(want)))
	for i := 0; i < 1000; i++ {
		lo := rng.Intn(len(want) + 1)
		hi := lo + rng.Intn(1+min(5, len(want)-lo))
		ins := strings.Repeat(string('a'+rune(i%26)), 1+rng.Intn(6))
		before := root
		l, err := tree.span(root, 0, int64(lo))
		requireD2(t, err)
		r, err := tree.span(root, int64(hi), root.n)
		requireD2(t, err)
		l, err = tree.join(l, leaf(ins, 0, int64(len(ins))))
		requireD2(t, err)
		root, err = tree.join(l, r)
		requireD2(t, err)
		if flatten(before) != want {
			t.Fatal("previous tree changed")
		}
		want = want[:lo] + ins + want[hi:]
		if flatten(root) != want {
			t.Fatalf("bad splice %d", i)
		}
	}
}

func TestD2MigrationCursorLeavesInvalidHistoryVisible(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	save(t, d, u, r, "second")
	requireD2(t, d.blobs.Delete(ctx, r.ContentKey))
	m := Migration{ResourceID: r.ID, To: "d2", Apply: true, Limit: 10}
	if _, err := d.MigrateBodies(ctx, m); err == nil || !strings.Contains(err.Error(), r.ID+"/1") {
		t.Fatal(err)
	}
	m.After = uuid.NewString() + "/1"
	if _, err := d.MigrateBodies(ctx, m); err == nil {
		t.Fatal("cursor escaped resource scope")
	}
	m.After = r.ID + "/1"
	result, err := d.MigrateBodies(ctx, m)
	requireD2(t, err)
	if result.Moved != 1 {
		t.Fatal(result)
	}
	m.After = ""
	m.Apply = false
	result, err = d.MigrateBodies(ctx, m)
	requireD2(t, err)
	if result.Candidates != 1 {
		t.Fatal("silently lost failed candidate")
	}
	if h, got := readCurrent(t, d, u, r.ID); !d2Key(h.ContentKey) || got != "second" {
		t.Fatal(h.Version, got)
	}
}

// Count executions, not milliseconds. A STABLE predicate can be pushed below
// UNION, so use the same volatility as the real integrity function.
func TestD2UpgradeValidatesEachResourceOnce(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := t.Context()
	d.d2 = true
	r, err := d.CreateResource(ctx, u.ID, "long", "long.txt", []byte("x"), "")
	requireD2(t, err)
	_, err = d.db.Exec(ctx, `INSERT INTO resource_versions(resource_id,version,content_key,content_size,content_type,saved_at,replaced_at)
 SELECT id,i,content_key,content_size,content_type,now(),now() FROM resources CROSS JOIN generate_series(1,1001) i WHERE id=$1`, r.ID)
	requireD2(t, err)
	_, err = d.db.Exec(ctx, `UPDATE resources SET version=1002 WHERE id=$1`, r.ID)
	requireD2(t, err)
	_, err = d.db.Exec(ctx, `CREATE SEQUENCE check_calls;
 CREATE OR REPLACE FUNCTION d2_intact(rid uuid) RETURNS boolean LANGUAGE plpgsql STABLE AS $$
 BEGIN PERFORM nextval('check_calls'); RETURN true; END $$`)
	requireD2(t, err)
	var ok bool
	requireD2(t, d.db.QueryRow(ctx, validateUpgradedD2).Scan(&ok))
	var calls int
	requireD2(t, d.db.QueryRow(ctx, "SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM check_calls").Scan(&calls))
	if !ok || calls != 1 {
		t.Fatalf("valid=%t calls=%d", ok, calls)
	}
}
