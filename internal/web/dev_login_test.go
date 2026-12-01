package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestDevLoginOffByDefault(t *testing.T) {
	db, _, _ := testDatabase(t)
	app := newTestApp(db)

	login := httptest.NewRecorder()
	app.Handler().ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/login", nil))
	if strings.Contains(login.Body.String(), devLoginPath) {
		t.Fatal("/login must not show dev login when DevLogin is false")
	}

	post := httptest.NewRecorder()
	app.Handler().ServeHTTP(post, httptest.NewRequest(http.MethodPost, devLoginPath, nil))
	if post.Code != http.StatusNotFound {
		t.Fatalf("POST %s with DevLogin off: got %d, want 404", devLoginPath, post.Code)
	}
}

func TestDevLoginRequiresCSRFAndSignsIn(t *testing.T) {
	db, _, _ := testDatabase(t)
	app := &App{db: db, cfg: Config{
		MaxContent: 4 << 20, PublicURL: "http://localhost:8964",
		SessionTTL: time.Hour, DevLogin: true,
	}}
	app.templates = app.templateSet()
	app.handler = app.routes()

	login := httptest.NewRecorder()
	app.Handler().ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/login?next=/account/trash", nil))
	if login.Code != http.StatusOK || !strings.Contains(login.Body.String(), devLoginPath) {
		t.Fatalf("GET /login: code=%d missing dev login form", login.Code)
	}
	var csrfCookieVal *http.Cookie
	for _, c := range login.Result().Cookies() {
		if c.Name == devCSRFCookie {
			csrfCookieVal = c
		}
	}
	if csrfCookieVal == nil || csrfCookieVal.Value == "" {
		t.Fatal("GET /login did not set dev CSRF cookie")
	}

	// Missing CSRF is rejected.
	bad := httptest.NewRecorder()
	app.Handler().ServeHTTP(bad, httptest.NewRequest(http.MethodPost, devLoginPath, nil))
	if bad.Code != http.StatusForbidden {
		t.Fatalf("POST %s without CSRF: got %d, want 403", devLoginPath, bad.Code)
	}

	// Valid POST signs in and redirects to safe next path.
	form := url.Values{"csrf": {csrfCookieVal.Value}, "next": {"/account/trash"}}
	req := httptest.NewRequest(http.MethodPost, devLoginPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(csrfCookieVal)
	ok := httptest.NewRecorder()
	app.Handler().ServeHTTP(ok, req)
	if ok.Code != http.StatusSeeOther || ok.Header().Get("Location") != "/account/trash" {
		t.Fatalf("POST %s: got %d -> %q, want 303 -> /account/trash", devLoginPath, ok.Code, ok.Header().Get("Location"))
	}
	var hasSession bool
	for _, c := range ok.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			hasSession = true
		}
	}
	if !hasSession {
		t.Fatal("dev sign-in did not set session cookie")
	}
}
