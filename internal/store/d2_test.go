package store

import (
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestD2Mixed(t *testing.T) {
	d, u, r := testDatabase(t)
	d.d2 = true
	ctx := t.Context()
	want := []string{"answer=42\n"}
	appendText := func(s string) {
		t.Helper()
		key := uuid.NewString()
		for _, retry := range []bool{false, true} {
			result, err := d.AppendResource(ctx, u.ID, r.ID, key, []byte(s), maxAppendDocument)
			if err != nil || result.Version != len(want)+1 || result.Replayed != retry {
				t.Fatal(result, err)
			}
		}
		want = append(want, want[len(want)-1]+s)
	}
	appendText("中文")
	appendText("🌏")
	save(t, d, u, r, "answer=🌟\n中文🌏")
	want = append(want, "answer=🌟\n中文🌏")
	appendText("more")
	if _, err := d.RestoreVersion(ctx, u.ID, r.ID, 2); err != nil {
		t.Fatal(err)
	}
	want = append(want, want[1])
	appendText("new")
	for i, expected := range want {
		if i == len(want)-1 {
			if _, s := readCurrent(t, d, u, r.ID); s != expected {
				t.Fatal(s)
			}
			break
		}
		v, err := d.VersionForOwner(ctx, u.ID, r.ID, i+1)
		if err != nil {
			t.Fatal(err)
		}
		got, err := d.ReadVersion(ctx, v)
		if err != nil || string(got) != expected {
			t.Fatalf("v%d %q expected %q err %v", i+1, got, expected, err)
		}
	}
}

func TestD2PackPartialGCAndPurge(t *testing.T) {
	d, u, _ := testDatabase(t)
	d.d2 = true
	ctx := t.Context()
	r, err := d.CreateResource(ctx, u.ID, "report", "r.txt", []byte("helloSECRETworld"), "")
	if err != nil || !d2Key(r.ContentKey) {
		t.Fatal(r, err)
	}
	save(t, d, u, r, "hello!world")
	for range 5 {
		if _, err := d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("abc"), 1024); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.db.Exec(ctx, "UPDATE d2_segments SET created_at=now()-interval '2 days'"); err != nil {
		t.Fatal(err)
	}
	if n, err := d.MaintainD2(ctx); err != nil || n != 32 {
		t.Fatal(n, err)
	}
	if o, err := d.AdminOverview(ctx, time.Now()); err != nil || !o.D2.Enabled || o.D2.PackBytes != 32 || o.D2.HotBytes != 0 || o.D2.DatabaseBytes == 0 {
		t.Fatal(o.D2, err)
	}
	if stats, err := d.Reconcile(ctx); err != nil || stats.Missing.Objects+stats.Unreferenced.Objects+stats.SizeMismatches != 0 {
		t.Fatal(stats, err)
	}
	if _, got := readCurrent(t, d, u, r.ID); got != "hello!worldabcabcabcabcabc" {
		t.Fatal(got)
	}
	if err := d.DeleteVersion(ctx, u.ID, r.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := d.collectD2(ctx); err != nil {
		t.Fatal(err)
	}
	var secrets, packs int
	if err := d.db.QueryRow(ctx, "SELECT count(*) FILTER (WHERE position('SECRET'::bytea in body)>0),(SELECT count(*) FROM d2_packs) FROM d2_segments").Scan(&secrets, &packs); err != nil || secrets+packs != 0 {
		t.Fatal(secrets, packs, err)
	}
	for i := 2; i <= 6; i++ {
		v, err := d.VersionForOwner(ctx, u.ID, r.ID, i)
		if err != nil {
			t.Fatal(err)
		}
		b, err := d.ReadVersion(ctx, v)
		if err != nil || string(b) != "hello!world"+strings.Repeat("abc", i-2) {
			t.Fatal(i, string(b), err)
		}
	}
	if err := d.DeleteResource(ctx, u.ID, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Prune(ctx, 0, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if d.blobs.(*memoryBlobs).Count() != 1 {
		t.Fatal("leaked pack")
	}
}

func TestD2Migration(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	d.inlineText = true
	save(t, d, u, r, "inline")
	key := uuid.NewString()
	appendOne := func() AppendResult {
		a, err := d.AppendResource(ctx, u.ID, r.ID, key, []byte("tail"), 1024)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	appendOne()
	before, expected := readCurrent(t, d, u, r.ID)
	migrateBatch(t, d, "d2", false, 10, 2)
	migrateBatch(t, d, "d2", true, 1, 1)
	migrateBatch(t, d, "d2", true, 10, 1)
	migrateBatch(t, d, "d2", true, 10, 0)
	if err := d.initializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := d.ReadContent(ctx, before); err != nil || string(got) != expected {
		t.Fatal("stale read", string(got), err)
	}
	h, got := readCurrent(t, d, u, r.ID)
	if !d2Key(h.ContentKey) || before.Version != h.Version || !h.UpdatedAt.Equal(before.UpdatedAt) || got != expected || !appendOne().Replayed {
		t.Fatal(h, got)
	}
	if _, err := d.VersionForOwner(ctx, u.ID, r.ID, 2); !errors.Is(err, ErrNotFound) {
		t.Fatal("fabricated version", err)
	}
	if _, err := d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("!"), 1024); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"inline", "object"} {
		if _, err := d.MigrateBodies(ctx, Migration{To: to, Apply: true, Limit: 10}); !errors.Is(err, errD2Permanent) {
			t.Fatal(err)
		}
	}
	if err := d.collectD2(ctx); err != nil {
		t.Fatal(err)
	}
	if h, got := readCurrent(t, d, u, r.ID); !d2Key(h.ContentKey) || got != expected+"!" || !appendOne().Replayed {
		t.Fatal(h, got)
	}
	for i, text := range map[int]string{1: "answer=42\n", 3: expected} {
		v, err := d.VersionForOwner(ctx, u.ID, r.ID, i)
		if err != nil {
			t.Fatal(err)
		}
		got, err := d.ReadVersion(ctx, v)
		if err != nil || string(got) != text {
			t.Fatal(string(got), err)
		}
	}
}

func TestD2ConcurrentAppendAndReads(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	d.d2 = true
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			id := uuid.NewString()
			for range 2 {
				if _, err := d.AppendResource(ctx, u.ID, r.ID, id, []byte{byte('A' + i)}, 1024); err != nil {
					t.Error(err)
					return
				}
				snapshot, err := d.ResourceForOwner(ctx, u.ID, r.ID)
				if err != nil {
					t.Error(err)
					return
				}
				b, err := d.ReadContent(ctx, snapshot)
				if err != nil || int64(len(b)) != snapshot.ContentSize {
					t.Error(snapshot.Version, err)
				}
			}
		})
	}
	wg.Wait()
	h, body := readCurrent(t, d, u, r.ID)
	if h.Version != 21 {
		t.Fatal(h.Version)
	}
	for i := 1; i < 21; i++ {
		v, err := d.VersionForOwner(ctx, u.ID, r.ID, i)
		if err != nil {
			t.Fatal(err)
		}
		got, err := d.ReadVersion(ctx, v)
		if err != nil || string(got) != body[:r.ContentSize+int64(i)-1] {
			t.Fatal(i, string(got), err)
		}
	}
}

func TestD2CopyOnWriteSubtrees(t *testing.T) {
	d, u, r := testDatabase(t)
	d.d2 = true
	ctx := t.Context()
	text := strings.Repeat("ab", 132)
	save(t, d, u, r, text)
	for i := range 91 {
		pos := i*2 + 1
		text = text[:pos] + "x" + text[pos+1:]
		save(t, d, u, r, text)
	}
	before := text
	text = "新" + text[:26] + text[42:]
	save(t, d, u, r, text)
	h, got := readCurrent(t, d, u, r.ID)
	if got != text {
		t.Fatal(got)
	}
	var shared int
	if err := d.db.QueryRow(ctx, `WITH RECURSIVE trees(root,node) AS (
 SELECT root,node FROM d2_roots WHERE resource_id=$1
 UNION ALL SELECT t.root,x FROM trees t JOIN d2_nodes n ON n.node=t.node AND n.resource_id=$1
 CROSS JOIN LATERAL (VALUES(n.l),(n.r)) c(x) WHERE n.height>1
 ) SELECT count(*) FROM trees a JOIN trees b USING(node)
 JOIN d2_nodes n USING(node) WHERE n.resource_id=$1 AND n.height>1 AND a.root=$2 AND b.root<>a.root`, r.ID, h.ContentKey).Scan(&shared); err != nil || shared == 0 {
		t.Fatal(shared, err)
	}
	v, err := d.VersionForOwner(ctx, u.ID, r.ID, h.Version-1)
	if err != nil {
		t.Fatal(err)
	}
	data, err := d.ReadVersion(ctx, v)
	if err != nil || string(data) != before {
		t.Fatal(err, string(data))
	}
	if err := d.DeleteVersion(ctx, u.ID, r.ID, h.Version-1); err != nil {
		t.Fatal(err)
	}
	if err := d.collectD2(ctx); err != nil {
		t.Fatal(err)
	}
	if _, got := readCurrent(t, d, u, r.ID); got != text {
		t.Fatal(got)
	}
}

func TestD2PackFailureAndReaderLease(t *testing.T) {
	d, u, _ := testDatabase(t)
	d.d2 = true
	ctx := t.Context()
	text := strings.Repeat("xyz", 120000)
	r, err := d.CreateResource(ctx, u.ID, "long", "long.txt", []byte(text), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.db.Exec(ctx, "UPDATE d2_segments SET created_at=now()-interval '2 days'"); err != nil {
		t.Fatal(err)
	}
	original := d.blobs
	d.blobs = corruptMigrationUpload{original}
	if _, err := d.packD2(ctx); !errors.Is(err, errD2Corrupt) {
		t.Fatal("published corrupt pack", err)
	}
	d.blobs = original
	if _, err := d.db.Exec(ctx, "UPDATE d2_pack_backoff SET until_at=now()"); err != nil {
		t.Fatal(err)
	}
	rc, _, err := d.OpenContent(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.packD2(ctx); err != nil {
		t.Fatal(err)
	}
	save(t, d, u, r, "unrelated")
	if err := d.DeleteVersion(ctx, u.ID, r.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := d.collectD2(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil || string(got) != text {
		t.Fatal("lost pinned bytes", err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if err := d.collectD2(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReadContent(ctx, r); !errors.Is(err, errD2Corrupt) {
		t.Fatal("expected expired root", err)
	}
	if _, err := d.Prune(ctx, 0, time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if original.(*memoryBlobs).Count() != 1 {
		t.Fatal("leaked failed upload or obsolete pack")
	}
}

func TestD2SharedAppendAndSeal(t *testing.T) {
	d, u, r := testDatabase(t)
	d.d2 = true
	ctx := t.Context()
	l, err := d.CreateShare(ctx, u.ID, r.ID, "", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.UpdateSharePermission(ctx, u.ID, r.ID, l.ID, "", 0, 1, "append"); err != nil {
		t.Fatal(err)
	}
	key := uuid.NewString()
	for _, retry := range []bool{false, true} {
		a, err := d.AppendShared(ctx, l.Token, key, "", []byte("entry"), 1024, RequestMeta{})
		if err != nil || a.Replayed != retry {
			t.Fatal(a, err)
		}
	}
	if _, err := d.AppendShared(ctx, l.Token, uuid.NewString(), "", []byte("again"), 1024, RequestMeta{}); err == nil {
		t.Fatal("spent link")
	}
	if h, s := readCurrent(t, d, u, r.ID); h.Version != 2 || !strings.HasSuffix(s, "entry") {
		t.Fatal(s)
	}
	if _, err := d.SealResource(ctx, u.ID, r.ID, 2, sealedPart(1), map[int]SealedPart{1: sealedPart(2)}, wrappedKey(1)); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.db.QueryRow(ctx, "SELECT (SELECT count(*) FROM d2_segments)+(SELECT count(*) FROM d2_roots)+(SELECT count(*) FROM d2_packs)").Scan(&n); err != nil || n != 0 {
		t.Fatal("plaintext left in D2", n, err)
	}
}

func TestLocalD2RustFS(t *testing.T) {
	d, u := localStorage(t, false)
	d.d2 = true
	ctx := t.Context()
	original := strings.Repeat("测试", 180000)
	r, err := d.CreateResource(ctx, u.ID, "r", "r.txt", []byte(original), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("note"), maxAppendDocument); err != nil {
		t.Fatal(err)
	}
	if _, err = d.db.Exec(ctx, "UPDATE d2_segments SET created_at=now()-interval '2 days'"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if n, err := d.packD2(ctx); err != nil || n <= 0 {
			t.Fatal(n, err)
		}
	}
	h, got := readCurrent(t, d, u, r.ID)
	if got != original+"note" {
		t.Fatal("readback")
	}
	rc, _, err := d.OpenContentRange(ctx, h, 1048573, 1048587)
	if err != nil {
		t.Fatal(err)
	}
	part, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || string(part) != original[1048573:1048588] {
		t.Fatal(part, err)
	}
	if err := d.DeleteVersion(ctx, u.ID, r.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := d.collectD2(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Prune(ctx, 0, time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
}

func TestD2LazyAdoptionPreservesOldBounds(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := t.Context()
	for _, inline := range []bool{false, true} {
		d.d2 = false
		d.inlineText = inline
		r, err := d.CreateResource(ctx, u.ID, "text", "text.txt", []byte("start"), "")
		if err != nil {
			t.Fatal(err)
		}
		snapshots := []Resource{r}
		for _, s := range []string{"1", "2", "3"} {
			if _, err := d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte(s), 1024); err != nil {
				t.Fatal(err)
			}
			h, _ := readCurrent(t, d, u, r.ID)
			snapshots = append(snapshots, h)
		}
		d.d2 = true
		if _, err := d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("4"), 1024); err != nil {
			t.Fatal(err)
		}
		for i, snapshot := range snapshots {
			got, err := d.ReadContent(ctx, snapshot)
			if err != nil || string(got) != "start123"[:5+i] {
				t.Fatal(i, string(got), err)
			}
		}
		if n, err := d.HistoryCount(ctx, u.ID, r.ID); err != nil || n != 1 {
			t.Fatal("invented history", n, err)
		}
		if _, got := readCurrent(t, d, u, r.ID); got != "start1234" {
			t.Fatal(got)
		}
	}
}

func TestD2MigrationStaleAndCorruptSource(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	original := d.blobs
	d.blobs = &onOpenBlobs{Store: original, beforeOpen: func() { save(t, d, u, r, "edited") }}
	m := Migration{To: "d2", Apply: true, Limit: 1, ResourceID: r.ID}
	if _, err := d.MigrateBodies(ctx, m); !errors.Is(err, errMigrationChanged) {
		t.Fatal(err)
	}
	d.blobs = original
	if err := d.blobs.Put(ctx, r.ContentKey, strings.NewReader("answer=12\n"), 10); err != nil {
		t.Fatal(err)
	}
	if _, err := d.MigrateBodies(ctx, m); err == nil {
		t.Fatal("checksum failure ignored")
	}
	if _, got := readCurrent(t, d, u, r.ID); got != "edited" {
		t.Fatal(got)
	}
	var n int
	if err := d.db.QueryRow(ctx, "SELECT count(*) FROM d2_roots").Scan(&n); err != nil || n != 0 {
		t.Fatal("leaked shadow roots", n, err)
	}
}
