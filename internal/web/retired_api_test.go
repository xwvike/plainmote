package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestRetiredPersonalEndpoints(t *testing.T) {
	db, owner, file := testDatabase(t)
	c := signedIn(t, db, owner)
	admin := newAdminClient(t, db)
	base := "/api/v1/resources/" + file.ID
	for _, path := range []string{
		"/api/v1", "/api/v1/", "/api/v1/me", "/api/v1/token", "/api/v1/keyring", "/api/v1/tags",
		"/api/v1/quick-shares", "/api/v1/resources", base, base + "/content", base + "/versions",
		base + "/links", base + "/links/" + file.ID, base + "/tags", base + "/appends",
		base + "/increments", "/account/tokens",
	} {
		for _, method := range []string{"GET", "HEAD", "POST", "PATCH", "PUT", "DELETE", "OPTIONS"} {
			r := httptest.NewRequest(method, "https://cfg.test"+path, strings.NewReader("action=create&csrf="+url.QueryEscape(c.csrf)))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Authorization", "Bearer pmt_"+strings.Repeat("a", 43))
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: c.session})
			r.AddCookie(&http.Cookie{Name: csrfCookie, Value: c.csrf})
			rec := admin.serve(r)
			if rec.Code != http.StatusNotFound || rec.Header().Get("Location") != "" || rec.Header().Get("WWW-Authenticate") != "" {
				t.Fatalf("%s %s reached a handler: %d", method, path, rec.Code)
			}
		}
	}
	if r := admin.serve(admin.signed("GET", "/_admin/v1/overview", nil, time.Now(), "")); r.Code != 200 {
		t.Fatalf("signed admin request failed: %d", r.Code)
	}
	if r := c.do("GET", "/resources/"+file.ID, nil); r.Code != 200 {
		t.Fatalf("web resource: %d", r.Code)
	}
}

func TestAuthorizedAppsOnlyRevokesMCP(t *testing.T) {
	db, owner, _ := testDatabase(t)
	c := signedIn(t, db, owner)
	tokens := mcpToken(t, db, owner, "read", testMCPResource)
	grants, err := db.ListOAuthGrants(t.Context(), owner.ID, time.Now())
	if err != nil || len(grants) != 1 {
		t.Fatalf("grant: %v", err)
	}
	id := grants[0].ID
	for _, target := range []string{accountDevicesPath + "?new_token=1", accountDevicesPath + "?revoke=" + id, accountDevicesPath + "?revoke_app=" + id} {
		r := c.do("GET", target, nil)
		page := r.Body.String()
		if r.Code != 200 || !strings.Contains(page, "revoke_app="+id) {
			t.Fatalf("missing MCP grant at %s", target)
		}
		for _, old := range []string{"/account/tokens", "new_token=", "API tokens", "/developers/api", "pmt_"} {
			if strings.Contains(page, old) {
				t.Errorf("obsolete control %q", old)
			}
		}
	}
	for _, action := range []string{"create", "revoke"} {
		if r := c.do("POST", accountRevokeAppPath, url.Values{"csrf": {c.csrf}, "action": {action}, "grant": {id}}); r.Code != 400 {
			t.Fatalf("unexpected action %s: %d", action, r.Code)
		}
	}
	if _, _, err := db.OAuthAccessUser(t.Context(), tokens.AccessToken, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if r := c.do("POST", accountRevokeAppPath, url.Values{"csrf": {c.csrf}, "action": {"revoke_app"}, "grant": {id}}); r.Code != http.StatusSeeOther || r.Header().Get("Location") != accountDevicesPath {
		t.Fatalf("revoke: %d", r.Code)
	}
	if _, _, err := db.OAuthAccessUser(t.Context(), tokens.AccessToken, "", time.Now()); err == nil {
		t.Fatal("revoked token still works")
	}
	if !strings.Contains(c.do("GET", accountDevicesPath, nil).Body.String(), translate("en", "devices_empty_title")) {
		t.Fatal("missing empty state")
	}
}
