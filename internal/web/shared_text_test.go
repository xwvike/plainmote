package web

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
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
