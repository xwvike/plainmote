package web

import (
	"context"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

func TestPublicTextWrites(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	a := newTestApp(db)
	l, err := db.CreateShare(ctx, u.ID, r.ID, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	target := shareAddress(l.Token, "ignored.png")
	key := uuid.NewString()
	call := func(method, body, version, origin string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "text/plain;charset=UTF-8")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("X-PlainMote-Version", version)
		req.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		a.handler.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s got %d want %d %.200s", method, w.Code, want, w.Body.String())
		}
		return w
	}
	set := func(p string) {
		t.Helper()
		if err := db.UpdateSharePermission(ctx, u.ID, r.ID, l.ID, "", 0, 0, p); err != nil {
			t.Fatal(err)
		}
	}
	call("POST", "abc", "", "", 404)
	set("append")
	call("PUT", "abc", "1", "", 404)
	call("POST", "abc", "", "https://other.test", 403)
	call("POST", "abc", "", "https://cfg.test", 200)
	call("POST", "abc", "", "", 200)
	call("POST", "xyz", "", "", 409)
	w := call("GET", "", "", "", 200)
	if w.Body.String() != "answer=42\nabc" || w.Header().Get("X-PlainMote-Version") != "2" {
		t.Fatal(w.Body.String(), w.Header())
	}
	set("edit")
	call("PUT", "new", "", "", 428)
	call("PUT", "new", "1", "", 409)
	call("PUT", "\x00\xff", "2", "", 400)
	call("PUT", "new", "2", "", 200)
	if w := call("GET", "", "", "", 200); w.Body.String() != "new" || w.Header().Get("X-PlainMote-Version") != "3" {
		t.Fatal(w.Body.String(), w.Header())
	}
	set("read")
	call("PUT", "oops", "3", "", 404)
	call("POST", "abc", "", "", 404)
}

func TestSharedTextPage(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	c := signedIn(t, db, u)
	source := "\n</textarea><script>alert(1)</script>"
	if err := db.UpdateResource(ctx, u.ID, r.ID, "private name", "doc.md", []byte(source), "utf-8"); err != nil {
		t.Fatal(err)
	}
	path := "/resources/" + r.ID
	if w := c.do("GET", path+"?modal=share", nil); !strings.Contains(w.Body.String(), `name="permission"`) {
		t.Fatal("missing permission selector")
	}
	if w := c.do("POST", path+"/share", url.Values{"action": {"create"}, "permission": {"append"}, "csrf": {c.csrf}}); w.Code != 303 {
		t.Fatal(w.Code)
	}
	links, err := db.ListShares(ctx, u.ID, r.ID, time.Now())
	if err != nil || len(links) != 1 || links[0].Permission != "append" {
		t.Fatal(err)
	}
	l := links[0]
	settings := c.do("GET", path+"?modal=share&share="+l.ID, nil).Body.String()
	if strings.Count(settings, `value="append" selected`) != 1 {
		t.Fatal("only the edited link should preselect append")
	}
	token := issueToken(t, db, u, store.TokenScopeRead)
	list := callAPI(t, c.app, apiCall{method: "GET", path: apiPrefix + "resources/" + r.ID + "/links", token: token})
	if list.Code != 200 || strings.Contains(list.Body.String(), l.Token) || !strings.Contains(list.Body.String(), `"permission":"append"`) {
		t.Fatal("read token must not obtain a writable address")
	}
	get := func(query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", shareAddress(l.Token, "doc.md")+query, nil)
		req.Header.Set("Accept", "text/html")
		w := httptest.NewRecorder()
		c.app.handler.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		return w
	}
	w := get("")
	body := w.Body.String()
	if !strings.Contains(body, `id="draft"`) || !strings.Contains(body, " readonly") || strings.Contains(body, "private name") || strings.Contains(body, "<script>alert") || !strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatal(body)
	}
	for _, query := range []string{"?download=1", "?raw=1"} {
		if got := get(query).Body.String(); got != source {
			t.Fatal(got)
		}
	}
	if w := c.do("POST", path+"/share", url.Values{"action": {"update"}, "share_id": {l.ID}, "ttl": {"1h"}, "uses": {"2"}, "permission": {"edit"}, "csrf": {c.csrf}}); w.Code != 303 {
		t.Fatal(w.Code)
	}
	if body := get("").Body.String(); strings.Contains(body, `id="draft"`) || !strings.Contains(body, `id="document"`) {
		t.Fatal(body)
	}
	if got := get("").Body.String(); got != source {
		t.Fatal("final use should only read")
	}
}
