package web

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"net/http"

	"plainmote/internal/store"
)

const (
	devLoginPath  = "/auth/dev"
	devCSRFCookie = "plainmote_dev_csrf"
)

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := a.currentUser(r); ok {
		http.Redirect(w, r, dashboardPath, http.StatusSeeOther)
		return
	}
	next := safeNext(r.URL.Query().Get("next"))
	data := pageData{LoginOptions: a.loginOptions(next), RegistrationMode: a.cfg.RegistrationMode}
	if a.cfg.DevLogin {
		var raw [24]byte
		if _, err := rand.Read(raw[:]); err != nil {
			a.renderError(w, http.StatusInternalServerError, err)
			return
		}
		token := base64.RawURLEncoding.EncodeToString(raw[:])
		http.SetCookie(w, &http.Cookie{Name: devCSRFCookie, Value: token, Path: devLoginPath, MaxAge: 600, HttpOnly: true, SameSite: http.SameSiteLaxMode})
		data.DevLogin = true
		data.DevLoginNext = next
		data.CSRF = token
	}
	if r.URL.Query().Get("deleted") == "1" {
		data.Notice = translate(requestLanguage(r).Locale, "account_deleted")
	}
	a.renderTemplate(w, r, http.StatusOK, "login.html", data)
}

// handleDevLogin signs into a local development account without leaving
// localhost for an external OAuth provider. Registered only when DevLogin is
// enabled, which config.Load restricts to http:// loopback origins.
func (a *App) handleDevLogin(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.DevLogin {
		writePlainError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writePlainError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: devCSRFCookie, Value: "", Path: devLoginPath, MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	cookie, err := r.Cookie(devCSRFCookie)
	token := r.FormValue("csrf")
	if err != nil || token == "" || cookie.Value == "" || subtle.ConstantTimeCompare([]byte(token), []byte(cookie.Value)) != 1 {
		writePlainError(w, http.StatusForbidden, "invalid csrf token")
		return
	}
	user, err := a.db.SignIn(r.Context(), store.Identity{
		Provider: store.ProviderGitHub,
		Subject:  "999999001",
		Login:    "localdev",
		Name:     "Local Dev",
	})
	if err != nil {
		a.renderError(w, http.StatusInternalServerError, err)
		return
	}
	session, csrf, expires, err := a.db.CreateSession(r.Context(), user.ID, a.cfg.SessionTTL)
	if err != nil {
		a.renderError(w, http.StatusInternalServerError, err)
		return
	}
	a.setSessionCookies(w, r, session, csrf, expires)
	next := safeNext(r.FormValue("next"))
	if next == "" {
		next = dashboardPath
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writePlainError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	user, sessionID, ok := a.currentUser(r)
	if ok {
		if !a.checkCSRF(r, sessionID) {
			a.confirmLogout(w, r, user, sessionID)
			return
		}
		_ = a.db.DeleteSession(r.Context(), sessionID)
	}
	a.clearSessionCookies(w)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// confirmLogout answers a sign-out whose form token did not match: a stale
// page, or a token changed in the browser. Signing out still needs this
// site's own form, so another site cannot sign anyone out, but the session
// is given a new token and a page to confirm with, rather than a refusal
// that leaves it signed in with every form broken.
func (a *App) confirmLogout(w http.ResponseWriter, r *http.Request, user User, sessionID string) {
	csrf, expires, err := a.db.RenewSessionCSRF(r.Context(), sessionID)
	if err != nil {
		a.renderError(w, http.StatusInternalServerError, err)
		return
	}
	a.setCSRFCookie(w, r, csrf, expires)
	data := a.basePage(r, user)
	data.CSRF = csrf
	a.renderTemplate(w, r, http.StatusForbidden, "logout.html", data)
}
