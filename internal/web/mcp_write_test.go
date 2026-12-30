package web

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

// A token authorized without specifying separate scopes can call every
// enabled MCP tool without hitting insufficient_scope challenges.
func TestMCPDefaultAuthorizationAllowsAllTools(t *testing.T) {
	db, alice, example := testDatabase(t)
	app := newTestApp(db)
	token := mcpToken(t, db, alice, "", testMCPResource).AccessToken

	created := toolCall(t, app, token, "create_resource", map[string]any{"content": "hello", "filename": "note.txt"})
	if created.isError {
		t.Fatalf("create failed with default token: %v", created.texts)
	}
	id, _ := created.structured["id"].(string)
	if saved := toolCall(t, app, token, "update_resource", map[string]any{"resource": id, "base_version": 1, "content": "updated"}); saved.isError {
		t.Fatalf("update failed with default token: %v", saved.texts)
	}
	if shared := toolCall(t, app, token, "share_resource", map[string]any{"resource": id}); shared.isError {
		t.Fatalf("share failed with default token: %v", shared.texts)
	}
	if unshared := toolCall(t, app, token, "unshare_resource", map[string]any{"resource": id}); unshared.isError {
		t.Fatalf("unshare failed with default token: %v", unshared.texts)
	}
	if deleted := toolCall(t, app, token, "delete_resource", map[string]any{"resource": example.ID}); deleted.isError {
		t.Fatalf("delete failed with default token: %v", deleted.texts)
	}
}

func TestMCPWriteTools(t *testing.T) {
	db, alice, example := testDatabase(t)
	app := newTestApp(db)
	ctx := context.Background()
	token := mcpToken(t, db, alice, "read write", testMCPResource).AccessToken

	created := toolCall(t, app, token, "create_resource", map[string]any{"content": "a: 1\n", "filename": "app.yaml"})
	id, _ := created.structured["id"].(string)
	if created.isError || id == "" || created.structured["name"] != "app.yaml" || created.structured["version"].(float64) != 1 {
		t.Fatalf("create: %v %v", created.texts, created.structured)
	}
	if read := toolCall(t, app, token, "read_resource", map[string]any{"resource": id}); read.structured["text"] != "a: 1\n" {
		t.Fatalf("read back: %v", read.structured)
	}
	for name, args := range map[string]map[string]any{
		"no content":    {"filename": "x.txt"},
		"empty content": {"content": ""},
		"too large":     {"content": strings.Repeat("x", int(app.cfg.MaxContent)+1)},
		"long name":     {"content": "x", "name": strings.Repeat("n", 201)},
		"bad filename":  {"content": "x", "filename": "../etc/passwd"},
	} {
		if refused := toolCall(t, app, token, "create_resource", args); !refused.isError {
			t.Errorf("%s: created", name)
		}
	}

	if missing := toolCall(t, app, token, "update_resource", map[string]any{"resource": id, "content": "a: 2\n"}); !missing.isError {
		t.Fatal("a save without base_version was taken")
	}
	saved := toolCall(t, app, token, "update_resource", map[string]any{"resource": id, "base_version": 1, "content": "a: 2\n"})
	if saved.isError || saved.structured["version"].(float64) != 2 || saved.structured["new_version"] != true {
		t.Fatalf("save: %v %v", saved.texts, saved.structured)
	}
	// Saved from version 1 again: someone else's version 2 is in the way.
	stale := toolCall(t, app, token, "update_resource", map[string]any{"resource": id, "base_version": 1, "content": "a: 3\n"})
	if !stale.isError || !strings.Contains(stale.texts[0], "version 2") {
		t.Fatalf("a stale save: %v", stale.texts)
	}
	if read := toolCall(t, app, token, "read_resource", map[string]any{"resource": id}); read.structured["text"] != "a: 2\n" {
		t.Fatalf("a refused save changed the text: %v", read.structured["text"])
	}
	if same := toolCall(t, app, token, "update_resource", map[string]any{"resource": id, "base_version": 2, "content": "a: 2\n"}); same.isError || same.structured["new_version"] != false {
		t.Fatalf("the same text again: %v", same.structured)
	}

	// A file with Windows line endings keeps them.
	crlf, err := db.CreateResource(ctx, alice.ID, "", "win.ini", []byte("[a]\r\nb=1\r\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	toolCall(t, app, token, "update_resource", map[string]any{"resource": crlf.ID, "base_version": 1, "content": "[a]\nb=2\n"})
	if after, err := db.ResourceForOwner(ctx, alice.ID, crlf.ID); err != nil {
		t.Fatal(err)
	} else if stored, _ := db.ReadContent(ctx, after); string(stored) != "[a]\r\nb=2\r\n" {
		t.Fatalf("line endings: %q", stored)
	}

	// What cannot take text from here is refused and left as it was.
	sealedID := uuid.NewString()
	if _, err := db.CreateSealedResource(ctx, alice.ID, sealedID, store.SealedPart{
		Content: append([]byte("PMr1"), bytes.Repeat([]byte("S"), 48)...), Meta: append([]byte("PMm1"), bytes.Repeat([]byte("M"), 40)...),
	}, bytes.Repeat([]byte{9}, 60)); err != nil {
		t.Fatal(err)
	}
	quick, _, err := db.CreateQuickShare(ctx, alice.ID, "q.txt", []byte("quick\n"), time.Hour, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	logo, err := db.CreateResource(ctx, alice.ID, "Logo", "logo.png", append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...), "")
	if err != nil {
		t.Fatal(err)
	}
	for name, ref := range map[string]string{"encrypted": sealedID, "quick share": quick.ID, "binary": logo.ID} {
		refused := toolCall(t, app, token, "update_resource", map[string]any{"resource": ref, "base_version": 1, "content": "plain\n"})
		after, err := db.ResourceForOwner(ctx, alice.ID, ref)
		if !refused.isError || err != nil || after.Version != 1 {
			t.Errorf("%s: %v version %d", name, refused.texts, after.Version)
		}
	}
	if after, _ := db.ResourceForOwner(ctx, alice.ID, example.ID); after.Version != 1 {
		t.Fatal("an untouched resource changed")
	}
}

func TestMCPShareTools(t *testing.T) {
	db, alice, example := testDatabase(t)
	client := signedIn(t, db, alice)
	app := client.app
	ctx := context.Background()
	token := mcpToken(t, db, alice, "read share", testMCPResource).AccessToken

	shared := toolCall(t, app, token, "share_resource", map[string]any{"resource": example.ID, "name": "for bob"})
	address, _ := shared.structured["url"].(string)
	if shared.isError || !strings.HasPrefix(address, "https://cfg.test/d/") || !strings.Contains(shared.texts[0], "Anyone with this address") {
		t.Fatalf("share: %v %v", shared.texts, shared.structured)
	}
	links, err := db.ListShares(ctx, alice.ID, example.ID, time.Now().UTC())
	if err != nil || len(links) != 1 || links[0].CreatedByApp != "Test App" || links[0].Name != "for bob" ||
		links[0].ExpiresAt == nil || links[0].ExpiresAt.Sub(time.Now()) < 6*24*time.Hour || links[0].ExpiresAt.Sub(time.Now()) > 7*24*time.Hour {
		t.Fatalf("the link: %+v %v", links, err)
	}
	// The address works for anyone, and the owner's page says who made it.
	if opened := call(app, http.MethodGet, strings.TrimPrefix(address, "https://cfg.test"), "", ""); opened.Code != http.StatusOK || opened.Body.String() != "answer=42\n" {
		t.Fatalf("open the link: %d", opened.Code)
	}
	page := client.do(http.MethodGet, "/resources/"+example.ID, nil).Body.String()
	if !strings.Contains(page, `class="via"`) || !strings.Contains(page, "Test App") {
		t.Fatal("the resource page does not say an app made the link")
	}
	settings := client.do(http.MethodGet, "/resources/"+example.ID+"?share="+links[0].ID, nil).Body.String()
	if !strings.Contains(settings, "Test App · ") {
		t.Fatal("the link's settings do not name the app")
	}

	month := toolCall(t, app, token, "share_resource", map[string]any{"resource": example.ID, "expires_in": "30d", "max_uses": 2})
	if month.isError || month.structured["expires_at"] == nil || month.structured["max_uses"].(float64) != 2 {
		t.Fatalf("a month's link: %v", month.structured)
	}
	// An app's link always ends: one without an end is the owner's to make.
	for name, args := range map[string]map[string]any{
		"never":        {"resource": example.ID, "expires_in": "never"},
		"past a month": {"resource": example.ID, "expires_in": "30d1h"},
		"too long":     {"resource": example.ID, "expires_in": "400d"},
		"not duration": {"resource": example.ID, "expires_in": "soon"},
		"negative use": {"resource": example.ID, "max_uses": -1},
	} {
		if refused := toolCall(t, app, token, "share_resource", args); !refused.isError {
			t.Errorf("%s: shared", name)
		}
	}

	for _, args := range []map[string]any{
		{"resource": example.ID, "link": ""}, {"resource": example.ID, "link": "  "}, {"resource": example.ID, "link": nil}, {"resource": example.ID, "link_id": links[0].ID}, {"resource": example.ID, "link": false},
	} {
		if bad := toolCall(t, app, token, "unshare_resource", args); !bad.isError || !strings.Contains(strings.Join(bad.texts, ""), "invalid_arguments:") {
			t.Fatalf("unsafe revoke: %v", bad)
		}
	}
	for _, badRef := range []string{"00000000-0000-4000-8000-000000000001", strings.Replace(address, "cfg.test", "foreign.test", 1)} {
		if bad := toolCall(t, app, token, "unshare_resource", map[string]any{"resource": example.ID, "link": badRef}); !bad.isError || !strings.Contains(strings.Join(bad.texts, ""), "not_found:") {
			t.Fatalf("unexpected revoke: %v", bad)
		}
	}
	other := toolCall(t, app, token, "create_resource", map[string]any{"filename": "other.txt", "content": "other"})
	if other.isError {
		t.Fatal(other)
	}
	for _, ref := range []string{address, links[0].ID} {
		if bad := toolCall(t, app, token, "unshare_resource", map[string]any{"resource": other.structured["id"], "link": ref}); !bad.isError || !strings.Contains(strings.Join(bad.texts, ""), "not_found:") {
			t.Fatalf("cross-resource revoke: %v", bad)
		}
	}
	// By address, then by id; then everything left at once.
	if gone := toolCall(t, app, token, "unshare_resource", map[string]any{"resource": example.ID, "link": address}); gone.isError || gone.structured["revoked"].(float64) != 1 {
		t.Fatalf("unshare by address: %v", gone.texts)
	}
	if opened := call(app, http.MethodGet, strings.TrimPrefix(address, "https://cfg.test"), "", ""); opened.Code == http.StatusOK {
		t.Fatal("a revoked link still opens")
	}
	for _, ref := range []string{address, links[0].ID} {
		if again := toolCall(t, app, token, "unshare_resource", map[string]any{"resource": example.ID, "link": ref}); again.isError || again.structured["revoked"] != float64(0) || again.structured["link_id"] != links[0].ID {
			t.Fatalf("retry: %v", again)
		}
	}
	if gone := toolCall(t, app, token, "unshare_resource", map[string]any{"resource": example.ID, "link": month.structured["link_id"]}); gone.isError {
		t.Fatalf("unshare by id: %v", gone.texts)
	}
	toolCall(t, app, token, "share_resource", map[string]any{"resource": example.ID})
	toolCall(t, app, token, "share_resource", map[string]any{"resource": example.ID})
	if all := toolCall(t, app, token, "unshare_resource", map[string]any{"resource": example.ID}); all.isError || all.structured["revoked"].(float64) != 2 {
		t.Fatalf("unshare all: %v", all.texts)
	}
	if again := toolCall(t, app, token, "unshare_resource", map[string]any{"resource": example.ID}); again.isError || again.structured["revoked"] != float64(0) {
		t.Fatalf("retry all: %v", again)
	}
	if links, _ := db.ListShares(ctx, alice.ID, example.ID, time.Now().UTC()); len(links) != 0 {
		t.Fatalf("links left: %d", len(links))
	}

	sealedID := uuid.NewString()
	if _, err := db.CreateSealedResource(ctx, alice.ID, sealedID, store.SealedPart{
		Content: append([]byte("PMr1"), bytes.Repeat([]byte("S"), 48)...), Meta: append([]byte("PMm1"), bytes.Repeat([]byte("M"), 40)...),
	}, bytes.Repeat([]byte{9}, 60)); err != nil {
		t.Fatal(err)
	}
	if refused := toolCall(t, app, token, "share_resource", map[string]any{"resource": sealedID}); !refused.isError || refused.structured != nil {
		t.Fatalf("an encrypted resource was shared: %v", refused)
	}
	if links, _ := db.ListShares(ctx, alice.ID, sealedID, time.Now().UTC()); len(links) != 0 {
		t.Fatal("an encrypted resource has a link")
	}
	// Owner-created links on a sealed resource cannot be revoked or probed via MCP.
	sealedLinkID := uuid.NewString()
	sealedLink, err := db.CreateSealedShare(ctx, alice.ID, sealedID, sealedLinkID, "browser-link", time.Hour, 0, bytes.Repeat([]byte{3}, 60), bytes.Repeat([]byte{4}, 60))
	if err != nil {
		t.Fatal(err)
	}
	sealedAddr := "https://cfg.test" + shareAddress(sealedLink.Token, "sealed.bin")
	for _, args := range []map[string]any{
		{"resource": sealedID},
		{"resource": sealedID, "link": sealedLink.ID},
		{"resource": sealedID, "link": sealedAddr},
	} {
		if refused := toolCall(t, app, token, "unshare_resource", args); !refused.isError || refused.structured != nil || !strings.HasPrefix(refused.texts[0], "encrypted_resource:") {
			t.Fatalf("unshare_resource on sealed resource (%v): %+v", args, refused)
		}
	}
	if links, err := db.ListShares(ctx, alice.ID, sealedID, time.Now().UTC()); err != nil || len(links) != 1 || links[0].ID != sealedLink.ID {
		t.Fatalf("sealed resource link was altered by MCP: %+v err=%v", links, err)
	}
	// Store-layer defense: even if the resource is sealed between mcpResolve
	// and RevokeMCPLinks (TOCTOU), the store transaction rejects MCP revocation
	// while preserving web owner revocation.
	_, access, err := db.OAuthAccessUser(ctx, token, "", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	mcpCtx := access.ProjectContext(ctx)
	if id, count, err := db.RevokeMCPLinks(mcpCtx, alice.ID, sealedID, nil); !errors.Is(err, store.ErrEncryptedResource) || id != "" || count != 0 {
		t.Fatalf("RevokeMCPLinks on sealed resource: id=%q count=%d err=%v", id, count, err)
	}
	if id, count, err := db.RevokeMCPLinks(mcpCtx, alice.ID, sealedID, &sealedLink.ID); !errors.Is(err, store.ErrEncryptedResource) || id != "" || count != 0 {
		t.Fatalf("RevokeMCPLinks single link on sealed resource: id=%q count=%d err=%v", id, count, err)
	}
	if err := db.RevokeLink(ctx, alice.ID, sealedID, sealedLink.ID); err != nil {
		t.Fatalf("web owner revoke on sealed resource failed: %v", err)
	}
	if links, err := db.ListShares(ctx, alice.ID, sealedID, time.Now().UTC()); err != nil || len(links) != 0 {
		t.Fatalf("web owner revoke did not remove link: %+v err=%v", links, err)
	}

	// One authorization makes a limited number of links an hour.
	busy := mcpToken(t, db, alice, "read share", testMCPResource).AccessToken
	for i := 0; i < 30; i++ {
		if made := toolCall(t, app, busy, "share_resource", map[string]any{"resource": example.ID}); made.isError {
			t.Fatalf("link %d: %v", i, made.texts)
		}
	}
	if limited := toolCall(t, app, busy, "share_resource", map[string]any{"resource": example.ID}); !limited.isError {
		t.Fatal("the 31st link in an hour was made")
	}
}

// One account's write and share tokens, pointed at another account's
// resource, change nothing and learn nothing.
func TestMCPWritesStayWithinTheAccount(t *testing.T) {
	db, alice, example := testDatabase(t)
	app := newTestApp(db)
	ctx := context.Background()
	bob, err := db.UpsertUser(ctx, "200", "bob", "Bob", "")
	if err != nil {
		t.Fatal(err)
	}
	alicesLink, err := db.CreateShare(ctx, alice.ID, example.ID, "", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	token := mcpToken(t, db, bob, "read write share", testMCPResource).AccessToken
	ghost := uuid.NewString()
	for _, c := range []struct {
		tool string
		args func(ref string) map[string]any
	}{
		{"update_resource", func(ref string) map[string]any {
			return map[string]any{"resource": ref, "base_version": 1, "content": "taken\n"}
		}},
		{"restore_version", func(ref string) map[string]any {
			return map[string]any{"resource": ref, "base_version": 2, "version": 1}
		}},
		{"delete_resource", func(ref string) map[string]any { return map[string]any{"resource": ref} }},
		{"share_resource", func(ref string) map[string]any { return map[string]any{"resource": ref} }},
		{"unshare_resource", func(ref string) map[string]any { return map[string]any{"resource": ref} }},
	} {
		for _, pair := range [][2]string{
			{example.ID, ghost},
			{"https://cfg.test/resources/" + example.ID, "https://cfg.test/resources/" + ghost},
			{"https://cfg.test" + shareAddress(alicesLink.Token, "x"), "https://cfg.test" + shareAddress(strings.Repeat("A", len(alicesLink.Token)), "x")},
		} {
			alices := toolCall(t, app, token, c.tool, c.args(pair[0]))
			nobodys := toolCall(t, app, token, c.tool, c.args(pair[1]))
			if !alices.isError || strings.ReplaceAll(alices.texts[0], pair[0], "REF") != strings.ReplaceAll(nobodys.texts[0], pair[1], "REF") {
				t.Fatalf("%s %s: %q vs %q", c.tool, pair[0], alices.texts, nobodys.texts)
			}
		}
	}
	after, err := db.ResourceForOwner(ctx, alice.ID, example.ID)
	if err != nil || after.Version != 1 {
		t.Fatalf("alice's resource changed: %v", err)
	}
	links, err := db.ListShares(ctx, alice.ID, example.ID, time.Now().UTC())
	if err != nil || len(links) != 1 || links[0].ID != alicesLink.ID || links[0].UsedCount != 0 {
		t.Fatalf("alice's links changed: %+v %v", links, err)
	}
}

func TestMCPDeleteTool(t *testing.T) {
	db, alice, example := testDatabase(t)
	app := newTestApp(db)
	ctx := context.Background()
	token := mcpToken(t, db, alice, "read write share", testMCPResource).AccessToken

	share, err := db.CreateShare(ctx, alice.ID, example.ID, "live", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	address := shareAddress(share.Token, example.Filename)

	// Deleting a regular resource moves it to the trash and revokes its share links.
	deleted := toolCall(t, app, token, "delete_resource", map[string]any{"resource": example.ID})
	if deleted.isError || deleted.structured["trashed"] != true || deleted.structured["revoked_links"].(float64) != 1 || deleted.structured["purge_after"] == nil {
		t.Fatalf("delete_resource: %v %v", deleted.texts, deleted.structured)
	}
	if opened := call(app, http.MethodGet, address, "", ""); opened.Code == http.StatusOK {
		t.Fatal("share link still works after MCP delete_resource")
	}
	// MCP cannot see, read or delete a trashed resource again.
	if listed := toolCall(t, app, token, "list_resources", nil); listed.isError || listed.structured["total"].(float64) != 0 {
		t.Fatalf("trashed resource listed in MCP: %v", listed.structured)
	}
	if read := toolCall(t, app, token, "read_resource", map[string]any{"resource": example.ID}); !read.isError {
		t.Fatal("MCP read a trashed resource")
	}
	if again := toolCall(t, app, token, "delete_resource", map[string]any{"resource": example.ID}); !again.isError {
		t.Fatal("MCP deleted a trashed resource again")
	}

	// Owner can restore it from the trash, while its previously revoked link stays revoked.
	if _, err := db.RestoreResource(ctx, alice.ID, example.ID, time.Now().UTC()); err != nil {
		t.Fatalf("owner restore: %v", err)
	}
	if read := toolCall(t, app, token, "read_resource", map[string]any{"resource": example.ID}); read.isError || read.structured["text"] != "answer=42\n" {
		t.Fatalf("restored resource unreadable via MCP: %v", read.structured)
	}
	if opened := call(app, http.MethodGet, address, "", ""); opened.Code == http.StatusOK {
		t.Fatal("revoked link revived after restore")
	}

	// Quick shares can be moved to the trash via MCP.
	quick, _, err := db.CreateQuickShare(ctx, alice.ID, "q.txt", []byte("quick\n"), time.Hour, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if qDel := toolCall(t, app, token, "delete_resource", map[string]any{"resource": quick.ID}); qDel.isError || qDel.structured["trashed"] != true {
		t.Fatalf("delete quick share: %v %v", qDel.texts, qDel.structured)
	}

	// End-to-end encrypted resources are refused by MCP delete_resource.
	sealedID := uuid.NewString()
	if _, err := db.CreateSealedResource(ctx, alice.ID, sealedID, store.SealedPart{
		Content: append([]byte("PMr1"), bytes.Repeat([]byte("S"), 48)...), Meta: append([]byte("PMm1"), bytes.Repeat([]byte("M"), 40)...),
	}, bytes.Repeat([]byte{9}, 60)); err != nil {
		t.Fatal(err)
	}
	if refused := toolCall(t, app, token, "delete_resource", map[string]any{"resource": sealedID}); !refused.isError {
		t.Fatalf("encrypted resource was deleted via MCP: %v", refused)
	}
	if _, err := db.ResourceForOwner(ctx, alice.ID, sealedID); err != nil {
		t.Fatalf("encrypted resource must stay active: %v", err)
	}

	// Per-authorization rate limit (30/hour).
	busy := mcpToken(t, db, alice, "read write", testMCPResource).AccessToken
	for i := 0; i < 30; i++ {
		res, err := db.CreateResource(ctx, alice.ID, "", "item.txt", []byte("x\n"), "")
		if err != nil {
			t.Fatal(err)
		}
		if out := toolCall(t, app, busy, "delete_resource", map[string]any{"resource": res.ID}); out.isError {
			t.Fatalf("delete %d: %v", i, out.texts)
		}
	}
	extra, err := db.CreateResource(ctx, alice.ID, "", "extra.txt", []byte("x\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	if limited := toolCall(t, app, busy, "delete_resource", map[string]any{"resource": extra.ID}); !limited.isError {
		t.Fatal("the 31st delete in an hour was allowed")
	}
}

func TestMCPEditResourceSizeGuards(t *testing.T) {
	db, alice, _ := testDatabase(t)
	app := newTestApp(db)
	app.cfg.MaxContent = 512
	ctx := context.Background()
	token := mcpToken(t, db, alice, "read write", testMCPResource).AccessToken

	// 1. ReplaceAll expansion exceeding MaxContent is rejected before allocating.
	res, err := db.CreateResource(ctx, alice.ID, "bomb", "bomb.txt", bytes.Repeat([]byte("a"), 200), "")
	if err != nil {
		t.Fatal(err)
	}
	boom := toolCall(t, app, token, "edit_resource", map[string]any{
		"resource":     res.ID,
		"base_version": 1,
		"edits": []map[string]any{
			{"old_text": "a", "new_text": strings.Repeat("b", 10), "replace_all": true},
		},
	})
	if !boom.isError || !strings.Contains(strings.Join(boom.texts, " "), "512-byte limit") {
		t.Fatalf("expected expansion refusal, got isError=%v texts=%v", boom.isError, boom.texts)
	}

	// 2. UTF-16 resource whose UTF-8 text fits under MaxContent (300 B <= 512 B)
	//    but whose UTF-16 encoded bytes exceed MaxContent (600+ B > 512 B) is refused.
	encoded, encName, err := store.EncodeText("hello\n", "utf-16le-bom")
	if err != nil {
		t.Fatal(err)
	}
	u16, err := db.CreateResource(ctx, alice.ID, "u16", "u16.txt", encoded, encName)
	if err != nil {
		t.Fatal(err)
	}
	tooBigEncoded := toolCall(t, app, token, "update_resource", map[string]any{
		"resource":     u16.ID,
		"base_version": 1,
		"content":      strings.Repeat("x", 300),
	})
	if !tooBigEncoded.isError || !strings.Contains(strings.Join(tooBigEncoded.texts, " "), "encoded content") {
		t.Fatalf("expected encoded-size refusal, got isError=%v texts=%v", tooBigEncoded.isError, tooBigEncoded.texts)
	}
}

func TestMCPVersionMessages(t *testing.T) {
	db, user, r := testDatabase(t)
	c := signedIn(t, db, user)
	token := mcpToken(t, db, user, "read write", testMCPResource).AccessToken
	update := func(message string) toolAnswer {
		return toolCall(t, c.app, token, "update_resource", map[string]any{"resource": r.ID, "base_version": 1, "content": "a=42", "message": message})
	}
	for _, bad := range []string{strings.Repeat("长", 201), "a\nb", "a\x00b"} {
		if got := update(bad); !got.isError {
			t.Fatal(got)
		}
	}
	if got := update("修改 <port>"); got.isError {
		t.Fatal(got)
	}
	if got := update("don't overwrite"); got.isError || got.structured["new_version"] != false {
		t.Fatal(got)
	}
	if got := toolCall(t, c.app, token, "edit_resource", map[string]any{"resource": r.ID, "base_version": 2, "edits": []map[string]string{{"old_text": "42", "new_text": "43"}}, "message": "bump port"}); got.isError {
		t.Fatal(got)
	}
	got := toolCall(t, c.app, token, "list_versions", map[string]any{"resource": r.ID})
	if got.isError {
		t.Fatal(got)
	}
	versions := got.structured["versions"].([]any)
	if len(versions) != 3 || versions[0].(map[string]any)["message"] != "bump port" || versions[1].(map[string]any)["message"] != "修改 <port>" || versions[2].(map[string]any)["message"] != nil {
		t.Fatal(versions)
	}
	for version, note := range map[int]string{2: "修改 <port>", 3: "bump port"} {
		read := toolCall(t, c.app, token, "read_resource", map[string]any{"resource": r.ID, "version": version})
		if read.isError || read.structured["message"] != note || read.structured["sha256"] != versions[3-version].(map[string]any)["sha256"] {
			t.Fatal(read)
		}
	}
	page := c.do(http.MethodGet, versionsPath(r.ID), nil).Body.String()
	if !strings.Contains(page, "修改 &lt;port&gt;") || !strings.Contains(page, "bump port") {
		t.Fatal("missing escaped notes in history")
	}
}

func TestD2MCPPagination(t *testing.T) {
	db, user, r := testDatabaseWithOptions(t, store.Options{D2: true})
	client := newVersionClient(t, db, user)
	app := client.app
	app.cfg.MCPCollaboration = true
	token := mcpToken(t, db, user, "read write append", testMCPResource).AccessToken
	for range 52 {
		if _, err := db.AppendResource(t.Context(), user.ID, r.ID, uuid.NewString(), []byte("x"), 1024); err != nil {
			t.Fatal(err)
		}
	}
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		args["resource"] = r.ID
		got := toolCall(t, app, token, name, args)
		if got.isError {
			t.Fatal(got)
		}
		return got.structured
	}
	page := call("list_versions", map[string]any{"limit": 3})
	if page["next_before"] != float64(51) {
		t.Fatal(page)
	}
	call("append_resource", map[string]any{"request_id": uuid.NewString(), "text": "尾"})
	older := call("list_versions", map[string]any{"before": page["next_before"]})
	items := older["versions"].([]any)
	if len(items) != 50 || items[0].(map[string]any)["version"] != float64(50) || older["next_before"] != nil {
		t.Fatal(older)
	}
	if got := call("read_resource", map[string]any{"version": 2}); got["text"] != "answer=42\nx" {
		t.Fatal(got)
	}
	if diff := call("diff_versions", map[string]any{"to": 3}); diff["from"] != float64(2) {
		t.Fatal(diff)
	}
	url := versionsPath(r.ID)
	if html := client.page(url); !strings.Contains(html, "?before=4") || strings.Contains(html, url+"/1\"") {
		t.Fatal("unbounded page or missing cursor")
	}
	if html := client.page(url + "?before=4"); !strings.Contains(html, url+"/1\"") {
		t.Fatal("lost earliest version")
	}
}

func TestMCPRestoreVersion(t *testing.T) {
	db, user, r := testDatabaseWithOptions(t, store.Options{D2: true})
	app := newTestApp(db)
	app.cfg.MCPCollaboration = true
	token := mcpToken(t, db, user, "", testMCPResource).AccessToken
	invoke := func(name string, args map[string]any) map[string]any {
		t.Helper()
		args["resource"] = r.ID
		got := toolCall(t, app, token, name, args)
		if got.isError {
			t.Fatal(name, got.texts)
		}
		return got.structured
	}
	appendLine := func(text string) {
		t.Helper()
		invoke("append_resource", map[string]any{"text": text, "request_id": uuid.NewString()})
	}
	appendLine("初稿\n")
	appendLine("review\n")
	invoke("update_resource", map[string]any{"base_version": 3, "content": "new\n"})
	args := map[string]any{"resource": r.ID, "base_version": 4, "version": 2}
	refuse := func(prefix string) {
		t.Helper()
		got := toolCall(t, app, token, "restore_version", args)
		if !got.isError || !strings.HasPrefix(got.texts[0], prefix) {
			t.Fatal(prefix, got)
		}
	}
	limit := app.cfg.MaxContent
	app.cfg.MaxContent = 4
	refuse("content_too_large:")
	app.cfg.MaxContent = limit
	for _, fresh := range []bool{true, false} {
		got := invoke("restore_version", args)
		if got["version"] != float64(5) || got["restored_from"] != float64(2) || got["new_version"] != fresh || got["id"] != r.ID {
			t.Fatal(got)
		}
	}
	appendLine("after\n")
	refuse("version_conflict:")
	versions := invoke("list_versions", map[string]any{})["versions"].([]any)
	if len(versions) != 6 || versions[1].(map[string]any)["restored_from"] != float64(2) || versions[0].(map[string]any)["restored_from"] != nil {
		t.Fatal(versions)
	}
	for i, want := range []string{"answer=42\n", "answer=42\n初稿\n", "answer=42\n初稿\nreview\n", "new\n", "answer=42\n初稿\n", "answer=42\n初稿\nafter\n"} {
		if got := invoke("read_resource", map[string]any{"version": i + 1}); got["text"] != want || (i+1 == 5 && got["restored_from"] != float64(2)) || (i+1 != 5 && got["restored_from"] != nil) {
			t.Fatal(i+1, got)
		}
	}
	if err := db.DeleteVersion(t.Context(), user.ID, r.ID, 2); err != nil {
		t.Fatal(err)
	}
	args["base_version"] = 6
	refuse("not_found:")
	if got := invoke("read_resource", map[string]any{}); got["text"] != "answer=42\n初稿\nafter\n" {
		t.Fatal(got)
	}
}
