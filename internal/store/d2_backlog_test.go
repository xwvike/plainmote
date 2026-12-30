package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"plainmote/internal/blob"
)

type toggleFailBlobs struct {
	*memoryBlobs
	failPut    atomic.Bool
	failDelete atomic.Bool
	puts       atomic.Int64
	deletes    atomic.Int64
}

func (f *toggleFailBlobs) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	f.puts.Add(1)
	if f.failPut.Load() {
		return errors.New("simulated object store outage")
	}
	return f.memoryBlobs.Put(ctx, key, r, size)
}

func (f *toggleFailBlobs) Delete(ctx context.Context, key string) error {
	f.deletes.Add(1)
	if f.failDelete.Load() {
		return errors.New("simulated delete outage")
	}
	return f.memoryBlobs.Delete(ctx, key)
}

func assertD2HotUsageExact(t *testing.T, d *Store, ownerID string) (globalBytes, acctBytes int64) {
	t.Helper()
	ctx := t.Context()
	var wantGEntries, wantGBytes, gotGEntries, gotGBytes int64
	if err := d.db.QueryRow(ctx, `SELECT count(*), coalesce(sum(hi-lo),0) FROM d2_segments WHERE pack IS NULL`).Scan(&wantGEntries, &wantGBytes); err != nil {
		t.Fatal(err)
	}
	if err := d.db.QueryRow(ctx, `SELECT coalesce(entries,0), coalesce(bytes,0) FROM d2_hot_usage WHERE scope=''`).Scan(&gotGEntries, &gotGBytes); err != nil {
		t.Fatal(err)
	}
	if wantGEntries != gotGEntries || wantGBytes != gotGBytes {
		t.Fatalf("global d2_hot_usage mismatch: got (%d,%d), want (%d,%d)", gotGEntries, gotGBytes, wantGEntries, wantGBytes)
	}
	if ownerID != "" {
		var wantAEntries, wantABytes, gotAEntries, gotABytes int64
		if err := d.db.QueryRow(ctx, `SELECT count(*), coalesce(sum(hi-lo),0) FROM d2_segments WHERE pack IS NULL AND owner_id=$1`, ownerID).Scan(&wantAEntries, &wantABytes); err != nil {
			t.Fatal(err)
		}
		err := d.db.QueryRow(ctx, `SELECT coalesce(entries,0), coalesce(bytes,0) FROM d2_hot_usage WHERE scope=$1`, ownerID).Scan(&gotAEntries, &gotABytes)
		if err != nil {
			gotAEntries, gotABytes = 0, 0
		}
		if wantAEntries != gotAEntries || wantABytes != gotABytes {
			t.Fatalf("account %s d2_hot_usage mismatch: got (%d,%d), want (%d,%d)", ownerID, gotAEntries, gotABytes, wantAEntries, wantABytes)
		}
		return gotGBytes, gotABytes
	}
	return gotGBytes, 0
}

func TestD2BacklogAdaptivePackAndFairness(t *testing.T) {
	d, u, _ := testDatabase(t)
	d.d2 = true
	ctx := t.Context()

	chunk := bytes.Repeat([]byte("a"), 60<<10)
	var ids []string
	for i := 0; i < 3; i++ {
		r, err := d.CreateResource(ctx, u.ID, "file-"+string(rune('a'+i)), "f.txt", chunk, "")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
		for j := 0; j < 6; j++ {
			if _, err := d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), chunk, maxAppendDocument); err != nil {
				t.Fatal(err)
			}
		}
	}
	gBytes, aBytes := assertD2HotUsageExact(t, d, u.ID)
	if gBytes == 0 || gBytes != aBytes {
		t.Fatalf("unexpected initial hot usage: global=%d acct=%d", gBytes, aBytes)
	}
	if _, err := d.db.Exec(ctx, `UPDATE d2_segments SET created_at=now()-interval '10 minutes'`); err != nil {
		t.Fatal(err)
	}
	packed, err := d.MaintainD2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if packed != gBytes {
		t.Fatalf("expected single adaptive pass to pack all %d bytes, packed %d", gBytes, packed)
	}
	gAfter, aAfter := assertD2HotUsageExact(t, d, u.ID)
	if gAfter != 0 || aAfter != 0 {
		t.Fatalf("expected 0 hot bytes after archival, got global=%d acct=%d", gAfter, aAfter)
	}
	var packedResources int
	if err := d.db.QueryRow(ctx, `SELECT count(DISTINCT resource_id) FROM d2_packs`).Scan(&packedResources); err != nil || packedResources != 3 {
		t.Fatalf("expected all 3 resources archived fairly, got %d err=%v", packedResources, err)
	}
	if err := d.DeleteVersion(ctx, u.ID, ids[0], 1); err != nil {
		t.Fatal(err)
	}
	if err := d.collectD2(ctx); err != nil {
		t.Fatal(err)
	}
	assertD2HotUsageExact(t, d, u.ID)
	if err := d.DeleteResource(ctx, u.ID, ids[0]); err != nil {
		t.Fatal(err)
	}
	assertD2HotUsageExact(t, d, u.ID)
}

// P1-1: An account that hits its hot-byte ceiling via trashed resources or
// many small (<256 KiB) resources must still be archived and recover writes
// automatically when object storage is healthy.
func TestD2PressuredTrashAndSmallFiles(t *testing.T) {
	t.Run("trashed files offload and restore cleanly", func(t *testing.T) {
		origGlobal, origAcct := d2GlobalHotBytes, d2AccountHotBytes
		t.Cleanup(func() { d2GlobalHotBytes, d2AccountHotBytes = origGlobal, origAcct })
		d2GlobalHotBytes = 2 << 20
		d2AccountHotBytes = 512 << 10

		d, u, _ := testDatabase(t)
		d.d2 = true
		ctx := t.Context()
		body := bytes.Repeat([]byte("T"), (128<<10)-1)
		var trashedIDs []string
		for i := 0; i < 4; i++ {
			r, err := d.CreateResource(ctx, u.ID, "t-"+strconv.Itoa(i), "t.txt", body, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("!"), maxAppendDocument); err != nil {
				t.Fatal(err)
			}
			if _, err := d.TrashResource(ctx, u.ID, r.ID, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			trashedIDs = append(trashedIDs, r.ID)
		}
		if _, err := d.CreateResource(ctx, u.ID, "blocked", "b.txt", []byte("abc"), ""); !errors.Is(err, ErrStorageBusy) {
			t.Fatalf("expected ErrStorageBusy when trashed hot segments fill account, got %v", err)
		}
		packed, err := d.MaintainD2(ctx)
		if err != nil || packed == 0 {
			t.Fatalf("expected MaintainD2 to archive trashed resources, packed=%d err=%v", packed, err)
		}
		assertD2HotUsageExact(t, d, u.ID)
		if _, err := d.CreateResource(ctx, u.ID, "unblocked", "u.txt", []byte("abc"), ""); err != nil {
			t.Fatalf("new write failed after archiving trashed backlog: %v", err)
		}
		// Restore a trashed file and verify both head and history read back intact.
		restored, err := d.RestoreResource(ctx, u.ID, trashedIDs[0], time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		got, err := d.ReadContent(ctx, restored)
		if err != nil || !bytes.Equal(got, append(slices.Clone(body), '!')) {
			t.Fatalf("restored trashed file mismatch: len=%d err=%v", len(got), err)
		}
		v1, err := d.VersionForOwner(ctx, u.ID, trashedIDs[0], 1)
		if err != nil {
			t.Fatal(err)
		}
		gotV1, err := d.ReadVersion(ctx, v1)
		if err != nil || !bytes.Equal(gotV1, body) {
			t.Fatalf("restored trashed v1 mismatch: len=%d err=%v", len(gotV1), err)
		}
	})

	t.Run("many small files under account pressure archive immediately", func(t *testing.T) {
		origGlobal, origAcct := d2GlobalHotBytes, d2AccountHotBytes
		t.Cleanup(func() { d2GlobalHotBytes, d2AccountHotBytes = origGlobal, origAcct })
		d2GlobalHotBytes = 2 << 20
		d2AccountHotBytes = 256 << 10

		d, u, _ := testDatabase(t)
		d.d2 = true
		ctx := t.Context()
		small := bytes.Repeat([]byte("s"), 16<<10) // well below 256 KiB per-resource threshold
		for i := 0; i < 16; i++ {
			if _, err := d.CreateResource(ctx, u.ID, "s-"+strconv.Itoa(i), "s.txt", small, ""); err != nil {
				t.Fatalf("create small %d: %v", i, err)
			}
		}
		if _, err := d.CreateResource(ctx, u.ID, "blocked", "b.txt", []byte("abc"), ""); !errors.Is(err, ErrStorageBusy) {
			t.Fatalf("expected ErrStorageBusy at small-file ceiling, got %v", err)
		}
		packed, err := d.MaintainD2(ctx)
		if err != nil || packed == 0 {
			t.Fatalf("expected MaintainD2 to archive small files of pressured account, packed=%d err=%v", packed, err)
		}
		assertD2HotUsageExact(t, d, u.ID)
		if _, err := d.CreateResource(ctx, u.ID, "unblocked", "u.txt", []byte("abc"), ""); err != nil {
			t.Fatalf("new write failed after small-file archival: %v", err)
		}
	})
}

// P1-2: Legacy writers omitting owner_id on d2_segments and repeated schema
// startups must never drift d2_hot_usage or trigger CHECK constraint 23514.
func TestD2LegacyOwnerlessWriteAndReconcile(t *testing.T) {
	d, u, _ := testDatabase(t)
	d.d2 = true
	ctx := t.Context()

	// 1. Simulate a legacy binary creating a brand-new D2 resource (inserting
	//    d2_segments with NULL owner_id BEFORE inserting resources) and appending
	//    to it without owner_id. Real-time triggers must fill owner_id and track
	//    d2_hot_usage accurately without waiting for restart.
	resID := uuid.NewString()
	rootKey := newRoot()
	v1 := []byte("legacy-v1")
	v2add := []byte("-append")
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		var nodeID int64
		if err := tx.QueryRow(ctx, `SELECT nextval('d2_node_ids')`).Scan(&nodeID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO d2_nodes(resource_id,node,n,height,stream,lo,l,r,split) VALUES($1,$2,$3,1,$4,0,0,0,0)`,
			resID, nodeID, len(v1), rootKey); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO d2_roots(resource_id,root,base,node) VALUES($1,$2,$3,$4)`,
			resID, rootKey, len(v1), nodeID); err != nil {
			return err
		}
		// Omit owner_id completely, as 4e1c9a5 did.
		if _, err := tx.Exec(ctx, `INSERT INTO d2_segments(resource_id,stream,lo,hi,body,digest) VALUES($1,$2,0,$3,$4,sha256($4))`,
			resID, rootKey, len(v1), v1); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO resources(id,owner_id,name,filename,content_key,content_size,content_type,content_encoding,created_at,updated_at,version,version_at,content_sha256)
VALUES($1,$2,'legacy','legacy.txt',$3,$4,'text/plain','utf-8',now(),now(),1,now(),$5)`,
			resID, u.ID, rootKey, len(v1), contentSHA256(v1))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	assertD2HotUsageExact(t, d, u.ID)

	// Legacy append without owner_id on an existing resource.
	if _, err := d.db.Exec(ctx, `INSERT INTO d2_segments(resource_id,stream,lo,hi,body,digest) VALUES($1,$2,$3,$4,$5,sha256($5))`,
		resID, rootKey, len(v1), len(v1)+len(v2add), v2add); err != nil {
		t.Fatal(err)
	}
	assertD2HotUsageExact(t, d, u.ID)

	// 2. Simulate an older schema state where owner_id is NULL and d2_hot_usage
	//    drifted, then run initializeSchema (upgrade / restart) and verify full
	//    reconciliation followed by archival and deletion with zero 23514 errors.
	if _, err := d.db.Exec(ctx, `ALTER TABLE d2_segments DISABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.Exec(ctx, `UPDATE d2_segments SET owner_id=NULL WHERE resource_id=$1`, resID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.Exec(ctx, `UPDATE d2_hot_usage SET bytes=1, entries=1 WHERE scope=$1`, u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.Exec(ctx, `ALTER TABLE d2_segments ENABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	if err := d.initializeSchema(ctx); err != nil {
		t.Fatalf("reconcile initializeSchema failed: %v", err)
	}
	assertD2HotUsageExact(t, d, u.ID)

	// Pack & delete must succeed cleanly without violating d2_hot_usage CHECK.
	if _, err := d.db.Exec(ctx, `UPDATE d2_segments SET created_at=now()-interval '2 days'`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.MaintainD2(ctx); err != nil {
		t.Fatalf("MaintainD2 after legacy reconcile failed: %v", err)
	}
	assertD2HotUsageExact(t, d, u.ID)
	if err := d.DeleteResource(ctx, u.ID, resID); err != nil {
		t.Fatalf("DeleteResource after legacy reconcile failed: %v", err)
	}
	assertD2HotUsageExact(t, d, u.ID)
}

// P1-4: Concurrent writes from different accounts must never exceed the global
// D2 hot byte or segment-count ceiling.
func TestD2ConcurrentGlobalCeilingAtomic(t *testing.T) {
	origGlobal, origAcct := d2GlobalHotBytes, d2AccountHotBytes
	origGlobalEntries, origAcctEntries := d2GlobalHotEntries, d2AccountHotEntries
	t.Cleanup(func() {
		d2GlobalHotBytes, d2AccountHotBytes = origGlobal, origAcct
		d2GlobalHotEntries, d2AccountHotEntries = origGlobalEntries, origAcctEntries
	})
	d2GlobalHotBytes = 1000
	d2AccountHotBytes = 1000
	d2GlobalHotEntries = 100
	d2AccountHotEntries = 100

	d, u1, _ := testDatabase(t)
	d.d2 = true
	ctx := t.Context()
	u2, err := d.UpsertUser(ctx, "203", "bob", "Bob", "")
	if err != nil {
		t.Fatal(err)
	}

	payload := bytes.Repeat([]byte("c"), 750)
	start := make(chan struct{})
	var succeeded, busy atomic.Int32
	var errs [2]error
	var wg sync.WaitGroup
	for idx, user := range []User{u1, u2} {
		wg.Add(1)
		go func(i int, u User) {
			defer wg.Done()
			<-start
			_, err := d.CreateResource(ctx, u.ID, "race", "race.txt", payload, "")
			errs[i] = err
			switch {
			case err == nil:
				succeeded.Add(1)
			case errors.Is(err, ErrStorageBusy):
				busy.Add(1)
			}
		}(idx, user)
	}
	close(start)
	wg.Wait()
	if succeeded.Load() != 1 || busy.Load() != 1 {
		t.Fatalf("expected exactly 1 success and 1 ErrStorageBusy, got ok=%d busy=%d errs=%v", succeeded.Load(), busy.Load(), errs)
	}
	gBytes, _ := assertD2HotUsageExact(t, d, "")
	if gBytes != 750 {
		t.Fatalf("expected global hot bytes = 750, got %d", gBytes)
	}
	// Verify entry ceiling as well (1 segment remaining).
	d2GlobalHotBytes = 1 << 20
	d2AccountHotBytes = 1 << 20
	d2GlobalHotEntries = 2
	d2AccountHotEntries = 2
	start2 := make(chan struct{})
	var ok2, busy2 atomic.Int32
	for _, user := range []User{u1, u2} {
		wg.Add(1)
		go func(u User) {
			defer wg.Done()
			<-start2
			_, err := d.CreateResource(ctx, u.ID, "entry-race", "e.txt", []byte("small"), "")
			switch {
			case err == nil:
				ok2.Add(1)
			case errors.Is(err, ErrStorageBusy):
				busy2.Add(1)
			}
		}(user)
	}
	close(start2)
	wg.Wait()
	if ok2.Load() != 1 || busy2.Load() != 1 {
		t.Fatalf("entry ceiling race: expected 1 ok + 1 busy, got ok=%d busy=%d", ok2.Load(), busy2.Load())
	}
	assertD2HotUsageExact(t, d, "")
}

func TestD2BackpressureAndRecovery(t *testing.T) {
	origGlobal, origAcct := d2GlobalHotBytes, d2AccountHotBytes
	origFastBytes, origNormalCD, origFastCD := d2PackFastResourceBytes, d2PackNormalCooldown, d2PackFastCooldown
	t.Cleanup(func() {
		d2GlobalHotBytes, d2AccountHotBytes = origGlobal, origAcct
		d2PackFastResourceBytes, d2PackNormalCooldown, d2PackFastCooldown = origFastBytes, origNormalCD, origFastCD
	})
	d2GlobalHotBytes = 256 << 10
	d2AccountHotBytes = 192 << 10
	d2PackFastResourceBytes = 64 << 10
	d2PackNormalCooldown = 5 * time.Minute
	d2PackFastCooldown = time.Second

	d, heavy, _ := testDatabase(t)
	d.d2 = true
	fb := &toggleFailBlobs{memoryBlobs: d.blobs.(*memoryBlobs)}
	d.blobs = fb
	ctx := t.Context()

	quiet, err := d.UpsertUser(ctx, "202", "quiet", "Quiet", "")
	if err != nil {
		t.Fatal(err)
	}
	heavyRes, err := d.CreateResource(ctx, heavy.ID, "heavy", "heavy.txt", bytes.Repeat([]byte("h"), 32<<10), "")
	if err != nil {
		t.Fatal(err)
	}
	quietRes, err := d.CreateResource(ctx, quiet.ID, "quiet", "quiet.txt", []byte("quiet-start\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	shareLink, err := d.CreateShareWithPermission(ctx, heavy.ID, heavyRes.ID, "writer", time.Hour, 0, "append")
	if err != nil {
		t.Fatal(err)
	}

	fb.failPut.Store(true)
	reqID := uuid.NewString()
	chunk := bytes.Repeat([]byte("x"), 32<<10)
	var lastOKReq string
	var lastOKVer int
	for i := 0; i < 4; i++ {
		id := uuid.NewString()
		if i == 0 {
			id = reqID
		}
		res, err := d.AppendResource(ctx, heavy.ID, heavyRes.ID, id, chunk, maxAppendDocument)
		if err != nil {
			break
		}
		lastOKReq = id
		lastOKVer = res.Version
	}
	if _, err := d.AppendShared(ctx, shareLink.Token, uuid.NewString(), "bot", chunk, maxAppendDocument, RequestMeta{}); !errors.Is(err, ErrStorageBusy) || errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("expected ErrStorageBusy on share link under backlog, got %v", err)
	}
	if _, err := d.AppendResource(ctx, heavy.ID, heavyRes.ID, uuid.NewString(), chunk, maxAppendDocument); !errors.Is(err, ErrStorageBusy) || errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("expected ErrStorageBusy on heavy account, got %v", err)
	}
	replay, err := d.AppendResource(ctx, heavy.ID, heavyRes.ID, lastOKReq, chunk, maxAppendDocument)
	if err != nil || !replay.Replayed || replay.Version != lastOKVer {
		t.Fatalf("idempotent retry failed under backpressure: %+v err=%v", replay, err)
	}
	if _, err := d.AppendResource(ctx, quiet.ID, quietRes.ID, uuid.NewString(), []byte("still-works\n"), maxAppendDocument); err != nil {
		t.Fatalf("quiet account blocked by heavy account backlog: %v", err)
	}
	if _, got := readCurrent(t, d, heavy, heavyRes.ID); len(got) == 0 {
		t.Fatal("reads failed under backpressure")
	}
	if _, err := d.MaintainD2(ctx); err == nil {
		t.Fatal("expected MaintainD2 error during S3 outage")
	}
	fb.failPut.Store(false)
	if _, err := d.db.Exec(ctx, `DELETE FROM d2_pack_backoff`); err != nil {
		t.Fatal(err)
	}
	packed, err := d.MaintainD2(ctx)
	if err != nil || packed == 0 {
		t.Fatalf("expected MaintainD2 to drain backlog after recovery, packed=%d err=%v", packed, err)
	}
	assertD2HotUsageExact(t, d, heavy.ID)
	if _, err := d.AppendResource(ctx, heavy.ID, heavyRes.ID, uuid.NewString(), []byte("recovered\n"), maxAppendDocument); err != nil {
		t.Fatalf("write failed after backlog drained: %v", err)
	}
	v1, err := d.VersionForOwner(ctx, heavy.ID, heavyRes.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := d.ReadVersion(ctx, v1); err != nil || len(b) != 32<<10 {
		t.Fatalf("v1 unreadable after recovery: len=%d err=%v", len(b), err)
	}
}

// P2-3: Verify automatic background sweeping for legacy S3 history, real
// timer-driven D2 cold-pack cleanup (including staggered multi-resource expiry),
// delete-failure retry, and durability across service restarts.
func TestSealFastGarbageSweep(t *testing.T) {
	t.Run("legacy S3 history auto-sweep and latency", func(t *testing.T) {
		d, u, r := testDatabase(t)
		ctx := t.Context()
		if _, err := d.SaveResource(ctx, u.ID, r.ID, ResourceEdit{Name: r.Name, Filename: r.Filename, Content: []byte("v2-plaintext")}); err != nil {
			t.Fatal(err)
		}
		v1, err := d.VersionForOwner(ctx, u.ID, r.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		oldPlainKey := v1.ContentKey
		batch := uuid.NewString()
		if err := d.StageConversion(ctx, u.ID, r.ID, batch, 2, 1, true, sealedPart(1).Content, sealedPart(1).Meta, ""); err != nil {
			t.Fatal(err)
		}
		var firstStagedKey string
		if err := d.db.QueryRow(ctx, `SELECT key FROM conversion_parts WHERE resource_id=$1 AND version=1`, r.ID).Scan(&firstStagedKey); err != nil {
			t.Fatal(err)
		}
		if err := d.StageConversion(ctx, u.ID, r.ID, batch, 2, 1, true, sealedPart(2).Content, sealedPart(2).Meta, ""); err != nil {
			t.Fatal(err)
		}
		waitBlobGone(t, d.blobs, firstStagedKey, 3*time.Second)

		sealedAt := time.Now()
		if _, err := d.SealResourceBatch(ctx, u.ID, r.ID, 2, batch, sealedPart(3), nil, wrappedKey(1)); err != nil {
			t.Fatal(err)
		}
		waitBlobGone(t, d.blobs, oldPlainKey, 3*time.Second)
		t.Logf("legacy S3 plaintext history swept in %s", time.Since(sealedAt).Round(time.Millisecond))

		sealedHead, err := d.ResourceForOwner(ctx, u.ID, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := d.ReadContent(ctx, sealedHead); err != nil || !bytes.Equal(b, sealedPart(3).Content) {
			t.Fatalf("sealed head unreadable: err=%v", err)
		}
		sealedV1, err := d.VersionForOwner(ctx, u.ID, r.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := d.ReadVersion(ctx, sealedV1); err != nil || !bytes.Equal(b, sealedPart(2).Content) {
			t.Fatalf("sealed v1 unreadable: err=%v", err)
		}
	})

	t.Run("D2 cold pack real timer wake and staggered multi-resource expiry", func(t *testing.T) {
		origGrace, origPad := d2PackGrace, d2PackWakePad
		d2PackGrace = 200 * time.Millisecond
		d2PackWakePad = 60 * time.Millisecond
		t.Cleanup(func() { d2PackGrace, d2PackWakePad = origGrace, origPad })

		d, u, _ := testDatabase(t)
		d.d2 = true
		ctx := t.Context()

		makePacked := func(name string) (Resource, string) {
			t.Helper()
			r, err := d.CreateResource(ctx, u.ID, name, name+".txt", []byte("plain-"+name+"-v1"), "")
			if err != nil {
				t.Fatal(err)
			}
			save(t, d, u, r, "plain-"+name+"-v2")
			if _, err := d.db.Exec(ctx, `UPDATE d2_segments SET created_at=now()-interval '2 days' WHERE resource_id=$1`, r.ID); err != nil {
				t.Fatal(err)
			}
			if n, err := d.MaintainD2(ctx); err != nil || n == 0 {
				t.Fatalf("pack %s: n=%d err=%v", name, n, err)
			}
			var key string
			if err := d.db.QueryRow(ctx, `SELECT key FROM d2_packs WHERE resource_id=$1`, r.ID).Scan(&key); err != nil {
				t.Fatal(err)
			}
			return r, key
		}
		r1, pack1 := makePacked("first")
		r2, pack2 := makePacked("second")

		sealOne := func(r Resource, packKey string, grace time.Duration) {
			t.Helper()
			batch := uuid.NewString()
			if err := d.StageConversion(ctx, u.ID, r.ID, batch, 2, 1, true, sealedPart(1).Content, sealedPart(1).Meta, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := d.SealResourceBatch(ctx, u.ID, r.ID, 2, batch, sealedPart(2), nil, wrappedKey(1)); err != nil {
				t.Fatal(err)
			}
			// Align DB grace deadline with the test's shortened d2PackGrace;
			// do NOT call SweepGarbage manually.
			if _, err := d.db.Exec(ctx, `UPDATE blob_garbage SET not_before=clock_timestamp()+$2::interval WHERE key=$1`,
				packKey, strconv.FormatInt(grace.Milliseconds(), 10)+" milliseconds"); err != nil {
				t.Fatal(err)
			}
		}

		t0 := time.Now()
		sealOne(r1, pack1, 150*time.Millisecond)
		// Stagger a second seal 120ms later so gcPendingAt must re-arm automatically.
		time.Sleep(120 * time.Millisecond)
		// Pack 1 must still be protected before its grace expires.
		if rc, _, err := d.blobs.Open(ctx, pack1); err != nil {
			t.Fatalf("pack1 deleted before grace elapsed: %v", err)
		} else {
			rc.Close()
		}
		sealOne(r2, pack2, 150*time.Millisecond)

		// Both packs must disappear purely via the store's background timer.
		waitBlobGone(t, d.blobs, pack1, 3*time.Second)
		waitBlobGone(t, d.blobs, pack2, 3*time.Second)
		t.Logf("staggered D2 cold packs auto-swept in %s", time.Since(t0).Round(time.Millisecond))
	})

	t.Run("delete failure retry and restart fallback", func(t *testing.T) {
		ctx := t.Context()
		dsn := testDatabaseURL(t)
		fb := &toggleFailBlobs{memoryBlobs: newMemoryBlobs()}
		d, err := Open(ctx, dsn, bytes.Repeat([]byte{7}, 32), fb)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		u, err := d.UpsertUser(ctx, "100", "alice", "Alice", "")
		if err != nil {
			t.Fatal(err)
		}
		r, err := d.CreateResource(ctx, u.ID, "Example", "example.conf", []byte("answer=42\n"), "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.SaveResource(ctx, u.ID, r.ID, ResourceEdit{Name: r.Name, Filename: r.Filename, Content: []byte("v2")}); err != nil {
			t.Fatal(err)
		}
		v1, err := d.VersionForOwner(ctx, u.ID, r.ID, 1)
		if err != nil {
			t.Fatal(err)
		}
		oldKey := v1.ContentKey

		fb.failDelete.Store(true)
		batch := uuid.NewString()
		if err := d.StageConversion(ctx, u.ID, r.ID, batch, 2, 1, true, sealedPart(1).Content, sealedPart(1).Meta, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := d.SealResourceBatch(ctx, u.ID, r.ID, 2, batch, sealedPart(2), nil, wrappedKey(1)); err != nil {
			t.Fatal(err)
		}
		// Give the background sweep a moment to fail delete; key must stay in blob_garbage.
		time.Sleep(150 * time.Millisecond)
		var remaining int
		if err := d.db.QueryRow(ctx, `SELECT count(*) FROM blob_garbage WHERE key=$1`, oldKey).Scan(&remaining); err != nil || remaining != 1 {
			t.Fatalf("failed delete must keep blob_garbage row: remaining=%d err=%v", remaining, err)
		}
		// Simulate service restart: close old Store and open a fresh Store over
		// the exact same DB schema + blobs after object delete recovers.
		d.Close()
		fb.failDelete.Store(false)
		reopened, err := OpenWithOptions(ctx, dsn, bytes.Repeat([]byte{7}, 32), fb, Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer reopened.Close()
		if _, err := reopened.Prune(ctx, 0, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if _, _, err := fb.Open(ctx, oldKey); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("restarted store Prune did not delete oldKey: err=%v", err)
		}
		head, err := reopened.ResourceForOwner(ctx, u.ID, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := reopened.ReadContent(ctx, head); err != nil || !bytes.Equal(b, sealedPart(2).Content) {
			t.Fatalf("sealed head damaged after restart prune: err=%v", err)
		}
	})
}

func waitBlobGone(t *testing.T, blobs blob.Store, key string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rc, _, err := blobs.Open(t.Context(), key)
		if errors.Is(err, blob.ErrNotFound) {
			return
		}
		if rc != nil {
			rc.Close()
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("object %s was not swept within %s", key, timeout)
}

func TestD2HotUsageMatchesLegacyAndD2Appends(t *testing.T) {
	d, u, r := testDatabase(t)
	d.d2 = true
	ctx := t.Context()
	if _, err := d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte(strings.Repeat("z", 1024)), maxAppendDocument); err != nil {
		t.Fatal(err)
	}
	assertD2HotUsageExact(t, d, u.ID)
	if _, err := d.SaveResource(ctx, u.ID, r.ID, ResourceEdit{Name: r.Name, Filename: r.Filename, Content: []byte("replaced-text\n")}); err != nil {
		t.Fatal(err)
	}
	assertD2HotUsageExact(t, d, u.ID)
}

func TestRevokeMCPLinksRefusesLegacyEncryptedAndTOCTOU(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	link, err := d.CreateShare(ctx, u.ID, r.ID, "", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.Exec(ctx, `UPDATE resources SET content_type=$2 WHERE id=$1`, r.ID, EncryptedContentType); err != nil {
		t.Fatal(err)
	}
	a := testAgent(t, d, u, "read share")
	mcpCtx := a.access.ProjectContext(ctx)
	if id, count, err := d.RevokeMCPLinks(mcpCtx, u.ID, r.ID, nil); !errors.Is(err, ErrEncryptedResource) || id != "" || count != 0 {
		t.Fatalf("legacy encrypted revoke all: id=%q count=%d err=%v", id, count, err)
	}
	if id, count, err := d.RevokeMCPLinks(mcpCtx, u.ID, r.ID, &link.ID); !errors.Is(err, ErrEncryptedResource) || id != "" || count != 0 {
		t.Fatalf("legacy encrypted revoke single: id=%q count=%d err=%v", id, count, err)
	}
	if links, err := d.ListShares(ctx, u.ID, r.ID, time.Now().UTC()); err != nil || len(links) != 1 {
		t.Fatalf("legacy encrypted link modified: %+v err=%v", links, err)
	}
}

// Reproducible D2 archival measurement under mixed edits/appends, multi-resource
// contention and object store outage+recovery.
func TestD2ArchivalMeasurements(t *testing.T) {
	d, u, _ := testDatabase(t)
	d.d2 = true
	fb := &toggleFailBlobs{memoryBlobs: d.blobs.(*memoryBlobs)}
	d.blobs = fb
	ctx := t.Context()

	// 4 resources x (128 KiB initial + 12x 60 KiB appends + 1 edit) ~= 3.4 MiB hot backlog.
	initBody := bytes.Repeat([]byte("A"), 128<<10)
	chunk := bytes.Repeat([]byte("B"), 60<<10)
	var latencies []time.Duration
	var ids []string
	for i := 0; i < 4; i++ {
		t0 := time.Now()
		r, err := d.CreateResource(ctx, u.ID, "bench-"+strconv.Itoa(i), "b.txt", initBody, "")
		if err != nil {
			t.Fatal(err)
		}
		latencies = append(latencies, time.Since(t0))
		ids = append(ids, r.ID)
		for j := 0; j < 12; j++ {
			t1 := time.Now()
			if _, err := d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), chunk, maxAppendDocument); err != nil {
				t.Fatal(err)
			}
			latencies = append(latencies, time.Since(t1))
		}
		t2 := time.Now()
		save(t, d, u, r, "edited-prefix\n"+string(initBody))
		latencies = append(latencies, time.Since(t2))
	}
	peakHot, _ := assertD2HotUsageExact(t, d, u.ID)
	if _, err := d.db.Exec(ctx, `UPDATE d2_segments SET created_at=now()-interval '10 minutes'`); err != nil {
		t.Fatal(err)
	}
	// Simulate brief S3 outage -> MaintainD2 fails fast on 1st probe (1 Put).
	fb.failPut.Store(true)
	putsBeforeOutage := fb.puts.Load()
	if _, err := d.MaintainD2(ctx); err == nil {
		t.Fatal("expected outage error")
	}
	outagePuts := fb.puts.Load() - putsBeforeOutage
	if outagePuts != 1 {
		t.Fatalf("expected MaintainD2 to abort pass after 1 failed Put, got %d", outagePuts)
	}
	// Recover S3 and measure adaptive multi-batch archival pass.
	fb.failPut.Store(false)
	if _, err := d.db.Exec(ctx, `DELETE FROM d2_pack_backoff`); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	packStart := time.Now()
	packed, err := d.MaintainD2(ctx)
	packElapsed := time.Since(packStart)
	runtime.ReadMemStats(&mAfter)
	if err != nil {
		t.Fatal(err)
	}
	afterHot, _ := assertD2HotUsageExact(t, d, u.ID)
	if afterHot != 0 || packed != peakHot {
		t.Fatalf("expected full drain (%d B), packed=%d remaining=%d", peakHot, packed, afterHot)
	}
	slices.Sort(latencies)
	p50 := latencies[len(latencies)/2]
	p95 := latencies[(len(latencies)*95)/100]
	mibPerSec := (float64(packed) / (1024 * 1024)) / packElapsed.Seconds()
	var allocDelta uint64
	if mAfter.TotalAlloc > mBefore.TotalAlloc {
		allocDelta = mAfter.TotalAlloc - mBefore.TotalAlloc
	}
	t.Logf("D2 measurements: resources=%d peak_hot=%d B packed_in_1_pass=%d B remaining=%d B elapsed=%s throughput=%.2f MiB/s total_alloc_delta=%.2f MiB write_p50=%s write_p95=%s",
		len(ids), peakHot, packed, afterHot, packElapsed.Round(time.Millisecond), mibPerSec, float64(allocDelta)/(1024*1024), p50.Round(time.Microsecond), p95.Round(time.Microsecond))
}

// Round 3 P1-1: Taken-down resources and suspended accounts holding D2 hot
// segments must still archive to cold packs without altering governance flags
// or reopening access, so they cannot permanently wedge normal accounts.
func TestD2TakenDownAndSuspendedOffload(t *testing.T) {
	origGlobal, origAcct := d2GlobalHotBytes, d2AccountHotBytes
	t.Cleanup(func() { d2GlobalHotBytes, d2AccountHotBytes = origGlobal, origAcct })
	d2GlobalHotBytes = 512 << 10
	d2AccountHotBytes = 256 << 10

	d, u1, _ := testDatabase(t)
	d.d2 = true
	ctx := t.Context()
	u2, err := d.UpsertUser(ctx, "204", "suspended-user", "Suspended", "")
	if err != nil {
		t.Fatal(err)
	}
	u3, err := d.UpsertUser(ctx, "205", "healthy-user", "Healthy", "")
	if err != nil {
		t.Fatal(err)
	}

	// Fill u1 with 2x128 KiB taken-down D2 files (256 KiB) while global < 50%,
	// then u2 with 1x256 KiB suspended D2 file, reaching the 512 KiB global ceiling.
	chunk := bytes.Repeat([]byte("D"), 128<<10)
	chunk2 := bytes.Repeat([]byte("S"), 256<<10)
	var tdIDs, suspIDs []string
	for i := 0; i < 2; i++ {
		r1, err := d.CreateResource(ctx, u1.ID, "td-"+strconv.Itoa(i), "td.txt", chunk, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.db.Exec(ctx, `UPDATE resources SET taken_down_at=now(), takedown_reason='policy' WHERE id=$1`, r1.ID); err != nil {
			t.Fatal(err)
		}
		tdIDs = append(tdIDs, r1.ID)
	}
	r2, err := d.CreateResource(ctx, u2.ID, "sp-0", "sp.txt", chunk2, "")
	if err != nil {
		t.Fatal(err)
	}
	suspIDs = append(suspIDs, r2.ID)
	if _, err := d.db.Exec(ctx, `UPDATE users SET suspended_at=now() WHERE id=$1`, u2.ID); err != nil {
		t.Fatal(err)
	}

	// Healthy u3 is blocked at global ceiling before archival.
	if _, err := d.CreateResource(ctx, u3.ID, "blocked", "b.txt", []byte("abc"), ""); !errors.Is(err, ErrStorageBusy) {
		t.Fatalf("expected ErrStorageBusy for u3 at global ceiling, got %v", err)
	}

	// MaintainD2 archives both taken-down and suspended hot segments cleanly.
	packed, err := d.MaintainD2(ctx)
	if err != nil || packed != 512<<10 {
		t.Fatalf("expected MaintainD2 to pack all 512 KiB, packed=%d err=%v", packed, err)
	}
	gAfter, _ := assertD2HotUsageExact(t, d, "")
	if gAfter != 0 {
		t.Fatalf("expected 0 hot bytes remaining, got %d", gAfter)
	}

	// Governance flags stay intact!
	var tdCount, suspCount int
	if err := d.db.QueryRow(ctx, `SELECT count(*) FROM resources WHERE id=ANY($1) AND taken_down_at IS NOT NULL`, tdIDs).Scan(&tdCount); err != nil || tdCount != 2 {
		t.Fatalf("takedown flags altered: %d err=%v", tdCount, err)
	}
	if err := d.db.QueryRow(ctx, `SELECT count(*) FROM users WHERE id=$1 AND suspended_at IS NOT NULL`, u2.ID).Scan(&suspCount); err != nil || suspCount != 1 {
		t.Fatalf("suspension flag altered: %d err=%v", suspCount, err)
	}

	// Normal account u3 and u1 can write again immediately.
	if _, err := d.CreateResource(ctx, u3.ID, "ok", "ok.txt", []byte("abc"), ""); err != nil {
		t.Fatalf("healthy u3 still blocked after offload: %v", err)
	}
	if _, err := d.CreateResource(ctx, u1.ID, "ok1", "ok1.txt", []byte("abc"), ""); err != nil {
		t.Fatalf("u1 still blocked after taken-down offload: %v", err)
	}

	// After lifting takedown & suspension, archived content reads back intact.
	if _, err := d.db.Exec(ctx, `UPDATE resources SET taken_down_at=NULL, takedown_reason='' WHERE id=$1`, tdIDs[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.Exec(ctx, `UPDATE users SET suspended_at=NULL WHERE id=$1`, u2.ID); err != nil {
		t.Fatal(err)
	}
	for _, pair := range []struct {
		u    User
		id   string
		want []byte
	}{{u1, tdIDs[0], chunk}, {u2, suspIDs[0], chunk2}} {
		res, err := d.ResourceForOwner(ctx, pair.u.ID, pair.id)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := d.ReadContent(ctx, res); err != nil || !bytes.Equal(got, pair.want) {
			t.Fatalf("archived content mismatch for %s: len=%d err=%v", pair.id, len(got), err)
		}
	}
}

// Round 3 P2-1: Online CompactAppends migrating a legacy append tail into D2
// must respect d2_hot_usage ceilings (defers cleanly when full, succeeds once
// archival frees room, preserving body, tail and history).
func TestCompactAppendsRespectsD2HotCeiling(t *testing.T) {
	origGlobal, origAcct := d2GlobalHotBytes, d2AccountHotBytes
	t.Cleanup(func() { d2GlobalHotBytes, d2AccountHotBytes = origGlobal, origAcct })
	d2GlobalHotBytes = 1000
	d2AccountHotBytes = 1000

	d, u, r := testDatabase(t) // starts in legacy mode (d.d2 = false)
	ctx := t.Context()
	// Append 10 bytes in legacy mode so r has a legacy content_appends tail.
	if _, err := d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("0123456789"), maxAppendDocument); err != nil {
		t.Fatal(err)
	}
	// Age r past compaction threshold (24h).
	if _, err := d.db.Exec(ctx, `UPDATE resources SET version_at=now()-interval '25 hours' WHERE id=$1`, r.ID); err != nil {
		t.Fatal(err)
	}
	// Activate D2 and fill the 1,000 B hot budget completely.
	d.d2 = true
	if _, err := d.db.Exec(ctx, activateD2); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateResource(ctx, u.ID, "full", "full.txt", bytes.Repeat([]byte("F"), 1000), ""); err != nil {
		t.Fatal(err)
	}
	// CompactAppends must NOT exceed 1,000 B; it defers cleanly (0 bytes merged).
	if _, err := d.db.Exec(ctx, `UPDATE append_sweep SET next_run='-infinity'`); err != nil {
		t.Fatal(err)
	}
	merged, err := d.CompactAppends(ctx)
	if err != nil || merged != 0 {
		t.Fatalf("CompactAppends must defer at D2 ceiling, got merged=%d err=%v", merged, err)
	}
	gBytes, _ := assertD2HotUsageExact(t, d, u.ID)
	if gBytes != 1000 {
		t.Fatalf("CompactAppends exceeded hot ceiling: got %d, want 1000", gBytes)
	}
	// Original legacy body + append tail remain intact and readable.
	if _, got := readCurrent(t, d, u, r.ID); got != "answer=42\n0123456789" {
		t.Fatalf("legacy content corrupted after deferred compaction: %q", got)
	}

	// Archive the 1,000 B D2 file to free hot space, then retry CompactAppends.
	if _, err := d.MaintainD2(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.Exec(ctx, `UPDATE append_sweep SET next_run='-infinity'`); err != nil {
		t.Fatal(err)
	}
	merged, err = d.CompactAppends(ctx)
	if err != nil || merged != 10 {
		t.Fatalf("CompactAppends should succeed after archival freed space, got merged=%d err=%v", merged, err)
	}
	if _, got := readCurrent(t, d, u, r.ID); got != "answer=42\n0123456789" {
		t.Fatalf("content mismatch after compaction into D2: %q", got)
	}
	assertD2HotUsageExact(t, d, u.ID)
}
