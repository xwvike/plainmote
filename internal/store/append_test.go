package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestAppendConcurrentRetries(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	const writers = 12
	var ids [writers]string
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	var wg sync.WaitGroup
	var results [writers][3]AppendResult
	for i, id := range ids {
		for j := range results[i] {
			wg.Go(func() {
				result, err := db.AppendResource(ctx, u.ID, r.ID, id, []byte(fmt.Sprintf("%02d", i)), 1024)
				if err != nil {
					t.Error(err)
				}
				results[i][j] = result
			})
		}
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	slots := make([]string, writers)
	for i, set := range results {
		commits := 0
		for _, a := range set {
			if !a.Replayed {
				commits++
			}
			if a.Version != set[0].Version || a.End != r.ContentSize+int64(a.Version-1)*2 {
				t.Fatal("unstable receipt")
			}
		}
		if commits != 1 {
			t.Fatalf("%d writes for one key", commits)
		}
		slots[set[0].Version-2] = fmt.Sprintf("%02d", i)
	}
	want := "answer=42\n"
	for _, s := range slots {
		want += s
	}
	head, got := readCurrent(t, db, u, r.ID)
	if got != want || head.Version != writers+1 || head.ContentSize != int64(len(want)) {
		t.Fatalf("got %q v%d", got, head.Version)
	}
	if got, err := db.ReadContent(ctx, r); err != nil || string(got) != "answer=42\n" {
		t.Fatalf("snapshot changed %q %v", got, err)
	}
	if _, err := db.AppendResource(ctx, u.ID, r.ID, ids[0], []byte("other"), 1024); !errors.Is(err, ErrAppendConflict) {
		t.Fatal(err)
	}
	if _, err := db.SaveResource(ctx, u.ID, r.ID, ResourceEdit{Name: r.Name, Filename: r.Filename, Content: []byte("stale"), BaseVersion: 1}); !errors.Is(err, ErrVersionConflict) {
		t.Fatal(err)
	}
	if _, err := db.RestoreVersion(ctx, u.ID, r.ID, 1); !errors.Is(err, ErrNotFound) {
		t.Fatal("unexpected snapshot", err)
	}
	if stats, err := db.Reconcile(ctx); err != nil || stats.SizeMismatches != 0 || stats.Bucket.Objects != 1 {
		t.Fatalf("reconciliation: %+v %v", stats, err)
	}
	save(t, db, u, r, "replace")
	if a, err := db.AppendResource(ctx, u.ID, r.ID, ids[0], []byte("00"), 1024); err != nil || !a.Replayed {
		t.Fatal("retry after replacement", err)
	}
	if _, err := db.RestoreVersion(ctx, u.ID, r.ID, head.Version); err != nil {
		t.Fatal(err)
	}
	if _, got := readCurrent(t, db, u, r.ID); got != want {
		t.Fatal("restore lost records")
	}
}

func TestAppendLimitsAndAccess(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	req := uuid.NewString()
	add := func(data []byte, limit int64) error {
		_, err := db.AppendResource(ctx, u.ID, r.ID, req, data, limit)
		return err
	}
	for _, b := range [][]byte{nil, {0xff}, {0}, bytes.Repeat([]byte("x"), MaxAppendBytes+1)} {
		if add(b, 1<<20) == nil {
			t.Fatal("invalid bytes accepted")
		}
	}
	if _, err := db.AppendResource(ctx, uuid.NewString(), r.ID, req, []byte("x"), 100); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := add([]byte("ok"), 11); !errors.Is(err, ErrAppendLimit) {
		t.Fatal(err)
	}
	setPlanLimits(t, db, 10, 11)
	if err := add([]byte("ok"), 12); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatal(err)
	}
	setPlanLimits(t, db, 10, 12)
	if err := add([]byte("ok"), 12); err != nil {
		t.Fatal(err)
	}
	if err := add([]byte("ok"), 12); err != nil {
		t.Fatal(err)
	}
	if _, err := db.TrashResource(ctx, u.ID, r.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := add([]byte("ok"), 12); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := db.PurgeResource(ctx, u.ID, r.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.db.QueryRow(ctx, "SELECT (SELECT count(*) FROM content_appends)+(SELECT count(*) FROM append_receipts)").Scan(&n); err != nil || n != 0 {
		t.Fatalf("leak: %d %v", n, err)
	}
}

func TestAppendCapacityAndCleanup(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	id := uuid.NewString()
	if _, err := db.db.Exec(ctx, "INSERT INTO append_usage(scope,entries,bytes) VALUES($1,50000,50000)", u.ID); err != nil {
		t.Fatal(err)
	}
	appendOne := func() error { _, err := db.AppendResource(ctx, u.ID, r.ID, id, []byte("entry"), 1024); return err }
	if err := appendOne(); !errors.Is(err, ErrAppendLimit) {
		t.Fatal(err)
	}
	if head, _ := readCurrent(t, db, u, r.ID); head.Version != 1 {
		t.Fatal("failed append changed head")
	}
	if _, err := db.db.Exec(ctx, "DELETE FROM append_usage"); err != nil {
		t.Fatal(err)
	}
	if err := appendOne(); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		var n, size int
		if err := db.db.QueryRow(ctx, "SELECT sum(entries),sum(bytes) FROM append_usage").Scan(&n, &size); err != nil || n != 2*want || size != 10*want {
			t.Fatalf("%d %d %v", n, size, err)
		}
	}
	check(1)
	save(t, db, u, r, "replace")
	check(1)
	if err := db.DeleteVersion(ctx, u.ID, r.ID, 2); err != nil {
		t.Fatal(err)
	}
	check(0)
}

func TestAppendBlockedAfterSeal(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	id := uuid.NewString()
	add := func() error { _, err := db.AppendResource(ctx, u.ID, r.ID, id, []byte("plaintext"), 1024); return err }
	if err := add(); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := db.db.QueryRow(ctx, "SELECT digest FROM append_receipts WHERE resource_id=$1", r.ID).Scan(&stored); err != nil || stored == contentSHA256([]byte("plaintext")) {
		t.Fatal("unprotected receipt", err)
	}
	if _, err := db.SealResource(ctx, u.ID, r.ID, 2, sealedPart(1), nil, wrappedKey(1)); err != nil {
		t.Fatal(err)
	}
	if err := add(); !errors.Is(err, ErrNotAppendable) {
		t.Fatal(err)
	}
	var n int
	if err := db.db.QueryRow(ctx, "SELECT count(*) FROM content_appends").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestAppendLiveReadersAndReopen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	url, blobs := testDatabaseURL(t), newMemoryBlobs()
	open := func() *Store {
		db, err := Open(ctx, url, bytes.Repeat([]byte{7}, 32), blobs)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		return db
	}
	first, second := open(), open()
	u, err := first.UpsertUser(ctx, "100", "alice", "Alice", "")
	if err != nil {
		t.Fatal(err)
	}
	r, err := first.CreateResource(ctx, u.ID, "Log", "log.md", []byte("日志\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	page, err := second.ReadIncrement(ctx, u.ID, r.ID, "", 64)
	if err != nil || page.More || page.Text != "日志\n" {
		t.Fatal(page, err)
	}

	const writers, rounds = 4, 12
	type record struct {
		key, text string
		result    AppendResult
	}
	records := make(chan record, writers*rounds)
	var wg sync.WaitGroup
	for i := range writers {
		db := []*Store{first, second}[i%2]
		wg.Go(func() {
			for j := range rounds {
				item := record{key: uuid.NewString(), text: fmt.Sprintf("%d/%d📝\n", i, j)}
				a, err := db.AppendResource(ctx, u.ID, r.ID, item.key, []byte(item.text), 4096)
				if err != nil || a.Replayed {
					t.Error(a, err)
					return
				}
				item.result = a
				records <- item
			}
		})
	}
	// Read partway through a record while writes are in flight, then
	// disconnect both instances before finishing the stream.
	var got bytes.Buffer
	for got.Len() < 17 {
		next, err := second.ReadIncrement(ctx, u.ID, r.ID, page.Cursor, 5)
		if err != nil || next.Version < page.Version {
			cancel()
			wg.Wait()
			t.Fatal(next, err)
		}
		got.WriteString(next.Text)
		page = next
	}
	wg.Wait()
	close(records)
	first.Close()
	second.Close()
	if t.Failed() {
		return
	}

	reopened := open()
	ordered := make([]string, writers*rounds)
	for item := range records {
		a, err := reopened.AppendResource(ctx, u.ID, r.ID, item.key, []byte(item.text), 4096)
		if err != nil || !a.Replayed || a.Version != item.result.Version || a.End != item.result.End {
			t.Fatal("receipt changed after reopening", a, err)
		}
		ordered[a.Version-2] = item.text
	}
	var want bytes.Buffer
	for _, text := range ordered {
		if text == "" {
			t.Fatal("missing revision")
		}
		want.WriteString(text)
	}
	for {
		page, err = reopened.ReadIncrement(ctx, u.ID, r.ID, page.Cursor, 7)
		if err != nil {
			t.Fatal(err)
		}
		got.WriteString(page.Text)
		if !page.More {
			break
		}
	}
	head, full := readCurrent(t, reopened, u, r.ID)
	if got.String() != want.String() || full != "日志\n"+want.String() || head.Version != 1+len(ordered) || page.Version != head.Version {
		t.Fatalf("inconsistent stream at v%d: %q vs %q", head.Version, got.String(), want.String())
	}
}

func TestAppendReceiptBudget(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	add := func(key string) (AppendResult, error) {
		return db.AppendResource(ctx, u.ID, r.ID, key, []byte("a"), 1024)
	}
	id, next := uuid.NewString(), uuid.NewString()
	if _, err := add(id); err != nil {
		t.Fatal(err)
	}
	migrateBatch(t, db, "object", true, 1, 1)
	set := func(n int) {
		if _, err := db.db.Exec(ctx, "UPDATE append_receipt_usage SET entries=$1", n); err != nil {
			t.Fatal(err)
		}
	}
	set(200000)
	if a, err := add(id); err != nil || !a.Replayed {
		t.Fatal(a, err)
	}
	if _, err := add(next); !errors.Is(err, ErrAppendLimit) {
		t.Fatal(err)
	}
	if h, _ := readCurrent(t, db, u, r.ID); h.Version != 2 || h.AppendBytes != 0 {
		t.Fatal("partial publication")
	}
	set(1)
	if _, err := db.Prune(ctx, 0, time.Now().Add(25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		var n int
		if err := db.db.QueryRow(ctx, "SELECT entries FROM append_receipt_usage").Scan(&n); err != nil || n != want {
			t.Fatal(n, err)
		}
	}
	check(0)
	if a, err := add(next); err != nil || a.Replayed {
		t.Fatal(a, err)
	}
	check(1)
	if err := db.DeleteAccount(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	check(0)
}
