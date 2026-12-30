package web

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

func TestMCPLegacyProjectTools(t *testing.T) {
	d, u, out := testDatabase(t)
	ctx := context.Background()
	c := signedIn(t, d, u)
	app := c.app
	app.cfg.MCPCollaboration = true
	folder, err := d.CreateFolder(ctx, u.ID, "", "Project A")
	if err != nil {
		t.Fatal(err)
	}
	sub, err := d.CreateFolder(ctx, u.ID, folder.ID, "src")
	if err != nil {
		t.Fatal(err)
	}
	other, err := d.CreateFolder(ctx, u.ID, "", "Project B")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.MoveResource(ctx, u.ID, out.ID, other.ID); err != nil {
		t.Fatal(err)
	}
	in, err := d.CreateResourceWithFallbackUploadInFolder(ctx, u.ID, sub.ID, "", out.Name, out.Filename, []byte("inside"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetResourceTags(ctx, u.ID, out.ID, []string{"secret"}); err != nil {
		t.Fatal(err)
	}
	link, err := d.CreateShare(ctx, u.ID, out.ID, "external", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	redirect := "https://app.test/cb"
	client := registerClient(t, app, redirect)
	verifier, ch := testPKCE()
	// Older connections must keep their original boundary after the upgrade.
	registered, err := d.OAuthClient(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	grant := func(id string) string {
		t.Helper()
		code, err := d.CreateOAuthCode(ctx, store.OAuthAuthorization{
			UserID: u.ID, Client: registered, Scope: "write share append", FolderID: id,
			Resource: testMCPResource, RedirectURI: redirect, CodeChallenge: ch,
		}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		_, tokens := tokenCall(app, url.Values{"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code}, "redirect_uri": {redirect}, "code_verifier": {verifier}, "resource": {testMCPResource}})
		if tokens["access_token"] == nil {
			t.Fatal("exchange failed")
		}
		return tokens["access_token"].(string)
	}
	a, b := grant(folder.ID), grant(other.ID)
	devices := c.do("GET", accountDevicesPath, nil).Body.String()
	if !strings.Contains(devices, "/Project A") || !strings.Contains(devices, "/Project B") {
		t.Fatal("missing grant paths")
	}
	invoke := func(token, name string, args map[string]any, wantError bool) map[string]any {
		t.Helper()
		got := toolCall(t, app, token, name, args)
		if got.isError != wantError {
			t.Fatalf("%s expected error %v, got %v", name, wantError, got.texts)
		}
		return got.structured
	}
	ok := func(name string, args map[string]any) map[string]any { t.Helper(); return invoke(a, name, args, false) }
	if ok("agent_identity", map[string]any{})["folder_id"] != folder.ID {
		t.Fatal("identity")
	}
	if ok("list_resources", map[string]any{})["total"] != float64(1) || ok("list_resources", map[string]any{"tag": "secret"})["total"] != float64(0) {
		t.Fatal("count leak")
	}
	if tags := ok("list_tags", map[string]any{})["tags"].([]any); len(tags) != 0 {
		t.Fatal("tag leak")
	}
	if ok("read_resource", map[string]any{"resource": out.Filename})["text"] != "inside" {
		t.Fatal("collision")
	}
	if invoke(b, "read_resource", map[string]any{"resource": out.ID}, false)["text"] != "answer=42\n" {
		t.Fatal("second project")
	}
	for _, ref := range []string{out.ID, out.ID[:9], "https://cfg.test/resources/" + out.ID, "https://cfg.test" + shareAddress(link.Token, out.Filename)} {
		invoke(a, "list_resources", map[string]any{"shares_for": ref}, true)
		invoke(a, "read_resource", map[string]any{"resource": ref}, true)
		invoke(a, "read_increments", map[string]any{"resource": ref}, true)
		invoke(a, "append_resource", map[string]any{"resource": ref, "text": "oops", "request_id": uuid.NewString()}, true)
	}
	for name, args := range map[string]map[string]any{
		"list_versions": {}, "diff_versions": {"from": 1, "to": 2},
		"restore_version": {"base_version": 2, "version": 1},
		"edit_resource":   {"base_version": 1, "edits": []any{map[string]any{"old_text": "42", "new_text": "1"}}},
		"update_resource": {"base_version": 1, "content": "oops"}, "tag_resource": {"add": []string{"x"}},
		"append_resource": {"text": "x", "request_id": uuid.NewString()}, "read_increments": {},
		"share_resource": {}, "unshare_resource": {}, "delete_resource": {},
	} {
		args["resource"] = out.ID
		invoke(a, name, args, true)
	}
	if shares, err := d.ListShares(ctx, u.ID, out.ID, time.Now()); err != nil || len(shares) != 1 || shares[0].ID != link.ID {
		t.Fatal("outside shares changed", err)
	}
	if h, err := d.ResourceForOwner(ctx, u.ID, out.ID); err != nil || h.Version != 1 || len(h.Tags) != 1 {
		t.Fatal("outside mutation", err)
	}
	invoke(a, "create_resource", map[string]any{"filename": "bad.txt", "content": "hello", "folder_id": other.ID}, true)
	created := ok("create_resource", map[string]any{"filename": "new.txt", "content": "hello"})
	if h, err := d.ResourceForOwner(ctx, u.ID, created["id"].(string)); err != nil || h.FolderID != folder.ID {
		t.Fatal("escaped create", err)
	}
	invoke(a, "create_resource", map[string]any{"filename": "escape.txt", "content": "nope", "folder": other.ID}, true)
	inSub := ok("create_resource", map[string]any{"filename": "sub.txt", "content": "sub", "folder": "/src"})
	if inSub["folder_id"] != sub.ID || inSub["folder_path"] != "/Project A/src" {
		t.Fatalf("create in sub: %v", inSub)
	}
	if listed := ok("list_folders", map[string]any{})["folders"].([]any); len(listed) != 1 || listed[0].(map[string]any)["id"] != sub.ID {
		t.Fatalf("folder leak: %v", listed)
	}
	nested := ok("create_folder", map[string]any{"path": "/Project A/docs"})
	if nested["parent_id"] != folder.ID || nested["path"] != "/Project A/docs" {
		t.Fatalf("nested folder in project: %v", nested)
	}
	invoke(a, "create_folder", map[string]any{"path": "bad", "parent": other.ID}, true)
	invoke(a, "update_folder", map[string]any{"folder": folder.ID, "name": "Renamed Root"}, true)
	invoke(a, "update_folder", map[string]any{"folder": other.ID, "name": "Touched Other"}, true)
	invoke(a, "update_folder", map[string]any{"folder": sub.ID, "parent": other.ID}, true)
	invoke(a, "delete_folder", map[string]any{"folder": folder.ID}, true)
	invoke(a, "delete_folder", map[string]any{"folder": other.ID}, true)
	invoke(a, "move_resource", map[string]any{"resource": in.ID, "folder": other.ID}, true)
	invoke(a, "move_resource", map[string]any{"resource": out.ID, "folder": sub.ID}, true)
	ok("move_resource", map[string]any{"resource": inSub["id"].(string), "folder": "/"})
	ok("delete_folder", map[string]any{"folder": nested["id"].(string)})
	ok("tag_resource", map[string]any{"resource": in.ID, "add": []string{"local"}})
	ok("update_resource", map[string]any{"resource": in.ID, "content": "v2", "base_version": 1})
	ok("read_resource", map[string]any{"resource": in.ID, "version": 1})
	ok("diff_versions", map[string]any{"resource": in.ID, "from": 1, "to": 2})
	ok("append_resource", map[string]any{"resource": in.ID, "text": "!", "request_id": uuid.NewString()})
	p := ok("read_increments", map[string]any{"resource": in.ID})
	shared := ok("share_resource", map[string]any{"resource": in.ID})
	if got := ok("list_resources", map[string]any{"shares_for": in.ID})["shares"].([]any); len(got) != 1 || got[0].(map[string]any)["link_id"] != shared["link_id"] {
		t.Fatal("project shares")
	}
	// A failed cross-boundary move must not revoke a project link or rename the folder.
	if _, err := d.CreateFolder(ctx, u.ID, other.ID, "taken"); err != nil {
		t.Fatal(err)
	}
	taken := "taken"
	if err := d.MoveAndRenameFolder(ctx, u.ID, sub.ID, other.ID, &taken); !store.IsRefusal(err) {
		t.Fatal(err)
	}
	if got := ok("list_resources", map[string]any{"shares_for": in.ID})["shares"].([]any); len(got) != 1 || got[0].(map[string]any)["link_id"] != shared["link_id"] {
		t.Fatal("failed move changed project share")
	}
	if err := d.MoveFolder(ctx, u.ID, sub.ID, other.ID); err != nil {
		t.Fatal(err)
	}
	invoke(a, "list_resources", map[string]any{"shares_for": in.ID}, true)
	invoke(a, "ack_increments", map[string]any{"resource": in.ID, "ack": p["ack"]}, true)
	invoke(a, "read_resource", map[string]any{"resource": in.ID}, true)
	if invoke(b, "read_resource", map[string]any{"resource": in.ID}, false)["text"] != "v2!" {
		t.Fatal("project move")
	}
	app.cfg.MCPCollaboration = false
	invoke(a, "read_resource", map[string]any{"resource": in.ID}, true)
}
