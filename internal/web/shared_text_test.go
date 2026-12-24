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
		req.Header.Set("Accept", "text/html")
		if method == "POST" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("If-Match", version)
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
	call("POST", "abc", "", "https://cfg.test", 403)
	call("POST", "abc", "", "", 200)
	call("POST", "abc", "", "", 200)
	call("POST", "xyz", "", "", 409)
	w := call("GET", "", "", "", 200)
	if !strings.HasPrefix(w.Body.String(), "answer=42\n\n\n---\n") || !strings.HasSuffix(w.Body.String(), "\n\nabc") || strings.Count(w.Body.String(), " UTC · link #") != 1 || w.Header().Get("X-PlainMote-Revision") != "2" {
		t.Fatal(w.Body.String(), w.Header())
	}
	set("edit")
	tag := w.Header().Get("ETag")
	if tag == "" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatal(w.Header())
	}
	call("PUT", "new", "wrong", "", 412)
	call("PUT", "\x00\xff", tag, "", 400)
	call("PUT", "new", tag, "", 200)
	call("PUT", "stale", tag, "", 412)
	after := call("GET", "", "", "", 200)
	if after.Body.String() != "new" || after.Header().Get("X-PlainMote-Revision") != "3" {
		t.Fatal(after.Header())
	}
	call("PUT", "new", "", "", 200)
	if call("GET", "", "", "", 200).Header().Get("ETag") != after.Header().Get("ETag") {
		t.Fatal("retry changed ETag")
	}
	call("PUT", "updated", "", "", 200)
	key = ""
	call("POST", "&+%0A", "", "", 200)
	if got := call("GET", "", "", "", 200).Body.String(); !strings.HasPrefix(got, "updated\n\n---\n") || !strings.HasSuffix(got, "\n\n&+%0A") {
		t.Fatal(got)
	}
	set("read")
	call("PUT", "oops", "3", "", 404)
	call("POST", "abc", "", "", 404)
}

func TestSharePermissionScale(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	c := signedIn(t, db, u)
	l, err := db.CreateShare(ctx, u.ID, r.ID, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	path := "/resources/" + r.ID
	settings := path + "?modal=share&share=" + l.ID
	check := func(permission string) {
		t.Helper()
		page := c.do("GET", settings, nil).Body.String()
		if !strings.Contains(page, `aria-describedby="permission-help"`) || !strings.Contains(page, `id="permission-help"`) || !strings.Contains(page, `href="/developers/api#link-writes"`) {
			t.Fatal("missing guidance for writable links")
		}
		if strings.Count(page, `name="permission"`) != 3 || !strings.Contains(page, `name="permission" value="`+permission+`" checked`) {
			t.Fatal("unexpected permission scale", permission)
		}
	}
	check("read")
	if strings.Contains(c.do("GET", path+"?modal=share", nil).Body.String(), `name="permission"`) {
		t.Fatal("permission controls outside settings")
	}
	for _, p := range []string{"append", "edit", "read"} {
		res := c.do("POST", path+"/share", url.Values{"csrf": {c.csrf}, "action": {"update"}, "share_id": {l.ID}, "ttl": {"1h"}, "uses": {"0"}, "permission": {p}})
		if res.Code != 303 {
			t.Fatal(res.Code)
		}
		check(p)
		links, err := db.ListShares(ctx, u.ID, r.ID, time.Now())
		if err != nil || len(links) != 1 || links[0].Token != l.Token || links[0].Permission != p {
			t.Fatal("link or permission changed unexpectedly")
		}
		if p != "read" {
			token := issueToken(t, db, u, store.TokenScopeRead)
			list := callAPI(t, c.app, apiCall{method: "GET", path: apiPrefix + "resources/" + r.ID + "/links", token: token})
			if list.Code != 200 || strings.Contains(list.Body.String(), l.Token) {
				t.Fatal("read token must not obtain writable URL")
			}
		}
	}
}

func TestSharedAppendAuthor(t *testing.T) {
	db, u, r := testDatabase(t)
	a := newTestApp(db)
	l, err := db.CreateShareWithPermission(context.Background(), u.ID, r.ID, "", 0, 0, "append")
	if err != nil {
		t.Fatal(err)
	}
	target := shareAddress(l.Token, r.Filename)
	key := uuid.NewString()
	post := func(want int, authors ...string) {
		t.Helper()
		req := httptest.NewRequest("POST", target, strings.NewReader("hello"))
		req.Header.Set("Idempotency-Key", key)
		for _, name := range authors {
			req.Header.Add("X-PlainMote-Author", name)
		}
		w := httptest.NewRecorder()
		a.handler.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%q got %d want %d", authors, w.Code, want)
		}
	}
	for _, bad := range []string{"", "a\nb", "evil\u202e", "x`[link](url)", strings.Repeat("a", 49)} {
		post(400, bad)
	}
	post(400, "first", "second")
	post(200, "Agent-A")
	post(200, "Agent-A")
	post(409, "Agent-B")
	post(409)
	key = uuid.NewString()
	post(200, "审阅助手 2")
	w := httptest.NewRecorder()
	a.handler.ServeHTTP(w, httptest.NewRequest("GET", target, nil))
	body := w.Body.String()
	if strings.Count(body, "\n\nhello") != 2 || !strings.Contains(body, "\n> `@Agent-A` · ") || !strings.Contains(body, "\n> `@审阅助手 2` · ") {
		t.Fatal(body)
	}
}

func TestPublicTextWritesRejectDuplicateControlHeaders(t *testing.T) {
	db, u, r := testDatabase(t)
	a := newTestApp(db)
	l, err := db.CreateShareWithPermission(context.Background(), u.ID, r.ID, "", 0, 0, "edit")
	if err != nil {
		t.Fatal(err)
	}
	target := shareAddress(l.Token, r.Filename)

	req := httptest.NewRequest("POST", target, strings.NewReader("hello"))
	req.Header.Add("Idempotency-Key", "")
	req.Header.Add("Idempotency-Key", uuid.NewString())
	w := httptest.NewRecorder()
	a.handler.ServeHTTP(w, req)
	if w.Code != 400 {
		t.Fatalf("duplicate Idempotency-Key: got %d want 400", w.Code)
	}

	req = httptest.NewRequest("PUT", target, strings.NewReader("replacement"))
	req.Header.Add("If-Match", "*")
	req.Header.Add("If-Match", `"stale"`)
	w = httptest.NewRecorder()
	a.handler.ServeHTTP(w, req)
	if w.Code != 400 {
		t.Fatalf("duplicate If-Match: got %d want 400", w.Code)
	}
}
