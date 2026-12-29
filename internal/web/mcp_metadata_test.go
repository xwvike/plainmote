package web

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

func TestMCPActiveShareLookup(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := t.Context()
	app := newTestApp(db)
	token := mcpToken(t, db, u, "read share", testMCPResource).AccessToken
	list := func(args map[string]any) toolAnswer {
		t.Helper()
		got := toolCall(t, app, token, "list_resources", args)
		if got.isError {
			t.Fatal(got.texts)
		}
		return got
	}
	count := func(got toolAnswer) int {
		t.Helper()
		return int(got.structured["resources"].([]any)[0].(map[string]any)["share_links"].(float64))
	}
	if got := list(nil); count(got) != 0 || got.structured["shares"] != nil {
		t.Fatal(got)
	}
	if got := list(map[string]any{"shares_for": r.ID}); len(got.structured["shares"].([]any)) != 0 {
		t.Fatal(got)
	}
	create := func(name string, max int) store.Link {
		t.Helper()
		l, err := db.CreateShare(ctx, u.ID, r.ID, name, time.Hour, max)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	one := create("one use", 1)
	exhausted := create("spent", 1)
	if _, err := db.ConsumeToken(ctx, exhausted.Token, store.RequestMeta{Method: "GET"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	revoked := create("revoked", 0)
	if err := db.RevokeLink(ctx, u.ID, r.ID, revoked.ID); err != nil {
		t.Fatal(err)
	}
	other, err := db.CreateShareWithPermission(ctx, u.ID, r.ID, "edit", 0, 0, "edit")
	if err != nil {
		t.Fatal(err)
	}
	url := "https://cfg.test" + shareAddress(one.Token, r.Filename)
	got := list(map[string]any{"shares_for": url})
	if count(got) != 2 || got.structured["total"] != float64(1) || got.structured["next_cursor"] != nil {
		t.Fatal(got)
	}
	body := strings.Join(got.texts, "")
	for _, secret := range []string{one.Token, other.Token, revoked.ID, exhausted.ID, "token_hash", "owner_key", "sealed_key", "answer=42", "/d/"} {
		if strings.Contains(body, secret) {
			t.Fatal("leaked credentials, inactive link or content")
		}
	}
	shares := got.structured["shares"].([]any)
	if len(shares) != 2 {
		t.Fatal(len(shares))
	}
	for _, value := range shares {
		link := value.(map[string]any)
		if link["url"] != nil || link["used_count"] != float64(0) || link["created_at"] == nil {
			t.Fatal(link)
		}
		switch link["link_id"] {
		case one.ID:
			if link["name"] != "one use" || link["permission"] != "read" || link["max_uses"] != float64(1) || link["expires_at"] == nil {
				t.Fatal(link)
			}
		case other.ID:
			if link["permission"] != "edit" || link["expires_at"] != nil {
				t.Fatal(link)
			}
		default:
			t.Fatal(link)
		}
	}
	if out := toolCall(t, app, token, "unshare_resource", map[string]any{"resource": r.ID, "link": one.ID}); out.isError || out.structured["revoked"] != float64(1) {
		t.Fatal(out)
	}
	if got := list(map[string]any{"shares_for": r.Filename}); count(got) != 1 || got.structured["shares"].([]any)[0].(map[string]any)["link_id"] != other.ID {
		t.Fatal(got)
	}
	bob, err := db.UpsertUser(ctx, "202", "bob", "Bob", "")
	if err != nil {
		t.Fatal(err)
	}
	foreign := mcpToken(t, db, bob, "read", testMCPResource).AccessToken
	for _, ref := range []string{r.ID, url, r.ID[:8], r.Filename} {
		got := toolCall(t, app, foreign, "list_resources", map[string]any{"shares_for": ref})
		if !got.isError || got.structured != nil || !strings.HasPrefix(got.texts[0], "not_found:") || strings.Contains(got.texts[0], one.Token) {
			t.Fatal("cross-account share metadata")
		}
	}
	for range mcpListPage {
		create("page", 0)
	}
	first := list(map[string]any{"shares_for": r.ID})
	cursor := first.structured["next_cursor"]
	if cursor == nil || count(first) != mcpListPage+1 || len(first.structured["shares"].([]any)) != mcpListPage {
		t.Fatal("first page")
	}
	last := first.structured["shares"].([]any)[mcpListPage-1].(map[string]any)["link_id"].(string)
	if err := db.RevokeLink(ctx, u.ID, r.ID, last); err != nil {
		t.Fatal(err)
	}
	next := list(map[string]any{"shares_for": r.ID, "cursor": cursor})
	if count(next) != mcpListPage || len(next.structured["shares"].([]any)) != 1 || next.structured["next_cursor"] != nil || next.structured["shares"].([]any)[0].(map[string]any)["link_id"].(string) <= last {
		t.Fatal("bad share continuation")
	}
	second, err := db.CreateResource(ctx, u.ID, "", "other.txt", []byte("second"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range []map[string]any{{"shares_for": second.ID, "cursor": cursor}, {"cursor": cursor}, {"shares_for": r.ID, "cursor": "bad"}, {"shares_for": r.ID, "query": "file"}, {"shares_for": nil}, {"shares_for": ""}} {
		if got := toolCall(t, app, token, "list_resources", args); !got.isError || !strings.HasPrefix(got.texts[0], "invalid_arguments:") {
			t.Fatal(got)
		}
	}
}

func TestMCPAppendMessagesAndReadMetadata(t *testing.T) {
	db, u, r := testDatabaseWithOptions(t, store.Options{D2: true})
	app := newTestApp(db)
	app.cfg.MCPCollaboration = true
	token := mcpToken(t, db, u, "read write append", testMCPResource).AccessToken
	callTool := func(name string, args map[string]any) map[string]any {
		t.Helper()
		args["resource"] = r.ID
		got := toolCall(t, app, token, name, args)
		if got.isError {
			t.Fatal(got.texts)
		}
		return got.structured
	}
	req := map[string]any{"resource": r.Filename, "request_id": uuid.NewString(), "text": "tail\n"}
	for _, bad := range []any{nil, 42, "line\nbreak", "a\u2028b", strings.Repeat("界", 201)} {
		req["message"] = bad
		got := toolCall(t, app, token, "append_resource", req)
		if !got.isError || !strings.HasPrefix(got.texts[0], "invalid_arguments:") {
			t.Fatal(got)
		}
	}
	req["message"] = "  第一轮  "
	for _, replay := range []bool{false, true} {
		got := toolCall(t, app, token, "append_resource", req)
		if got.isError || got.structured["replayed"] != replay || got.structured["version"] != float64(2) {
			t.Fatal(got)
		}
	}
	req["message"] = "changed"
	if got := toolCall(t, app, token, "append_resource", req); !got.isError || !strings.HasPrefix(got.texts[0], "idempotency_conflict:") {
		t.Fatal(got)
	}
	check := func(head int) {
		t.Helper()
		read := callTool("read_resource", map[string]any{"version": 2})
		if read["version"] != float64(2) || read["current_version"] != float64(head) || read["message"] != "第一轮" || read["sha256"] != fmt.Sprintf("%x", sha256.Sum256([]byte("answer=42\ntail\n"))) {
			t.Fatal(read)
		}
	}
	check(2)
	callTool("append_resource", map[string]any{"request_id": uuid.NewString(), "text": strings.Repeat("x", 6000)})
	check(3)
	part := callTool("read_resource", map[string]any{"limit": 4096})
	if part["message"] != nil || part["sha256"] != nil || part["next_offset"] == nil {
		t.Fatal("inherited note or hashed a partial page")
	}
	history := callTool("list_versions", map[string]any{"limit": 2})
	if history["next_before"] != float64(2) || history["versions"].([]any)[1].(map[string]any)["message"] != "第一轮" {
		t.Fatal(history)
	}
	if final := callTool("list_versions", map[string]any{"before": history["next_before"]}); final["next_before"] != nil {
		t.Fatal(final)
	}
	callTool("tag_resource", map[string]any{"add": []string{"memo"}})
	folder, err := db.CreateFolder(t.Context(), u.ID, "", "notes")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		moved := callTool("move_resource", map[string]any{"folder": folder.ID})
		if moved["version"] != float64(3) || moved["tags"].([]any)[0] != "memo" {
			t.Fatal(moved)
		}
	}
}
