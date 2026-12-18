package web

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"plainmote/internal/store"
)

func (a *App) apiAppend(w http.ResponseWriter, r *http.Request, u User, id string) {
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 {
		a.apiFail(w, 400, "bad_request", "supply one Idempotency-Key UUID")
		return
	}
	body, ok := a.apiBody(w, r, store.MaxAppendBytes)
	if !ok {
		return
	}
	result, err := a.db.AppendResource(r.Context(), u.ID, id, keys[0], body, a.cfg.MaxContent)
	if err != nil {
		a.appendFailure(w, err)
		return
	}
	a.writeAPI(w, 200, result)
}

func (a *App) apiIncrement(w http.ResponseWriter, r *http.Request, u User, id string) {
	limit := 32 << 10
	q, parseErr := url.ParseQuery(r.URL.RawQuery)
	if parseErr != nil || len(q["cursor"]) > 1 || len(q["limit"]) > 1 {
		a.apiFail(w, 400, "bad_request", "invalid or duplicate query parameter")
		return
	}
	if q.Has("limit") {
		var err error
		limit, err = strconv.Atoi(q.Get("limit"))
		if err != nil {
			a.apiFail(w, 400, "bad_request", "invalid byte limit")
			return
		}
	}
	page, err := a.db.ReadIncrement(r.Context(), u.ID, id, q.Get("cursor"), limit)
	if err != nil {
		a.appendFailure(w, err)
		return
	}
	a.writeAPI(w, 200, page)
}

func (a *App) appendFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrAppendConflict):
		a.apiFail(w, 409, "idempotency_conflict", err.Error())
	case errors.Is(err, store.ErrResync):
		a.apiFail(w, 409, "resync_required", err.Error())
	case errors.Is(err, store.ErrAppendLimit):
		a.apiFail(w, 413, "append_limit", err.Error())
	case errors.Is(err, store.ErrNotAppendable):
		a.apiFail(w, 400, "unsupported_resource", err.Error())
	default:
		a.apiRefused(w, "append or resume", err)
	}
}
