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
	for _, name := range []string{"read_resource", "read_increments", "ack_increments", "list_resources", "update_resource", "delete_resource", "share_resource"} {
		if status, code := send(writer.AccessToken, name); status != http.StatusForbidden || code != rpcInsufficientScope {
			t.Fatal(name, status, code)
		}
	}
	for _, token := range []string{reader.AccessToken, old.AccessToken} {
		if status, _ := send(token, "append_resource"); status != 403 {
			t.Fatal("implicit append", status)
		}
	}
	for _, version := range []string{mcpModernVersion, mcpLegacyVersion} {
		res, _ := mcpRequest{token: reader.AccessToken, version: version, modern: version == mcpModernVersion, method: "tools/list"}.send(app)
		if res.Code != 200 || !strings.Contains(res.Body.String(), "ack_increments") {
			t.Fatal("tool discovery", version)
		}
	}
	identity := toolCall(t, app, writer.AccessToken, "agent_identity", map[string]any{})
	if identity.isError || identity.structured["scope"] != "append" || identity.structured["agent_id"] == nil {
		t.Fatal(identity)
	}
	instance := uuid.NewString()
	req := map[string]any{"resource": r.ID, "instance_id": instance, "request_id": uuid.NewString(), "text": "交接📝\n"}
	req["agent_id"] = uuid.NewString()
	if !toolCall(t, app, writer.AccessToken, "append_resource", req).isError {
		t.Fatal("forged attribution")
	}
	delete(req, "agent_id")
	for _, replayed := range []bool{false, true} {
		got := toolCall(t, app, writer.AccessToken, "append_resource", req)
		if got.isError || got.structured["replayed"] != replayed || got.structured["agent_id"] != identity.structured["agent_id"] || got.structured["instance_id"] != instance || got.structured["end"] != nil {
			t.Fatal(got)
		}
	}
	req["text"] = "changed"
	if !toolCall(t, app, writer.AccessToken, "append_resource", req).isError {
		t.Fatal("conflicting retry")
	}
	args := map[string]any{"resource": r.ID}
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
	ack := map[string]any{"resource": r.ID, "ack": read.structured["ack"]}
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

func TestMCPStepUpAndBooleanErrors(t *testing.T) {
	db, u, r := testDatabase(t)
	app := newTestApp(db)
	app.cfg.MCPCollaboration = true
	tokens := mcpToken(t, db, u, "read append", testMCPResource)

	// Non-boolean arguments should report "boolean", not "whole number".
	out := toolCall(t, app, tokens.AccessToken, "read_increments", map[string]any{"resource": r.ID, "resync": "yes"})
	if !out.isError || !strings.Contains(strings.Join(out.texts, " "), "must be a boolean") {
		t.Fatalf("expected boolean type error, got %+v", out)
	}

	// If MCPCollaboration is later disabled, step-up challenges must not ask
	// for the disabled append scope.
	app.cfg.MCPCollaboration = false
	res, _ := mcpRequest{
		token:   tokens.AccessToken,
		version: mcpModernVersion,
		modern:  true,
		method:  "tools/call",
		params:  map[string]any{"name": "create_resource", "arguments": map[string]any{}},
	}.send(app)
	if res.Code != http.StatusForbidden {
		t.Fatalf("got %d want 403", res.Code)
	}
	www := res.Header().Get("WWW-Authenticate")
	if !strings.Contains(www, `scope="read write"`) || strings.Contains(www, "append") {
		t.Fatalf("unexpected WWW-Authenticate: %q", www)
	}
}
