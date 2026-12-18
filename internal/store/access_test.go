package store

import (
	"context"
	"testing"
	"time"
)

func countAccessLogs(t *testing.T, db *Store, outcome string) int {
	t.Helper()
	var total int
	query := `SELECT COUNT(*) FROM access_logs`
	args := []any{}
	if outcome != "" {
		query += ` WHERE outcome = $1`
		args = append(args, outcome)
	}
	if err := db.db.QueryRow(context.Background(), query, args...).Scan(&total); err != nil {
		t.Fatal(err)
	}
	return total
}

// TestRefusalsAreRecordedWhenTheyHaveAnOwner draws the line the log lives on:
// a refusal that belongs to a link is written every time, and a token nobody
// issued is not written at all, because no owner could ever read that row.
func TestRefusalsAreRecordedWhenTheyHaveAnOwner(t *testing.T) {
	db, user, resource := testDatabase(t)
	ctx := context.Background()
	meta := RequestMeta{Method: "GET", RemoteIP: "203.0.113.9"}

	unknown, err := generateToken()
	if err != nil {
		t.Fatal(err)
	}
	before := countAccessLogs(t, db, "")
	result, err := db.ConsumeToken(ctx, unknown, meta, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if result.Allowed || result.Reason != ReasonInvalid {
		t.Fatalf("an unissued token must be refused as invalid, got allowed=%v reason=%q", result.Allowed, result.Reason)
	}
	if after := countAccessLogs(t, db, ""); after != before {
		t.Fatalf("an unowned refusal must not reach access_logs, rows went %d -> %d", before, after)
	}

	share, err := db.CreateShare(ctx, user.ID, resource.ID, "临时", 30*time.Minute, 0)
	if err != nil {
		t.Fatal(err)
	}
	later := time.Now().UTC().Add(time.Hour)
	// One caller hammering a dead link folds into one row, and the row counts
	// every attempt: the earlier sampling attempt dropped them instead.
	// A second apart, so the run stays inside one fold window and the row has
	// to move its occurred_at forward as it absorbs each attempt.
	for i := 0; i < 50; i++ {
		if _, err := db.ConsumeToken(ctx, share.Token, meta, later.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if got := countAccessLogs(t, db, OutcomeExpired); got != 1 {
		t.Fatalf("one caller in one window is one row, found %d", got)
	}

	// A second caller is a different fact, so it gets its own row.
	if _, err := db.ConsumeToken(ctx, share.Token, RequestMeta{Method: "GET", RemoteIP: "198.51.100.7"}, later); err != nil {
		t.Fatal(err)
	}

	logs, err := db.ListAccess(ctx, user.ID, resource.ID, OutcomeExpired, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 {
		t.Fatalf("each caller must be recorded separately, found %d rows", len(logs))
	}
	total := 0
	for _, item := range logs {
		total += item.Hits
	}
	if total != 51 {
		t.Fatalf("folding must not lose attempts, counted %d of 51", total)
	}
	for _, item := range logs {
		if item.Hits > 1 && !item.FirstAt.Before(item.OccurredAt) {
			t.Fatalf("a folded row must keep when the run started, got %s -> %s", item.FirstAt, item.OccurredAt)
		}
	}
}

// TestFoldingIsBoundedByItsWindow keeps the fold from becoming an unbounded
// bucket: once the window passes, the next attempt starts a new row, so the
// log still shows when something came back.
func TestFoldingIsBoundedByItsWindow(t *testing.T) {
	db, user, resource := testDatabase(t)
	ctx := context.Background()
	meta := RequestMeta{Method: "GET", RemoteIP: "203.0.113.9"}

	share, err := db.CreateShare(ctx, user.ID, resource.ID, "临时", time.Minute, 0)
	if err != nil {
		t.Fatal(err)
	}
	first := time.Now().UTC().Add(time.Hour)
	if _, err := db.ConsumeToken(ctx, share.Token, meta, first); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ConsumeToken(ctx, share.Token, meta, first.Add(2*accessFoldWindow)); err != nil {
		t.Fatal(err)
	}
	if got := countAccessLogs(t, db, OutcomeExpired); got != 2 {
		t.Fatalf("a hit past the window starts a new row, found %d", got)
	}
}

func TestListAccessPageReturnsTotalAndStablePages(t *testing.T) {
	db, user, resource := testDatabase(t)
	ctx := context.Background()
	event := AccessEvent{
		OwnerID: user.ID, ResourceID: resource.ID, ResourceName: resource.Name,
		Outcome: OutcomeSuccess, Status: 200,
	}
	for i := 0; i < 25; i++ {
		if err := db.RecordAccess(ctx, event, RequestMeta{Method: "GET", Path: "/d/example"}); err != nil {
			t.Fatal(err)
		}
	}

	first, total, err := db.ListAccessPage(ctx, user.ID, resource.ID, OutcomeSuccess, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 25 || len(first) != 10 {
		t.Fatalf("first page: total=%d rows=%d, want 25 and 10", total, len(first))
	}
	last, total, err := db.ListAccessPage(ctx, user.ID, resource.ID, OutcomeSuccess, 10, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total != 25 || len(last) != 5 {
		t.Fatalf("last page: total=%d rows=%d, want 25 and 5", total, len(last))
	}
	for _, older := range last {
		for _, newer := range first {
			if older.ID == newer.ID {
				t.Fatalf("row %s appeared on two pages", older.ID)
			}
		}
	}
}

// TestDeliveriesAreNeverFolded keeps the fold off the outcome the owner
// published the link to get.
func TestDeliveriesAreNeverFolded(t *testing.T) {
	db, user, resource := testDatabase(t)
	ctx := context.Background()
	meta := RequestMeta{Method: "GET", RemoteIP: "203.0.113.9"}
	event := AccessEvent{
		OwnerID: user.ID, ResourceID: resource.ID, ResourceName: resource.Name,
		LinkID: "", LinkName: "长期", Outcome: OutcomeSuccess, Status: 200, Detail: "link accepted",
	}
	share, err := db.CreateShare(ctx, user.ID, resource.ID, "长期", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	event.LinkID = share.ID
	for i := 0; i < 3; i++ {
		if err := db.RecordAccess(ctx, event, meta); err != nil {
			t.Fatal(err)
		}
	}
	if got := countAccessLogs(t, db, OutcomeSuccess); got != 3 {
		t.Fatalf("every delivery must be its own row, found %d", got)
	}
}

// TestEveryUseIsRecordedWithIt pins the rule the delivery path rests on: a
// use of a link is spent and recorded in one write. If the record cannot be
// written, the use is not spent and the caller is told nothing went through,
// so content can never leave without a row naming who took it.
func TestEveryUseIsRecordedWithIt(t *testing.T) {
	db, user, resource := testDatabase(t)
	ctx := context.Background()
	share, err := db.CreateShare(ctx, user.ID, resource.ID, "web-01", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	meta := RequestMeta{Method: "GET", RemoteIP: "203.0.113.9", Path: "/d/x"}

	for i := 1; i <= 3; i++ {
		result, err := db.ConsumeToken(ctx, share.Token, meta, time.Now().UTC())
		if err != nil || !result.Allowed || result.AccessID == "" {
			t.Fatalf("use %d: %+v %v", i, result, err)
		}
		if got := countAccessLogs(t, db, OutcomeSuccess); got != i {
			t.Fatalf("use %d left %d success rows", i, got)
		}
	}
	logs, err := db.ListAccess(ctx, user.ID, resource.ID, OutcomeSuccess, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range logs {
		if row.LinkName != "web-01" || row.RemoteIP != "203.0.113.9" || row.Status != 200 || row.Version != resource.Version {
			t.Fatalf("the row does not describe the use: %+v", row)
		}
	}

	// The record cannot be written: the use must not be spent either.
	if _, err := db.db.Exec(ctx, `
CREATE FUNCTION refuse_access_log() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'access log unavailable'; END $$;
CREATE TRIGGER refuse_access_log BEFORE INSERT ON access_logs FOR EACH ROW EXECUTE FUNCTION refuse_access_log();
`); err != nil {
		t.Fatal(err)
	}
	result, err := db.ConsumeToken(ctx, share.Token, meta, time.Now().UTC())
	if err == nil || result.Allowed {
		t.Fatalf("a use whose record failed went through: %+v %v", result, err)
	}
	if _, err := db.db.Exec(ctx, `DROP TRIGGER refuse_access_log ON access_logs`); err != nil {
		t.Fatal(err)
	}
	live, err := db.ListShares(ctx, user.ID, resource.ID, time.Now().UTC())
	if err != nil || len(live) != 1 || live[0].UsedCount != 3 {
		t.Fatalf("the failed use was spent: %+v %v", live, err)
	}

	// A delivery that ends without content corrects its row, and the row no
	// longer claims a version went out.
	if err := db.AmendAccess(ctx, logs[0].ID, OutcomeUpstreamError, 502, "upstream timed out", false); err != nil {
		t.Fatal(err)
	}
	amended, err := db.ListAccess(ctx, user.ID, resource.ID, OutcomeUpstreamError, 10)
	if err != nil || len(amended) != 1 || amended[0].Status != 502 || amended[0].Version != 0 || amended[0].Detail != "upstream timed out" {
		t.Fatalf("the correction did not land: %+v %v", amended, err)
	}
}

func TestPruneIndependentSchemas(t *testing.T) {
	db, _, _ := testDatabase(t)
	ctx := context.Background()
	conn, err := db.db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(pruneLockKey)); err != nil {
		t.Fatal(err)
	}
	defer conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", int64(pruneLockKey))
	if _, err := db.db.Exec(ctx, "INSERT INTO compacted_keys VALUES ('old','new',now()-interval '1 hour')"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Prune(ctx, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.db.QueryRow(ctx, "SELECT count(*) FROM compacted_keys").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
