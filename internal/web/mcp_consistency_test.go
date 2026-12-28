package web

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"plainmote/internal/store"
)

func TestMCPUpdateRetryAcrossCompaction(t *testing.T) {
	url := testDatabaseURL(t)
	d, u, r := testDatabaseAt(t, url, store.Options{D2: os.Getenv("PLAINMOTE_TEST_D2") == "1", InlineText: os.Getenv("PLAINMOTE_TEST_INLINE_TEXT") == "1"})
	ctx := t.Context()
	app := newTestApp(d)
	app.cfg.MCPCollaboration = true
	token := mcpToken(t, d, u, "read write append", testMCPResource).AccessToken
	link, err := d.CreateShareWithPermission(ctx, u.ID, r.ID, "", 0, 0, "edit")
	if err != nil {
		t.Fatal(err)
	}
	add := toolCall(t, app, token, "append_resource", map[string]any{"resource": r.ID, "text": "line", "request_id": uuid.NewString()})
	if add.isError {
		t.Fatal(add.texts)
	}
	head := func() Resource {
		v, err := d.ResourceForOwner(ctx, u.ID, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := head()
	wantHistory := 0
	if strings.HasPrefix(before.ContentKey, "d2:") {
		wantHistory = 1
	}
	if before.ContentSHA256 != "" || before.Version != 2 {
		t.Fatal("expected an uncompacted append")
	}
	for _, compact := range []bool{false, true} {
		if compact && wantHistory == 1 {
			conn, err := pgx.Connect(ctx, url)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(context.Background())
			if _, err = conn.Exec(ctx, "UPDATE d2_segments SET created_at=now()-interval '2 days' WHERE resource_id=$1", r.ID); err != nil {
				t.Fatal(err)
			}
			if n, err := d.MaintainD2(ctx); err != nil || n != before.ContentSize {
				t.Fatal("D2 pack", n, err)
			}
		} else if compact {
			report, err := d.MigrateBodies(ctx, store.Migration{To: "object", Apply: true, Limit: 2})
			if err != nil || report.Moved != 1 || head().ContentSHA256 == "" {
				t.Fatal(report, err)
			}
		}
		update := func(base int, body string, fields map[string]any) toolAnswer {
			fields["resource"], fields["base_version"], fields["content"] = r.ID, base, body
			return toolCall(t, app, token, "update_resource", fields)
		}
		for _, base := range []int{1, 2} {
			got := update(base, "answer=42\nline", map[string]any{})
			if got.isError || got.structured["version"] != float64(2) || got.structured["new_version"] != false {
				t.Errorf("compacted=%v base=%d: expected no-op, got %v", compact, base, got.texts)
			}
		}
		for _, attrs := range []map[string]any{{"name": "stale"}, {"filename": "old.bin"}} {
			if got := update(1, "answer=42\nline", attrs); !got.isError {
				t.Errorf("accepted stale metadata %v", attrs)
			}
		}
		if got := update(1, "different", map[string]any{}); !got.isError {
			t.Error("accepted stale text")
		}
		now := head()
		if !now.UpdatedAt.Equal(before.UpdatedAt) || now.Name != before.Name || now.Filename != before.Filename || now.Version != before.Version {
			t.Fatal("retry changed resource metadata")
		}
		links, err := d.ListShares(ctx, u.ID, r.ID, time.Now())
		if err != nil || len(links) != 1 || links[0].ID != link.ID || links[0].Permission != "edit" {
			t.Fatal("link changed", err)
		}
		if n, err := d.HistoryCount(ctx, u.ID, r.ID); err != nil || n != wantHistory {
			t.Fatal(n, err)
		}
	}
}

func TestMCPConcurrentTagAdditions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	url := testDatabaseURL(t)
	db, err := store.Open(ctx, url, bytes.Repeat([]byte{7}, 32), newMemoryBlobs())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	u, err := db.UpsertUser(ctx, "100", "alice", "Alice", "")
	if err != nil {
		t.Fatal(err)
	}
	r, err := db.CreateResource(ctx, u.ID, "Example", "example.conf", []byte("answer=42\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	app := newTestApp(db)
	tokens := []string{mcpToken(t, db, u, "read write", testMCPResource).AccessToken, mcpToken(t, db, u, "read write", testMCPResource).AccessToken}
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "SELECT id FROM users WHERE id=$1 FOR UPDATE", u.ID); err != nil {
		t.Fatal(err)
	}
	// Both callers must resolve the original tags before either can write.
	done := make(chan bool, 2)
	for i, tag := range []string{"alpha", "beta"} {
		go func() {
			req := mcpRequest{token: tokens[i], version: mcpModernVersion, modern: true, method: "tools/call", params: map[string]any{"name": "tag_resource", "arguments": map[string]any{"resource": r.ID, "add": []string{tag}}}}
			response, answer := req.send(app)
			result, ok := answer["result"].(map[string]any)
			done <- response.Code == 200 && ok && result["isError"] != true
		}()
	}
	for {
		var n int
		// The second writer can queue behind the first on the tuple lock.
		err := tx.QueryRow(ctx, `WITH RECURSIVE waiting(pid) AS (
 SELECT pg_backend_pid() UNION SELECT l.pid FROM pg_locks l JOIN waiting w ON w.pid=ANY(pg_blocking_pids(l.pid)) WHERE NOT l.granted
 ) SELECT count(*)-1 FROM waiting`).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		if n >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	first, second := <-done, <-done
	if !first || !second {
		t.Fatal("tag update failed")
	}
	head, err := db.ResourceForOwner(ctx, u.ID, r.ID)
	if err != nil || len(head.Tags) != 2 || head.Tags[0] != "alpha" || head.Tags[1] != "beta" {
		t.Fatal(head.Tags, err)
	}
}

func TestMCPRecentlyUpdatedPagination(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	app := newTestApp(d)
	app.cfg.MCPCollaboration = true
	token := mcpToken(t, d, u, "read write append", testMCPResource).AccessToken
	create := func(i int) Resource {
		name := fmt.Sprintf("report-%d.txt", i)
		file, err := d.CreateResource(ctx, u.ID, name, name, []byte("report"), "")
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	oldest := create(0)
	for i := 1; i < mcpListPage; i++ {
		create(i)
	}
	if out := toolCall(t, app, token, "append_resource", map[string]any{"resource": r.ID, "text": "latest", "request_id": uuid.NewString()}); out.isError {
		t.Fatal(out.texts)
	}
	first := toolCall(t, app, token, "list_resources", map[string]any{}).structured
	items := first["resources"].([]any)
	if len(items) != mcpListPage || items[0].(map[string]any)["id"] != r.ID {
		t.Error("recently appended file was not first")
	}
	create(mcpListPage)
	second := toolCall(t, app, token, "list_resources", map[string]any{"cursor": first["next_cursor"]}).structured
	rest := second["resources"].([]any)
	if len(rest) != 1 || rest[0].(map[string]any)["id"] != oldest.ID || second["next_cursor"] != nil {
		t.Fatalf("page drift after insert: %d results", len(rest))
	}
	// The old cursor encoded "o50", an offset in creation order.
	if old := toolCall(t, app, token, "list_resources", map[string]any{"cursor": "bzUw"}); !old.isError {
		t.Fatal("accepted a legacy offset in update order")
	}
}
