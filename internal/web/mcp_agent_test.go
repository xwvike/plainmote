package web

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestMCPCollaboration(t *testing.T) {
	db, u, r := testDatabase(t)
	app := newTestApp(db)
	ctx := context.Background()
	writer := mcpToken(t, db, u, "append", testMCPResource)
	reader := mcpToken(t, db, u, "read", testMCPResource)
	old := mcpToken(t, db, u, "read write share", testMCPResource)
	send := func(token, name string) (int, int) {
		res, answer := mcpRequest{token: token, version: mcpModernVersion, modern: true, method: "tools/call", params: map[string]any{"name": name, "arguments": map[string]any{}}}.send(app)
		if res.Code == 401 {
			return res.Code, 0
		}
		return res.Code, rpcCode(answer)
	}
	if _, code := send(writer.AccessToken, "agent_identity"); code != rpcInvalidParams {
		t.Fatal("tool enabled by default")
	}
	app.cfg.MCPCollaboration = true
	for _, version := range []string{mcpModernVersion, mcpLegacyVersion} {
		res, _ := mcpRequest{token: reader.AccessToken, version: version, modern: version == mcpModernVersion, method: "tools/list"}.send(app)
		if res.Code != 200 || !strings.Contains(res.Body.String(), "ack_increments") {
			t.Fatal("tool discovery", version)
		}
	}
	identity := toolCall(t, app, writer.AccessToken, "agent_identity", map[string]any{})
	if identity.isError || identity.structured["scope"] != "mcp" || identity.structured["agent_id"] == nil {
		t.Fatal(identity)
	}
	instance := uuid.NewString()
	req := map[string]any{"resource": r.ID, "instance_id": instance, "request_id": uuid.NewString(), "text": "交接📝\n"}
	req["agent_id"] = uuid.NewString()
	if !toolCall(t, app, writer.AccessToken, "append_resource", req).isError {
		t.Fatal("forged attribution")
	}
	delete(req, "agent_id")
	for _, ref := range []string{strings.ReplaceAll(r.ID, "-", ""), "00000000-0000-0000-0000-000000000000", "notes.txt"} {
		req["resource"] = ref
		if bad := toolCall(t, app, writer.AccessToken, "append_resource", req); !bad.isError || !strings.Contains(strings.Join(bad.texts, ""), "list_resources") {
			t.Fatal(bad)
		}
	}
	req["resource"] = strings.ToUpper(r.ID)
	for _, replayed := range []bool{false, true} {
		got := toolCall(t, app, writer.AccessToken, "append_resource", req)
		req["resource"] = r.ID
		if got.isError || got.structured["replayed"] != replayed || got.structured["agent_id"] != identity.structured["agent_id"] || got.structured["instance_id"] != instance || got.structured["end"] != nil {
			t.Fatal(got)
		}
	}
	req["text"] = "changed"
	if !toolCall(t, app, writer.AccessToken, "append_resource", req).isError {
		t.Fatal("conflicting retry")
	}
	args := map[string]any{"resource": strings.ToUpper(r.ID)}
	read := toolCall(t, app, reader.AccessToken, "read_increments", args)
	if read.isError || read.structured["text"] != "answer=42\n交接📝\n" || read.structured["authors"].([]any)[0].(map[string]any)["agent_id"] != identity.structured["agent_id"] {
		t.Fatal(read)
	}
	_, access, err := db.OAuthAccessUser(ctx, reader.AccessToken, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	refreshed, err := db.RefreshOAuthToken(ctx, reader.RefreshToken, access.ClientID, "read", testMCPResource, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ack := map[string]any{"resource": strings.ToUpper(r.ID), "ack": read.structured["ack"]}
	for range 2 {
		if out := toolCall(t, app, refreshed.AccessToken, "ack_increments", ack); out.isError || out.structured["position"] != read.structured["end"] {
			t.Fatal(out)
		}
	}
	if out := toolCall(t, app, reader.AccessToken, "read_increments", args); out.isError || out.structured["text"] != "" || out.structured["ack"] != nil {
		t.Fatal(out)
	}
	if out := toolCall(t, app, old.AccessToken, "read_resource", args); out.isError || out.structured["text"] != read.structured["text"] {
		t.Fatal(out)
	}
	if out := toolCall(t, app, old.AccessToken, "update_resource", map[string]any{"resource": r.ID, "base_version": 1, "content": "stale"}); !out.isError {
		t.Fatal("lost append")
	}
	bob, err := db.UpsertUser(ctx, "204", "bob", "Bob", "")
	if err != nil {
		t.Fatal(err)
	}
	other := mcpToken(t, db, bob, "read append", testMCPResource)
	for name, in := range map[string]map[string]any{"append_resource": req, "read_increments": args, "ack_increments": ack} {
		if !toolCall(t, app, other.AccessToken, name, in).isError {
			t.Fatal("cross-account", name)
		}
	}
	if err := db.RevokeOAuthGrant(ctx, u.ID, access.GrantID); err != nil {
		t.Fatal(err)
	}
	if status, _ := send(refreshed.AccessToken, "read_increments"); status != 401 {
		t.Fatal("revoked", status)
	}
}

func TestMCPBooleanErrorsAndDisabledCollaboration(t *testing.T) {
	db, u, r := testDatabase(t)
	app := newTestApp(db)
	app.cfg.MCPCollaboration = true
	tokens := mcpToken(t, db, u, "", testMCPResource)

	// Non-boolean arguments should report "boolean", not "whole number".
	out := toolCall(t, app, tokens.AccessToken, "read_increments", map[string]any{"resource": r.ID, "resync": "yes"})
	if !out.isError || !strings.Contains(strings.Join(out.texts, " "), "must be a boolean") {
		t.Fatalf("expected boolean type error, got %+v", out)
	}

	// Disabling MCPCollaboration hides collaboration tools while regular tools keep working.
	app.cfg.MCPCollaboration = false
	res, answer := mcpRequest{
		token:   tokens.AccessToken,
		version: mcpModernVersion,
		modern:  true,
		method:  "tools/call",
		params:  map[string]any{"name": "append_resource", "arguments": map[string]any{}},
	}.send(app)
	if res.Code != http.StatusOK || rpcCode(answer) != rpcInvalidParams {
		t.Fatalf("disabled collaboration tool: %d %d", res.Code, rpcCode(answer))
	}
	if created := toolCall(t, app, tokens.AccessToken, "create_resource", map[string]any{"content": "still works"}); created.isError {
		t.Fatalf("regular tool failed with collaboration off: %v", created.texts)
	}
}

func TestMCPAgentReferences(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := t.Context()
	app := newTestApp(db)
	app.cfg.MCPCollaboration = true
	token := mcpToken(t, db, u, "read write share append", testMCPResource).AccessToken
	call := func(name string, args map[string]any) toolAnswer {
		t.Helper()
		got := toolCall(t, app, token, name, args)
		if got.isError || got.structured["id"] != r.ID || !strings.Contains(got.texts[0], r.ID) {
			t.Fatalf("%s: %v", name, got)
		}
		return got
	}
	link, err := db.CreateShare(ctx, u.ID, r.ID, "", time.Hour, 1)
	if err != nil {
		t.Fatal(err)
	}
	share := "https://cfg.test" + shareAddress(link.Token, r.Filename)
	bob, err := db.UpsertUser(ctx, "901", "bob", "Bob", "")
	if err != nil {
		t.Fatal(err)
	}
	foreign := mcpToken(t, db, bob, "read append", testMCPResource).AccessToken
	for _, ref := range []string{r.Name, r.Filename, r.ID[:8], share} {
		for name, args := range map[string]map[string]any{
			"append_resource": {"request_id": uuid.NewString(), "text": "oops"},
			"read_increments": {},
			"ack_increments":  {"ack": "invalid"},
		} {
			args["resource"] = ref
			got := toolCall(t, app, foreign, name, args)
			if !got.isError || !strings.HasPrefix(got.texts[0], "not_found:") || strings.Contains(got.texts[0], link.Token) {
				t.Fatal("cross-account lookup", name)
			}
		}
	}
	req := map[string]any{"resource": r.Filename, "text": "tail", "request_id": uuid.NewString()}
	if out := call("append_resource", req); out.structured["replayed"] != false {
		t.Fatal(out)
	}
	for _, ref := range []string{r.Name, strings.ToUpper(r.ID[:6]), "https://cfg.test/resources/" + r.ID, share, r.ID} {
		req["resource"] = ref
		if out := call("append_resource", req); out.structured["replayed"] != true {
			t.Fatal(out)
		}
	}
	page := call("read_increments", map[string]any{"resource": share})
	if page.structured["text"] != "answer=42\ntail" {
		t.Fatal(page)
	}
	ack := map[string]any{"resource": r.ID[:8], "ack": page.structured["ack"]}
	if got := call("ack_increments", ack); got.structured["position"] != page.structured["end"] {
		t.Fatal(got)
	}
	if got := call("read_increments", map[string]any{"resource": r.Name}); got.structured["text"] != "" {
		t.Fatal(got)
	}
	if links, err := db.ListShares(ctx, u.ID, r.ID, time.Now()); err != nil || len(links) != 1 || links[0].UsedCount != 0 {
		t.Fatal("link consumed", err)
	}
	// A different file can have the same name and even a UUID as its title.
	folder, err := db.CreateFolder(ctx, u.ID, "", "other")
	if err != nil {
		t.Fatal(err)
	}
	other, err := db.CreateResourceWithFallbackUploadInFolder(ctx, u.ID, folder.ID, "", r.ID, r.Filename, []byte("different"), "")
	if err != nil {
		t.Fatal(err)
	}
	call("read_increments", map[string]any{"resource": r.ID})
	for name, args := range map[string]map[string]any{
		"append_resource": {"request_id": uuid.NewString(), "text": "oops"},
		"read_increments": {},
		"ack_increments":  ack,
	} {
		for ref, code := range map[string]string{
			r.Filename:                                   "ambiguous_resource:",
			"https://foreign.test/resources/" + r.ID:     "not_found:",
			"https://someone@cfg.test/resources/" + r.ID: "not_found:",
		} {
			args["resource"] = ref
			got := toolCall(t, app, token, name, args)
			if !got.isError || !strings.HasPrefix(got.texts[0], code) {
				t.Fatalf("%s: %v", name, got)
			}
		}
	}
	renamed := call("update_resource", map[string]any{"resource": r.Name, "base_version": 2, "filename": "renamed.conf", "content": "answer=42\ntail"})
	if renamed.structured["name"] != r.Name || renamed.structured["filename"] != "renamed.conf" || !strings.Contains(renamed.texts[0], "renamed.conf") {
		t.Fatal("filename-only rename", renamed)
	}
	req["resource"] = r.Filename
	if got := toolCall(t, app, token, "append_resource", req); !got.isError || !strings.HasPrefix(got.texts[0], "idempotency_conflict:") {
		t.Fatal("redirected append", got)
	}
	ack["resource"] = r.Filename
	if got := toolCall(t, app, token, "ack_increments", ack); !got.isError || !strings.HasPrefix(got.texts[0], "resync_required:") {
		t.Fatal("redirected ack", got)
	}
	if got := toolCall(t, app, token, "read_increments", map[string]any{"resource": other.ID}); got.structured["text"] != "different" {
		t.Fatal(got)
	}
}
