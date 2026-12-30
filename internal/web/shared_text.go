package web

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

// The URL is the sole credential. Reject browser writes, including simple
// form submissions. curl --data-binary defaults to a form media type but
// the body is always raw bytes and must never undergo form decoding.
func (a *App) writeSharedText(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" || r.Header.Get("Referer") != "" {
		a.shareError(w, 403, "forbidden", "browser writes refused")
		return
	}
	token, ok := splitDeliveryPath(r.URL.Path)
	if !ok {
		a.shareError(w, 404, "not_found", "link unavailable")
		return
	}
	now := time.Now()
	if !a.limits.shareWrites.allow("ip:"+addressKey(a.clientIP(r)), now) || !a.limits.shareWrites.allow("link:"+token, now) {
		a.shareError(w, 429, "rate_limit", "try again later")
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		typ, params, err := mime.ParseMediaType(ct)
		if err != nil || (typ != "text/plain" && typ != "application/octet-stream" && typ != "application/x-www-form-urlencoded") || (params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
			a.shareError(w, 415, "unsupported", "expected UTF-8 text")
			return
		}
	}
	var key, author string
	var matches func(store.Resource) bool
	limit := min(a.cfg.MaxContent, int64(10<<20))
	if r.Method == http.MethodPost {
		if names := r.Header.Values("X-PlainMote-Author"); len(names) > 0 {
			if len(names) != 1 || names[0] == "" {
				a.shareError(w, 400, "invalid_author", "expected one author name of 1–48 characters")
				return
			}
			author = names[0]
		}
		if keys := r.Header.Values("Idempotency-Key"); len(keys) > 1 {
			a.shareError(w, 400, "invalid_key", "expected a nonzero UUID in Idempotency-Key")
			return
		} else if len(keys) == 1 {
			key = keys[0]
		}
		if key == "" {
			key = uuid.NewString()
		}
		id, err := uuid.Parse(key)
		if err != nil || id == uuid.Nil {
			a.shareError(w, 400, "invalid_key", "expected a nonzero UUID in Idempotency-Key")
			return
		}
		limit = min(limit, int64(store.MaxAppendBytes))
	} else {
		tags := r.Header.Values("If-Match")
		if len(tags) > 1 {
			a.shareError(w, 400, "bad_request", "expected one If-Match header")
			return
		}
		if len(tags) == 1 && tags[0] != "" && tags[0] != "*" {
			tag := tags[0]
			matches = func(res store.Resource) bool {
				return tag == storedETag(res, store.ContentTypeWithEncoding(res.ContentType, res.ContentEncoding))
			}
		}
	}
	var err error
	data, ok := a.readShareBody(w, r, limit)
	if !ok {
		return
	}
	meta := a.requestMetadata(r)
	if r.Method == http.MethodPost {
		var result store.AppendResult
		result, err = a.db.AppendShared(r.Context(), token, key, author, data, a.cfg.MaxContent, meta)
		if err == nil {
			a.writeJSON(w, 200, result)
			return
		}
	} else {
		var result store.SaveResult
		result, err = a.db.EditShared(r.Context(), token, matches, data, a.cfg.MaxContent, meta)
		if err == nil {
			a.writeJSON(w, 200, map[string]int{"version": result.Version})
			return
		}
	}
	switch {
	case errors.Is(err, store.ErrInvalidShareAuthor):
		a.shareError(w, 400, "invalid_author", "expected a name of 1–48 characters starting with a letter or number")
	case errors.Is(err, store.ErrNotFound):
		a.shareError(w, 404, "not_found", "link unavailable")
	case errors.Is(err, store.ErrVersionConflict) && matches != nil:
		a.shareError(w, 412, "precondition_failed", "resource changed")
	case errors.Is(err, store.ErrVersionConflict), errors.Is(err, store.ErrAppendConflict):
		a.shareError(w, 409, "conflict", "version or request key conflict")
	case errors.Is(err, store.ErrStorageBusy):
		w.Header().Set("Retry-After", "5")
		a.shareError(w, http.StatusServiceUnavailable, "busy", "storage busy; try again shortly")
	case errors.Is(err, store.ErrAppendLimit), errors.Is(err, store.ErrQuotaExceeded):
		a.shareError(w, 413, "limit", "storage or size limit reached")
	case errors.Is(err, store.ErrNotAppendable), store.IsRefusal(err):
		a.shareError(w, 400, "bad_request", "expected nonempty UTF-8 text")
	default:
		a.serverError(w, "write shared text", err)
	}
}

func (a *App) shareError(w http.ResponseWriter, status int, code, message string) {
	a.writeJSON(w, status, map[string]string{"error": code, "message": message})
}

// readShareBody reads a request body no larger than a resource may be.
func (a *App) readShareBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	if r.ContentLength > limit {
		a.shareError(w, http.StatusRequestEntityTooLarge, "too_large", "content is too large")
		return nil, false
	}
	allowUpload(w, limit)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			a.shareError(w, http.StatusRequestEntityTooLarge, "too_large", "content is too large")
		} else {
			a.shareError(w, http.StatusBadRequest, "bad_request", "could not read the request body")
		}
		return nil, false
	}
	return body, true
}
