package web

import (
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"plainmote/internal/store"
)

// The URL is the only credential. Each method requires a non-simple header
// so a cross-site HTML form cannot submit a write.
func (a *App) writeSharedText(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	origin, site := r.Header.Get("Origin"), r.Header.Get("Sec-Fetch-Site")
	if (origin != "" && origin != a.baseURL(r)) || (site != "" && site != "same-origin") {
		a.apiFail(w, 403, "forbidden", "cross-origin write refused")
		return
	}
	token, ok := splitDeliveryPath(r.URL.Path)
	if !ok {
		a.apiFail(w, 404, "not_found", "link unavailable")
		return
	}
	now := time.Now()
	if !a.limits.shareWrites.allow("ip:"+addressKey(a.clientIP(r)), now) || !a.limits.shareWrites.allow("link:"+token, now) {
		a.apiFail(w, 429, "rate_limit", "try again later")
		return
	}
	typ, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || typ != "text/plain" || (params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		a.apiFail(w, 415, "unsupported", "expected UTF-8 text/plain")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	base, _ := strconv.Atoi(r.Header.Get("X-PlainMote-Version"))
	limit := min(a.cfg.MaxContent, int64(10<<20))
	if r.Method == http.MethodPost {
		id, err := uuid.Parse(key)
		if err != nil || id == uuid.Nil {
			a.apiFail(w, 400, "invalid_key", "expected a nonzero UUID in Idempotency-Key")
			return
		}
		limit = min(limit, int64(store.MaxAppendBytes))
	} else if base <= 0 {
		a.apiFail(w, 428, "version_required", "expected X-PlainMote-Version")
		return
	}
	data, ok := a.apiBody(w, r, limit)
	if !ok {
		return
	}
	meta := a.requestMetadata(r)
	if r.Method == http.MethodPost {
		var result store.AppendResult
		result, err = a.db.AppendShared(r.Context(), token, key, data, a.cfg.MaxContent, meta)
		if err == nil {
			a.writeAPI(w, 200, result)
			return
		}
	} else {
		var result store.SaveResult
		result, err = a.db.EditShared(r.Context(), token, base, data, a.cfg.MaxContent, meta)
		if err == nil {
			a.writeAPI(w, 200, map[string]int{"version": result.Version})
			return
		}
	}
	switch {
	case errors.Is(err, store.ErrNotFound):
		a.apiFail(w, 404, "not_found", "link unavailable")
	case errors.Is(err, store.ErrVersionConflict), errors.Is(err, store.ErrAppendConflict):
		a.apiFail(w, 409, "conflict", "version or request key conflict")
	case errors.Is(err, store.ErrAppendLimit), errors.Is(err, store.ErrQuotaExceeded):
		a.apiFail(w, 413, "limit", "storage or size limit reached")
	case errors.Is(err, store.ErrNotAppendable), store.IsRefusal(err):
		a.apiFail(w, 400, "bad_request", "expected nonempty UTF-8 text")
	default:
		a.serverError(w, "write shared text", err)
	}
}
