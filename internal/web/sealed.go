package web

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

// End-to-end encrypted resources, from the page's side. Everything that
// reaches these handlers was encrypted - or, to turn encryption off,
// decrypted - in the browser by sealed.js; they store it, check its shape and
// answer in JSON, since the script that sent it decides where to go next.
//
//	GET  /resources/sealed        the account's encrypted names, still encrypted
//	POST /resources/sealed        a new encrypted resource
//	POST /resources/{id}/sealed   action=save, seal or unseal

const sealedPath = "sealed"

// sealedRequestLimit bounds one request: older clients can send history in the
// same request. Current clients stage earlier versions individually.
func (a *App) sealedRequestLimit() int64 {
	// Keep the existing multipart byte budget independent of history count.
	const multipartBudget = 12
	return multipartBudget * (a.cfg.MaxContent + 64<<10)
}

func (a *App) sealedFail(w http.ResponseWriter, r *http.Request, status int, code string, err error) {
	message := ""
	if err != nil {
		text, failed := a.writeErrorText("sealed resource", err)
		if failed >= 500 {
			status = failed
		}
		message = localizePageError(requestLanguage(r).Locale, text)
	}
	a.keyringFail(w, status, code, message)
}

// readSealedForm parses one sealed request and checks it came from this
// site, with the session's CSRF token.
func (a *App) readSealedForm(w http.ResponseWriter, r *http.Request, sessionID string) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writePlainError(w, http.StatusMethodNotAllowed, "method not allowed")
		return false
	}
	if !a.sameOriginPost(r) {
		writePlainError(w, http.StatusForbidden, "cross-site post")
		return false
	}
	allowUpload(w, a.sealedRequestLimit())
	r.Body = http.MaxBytesReader(w, r.Body, a.sealedRequestLimit())
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		a.keyringFail(w, http.StatusRequestEntityTooLarge, "too_large", "")
		return false
	}
	if !a.checkCSRF(r, sessionID) {
		writePlainError(w, http.StatusForbidden, "invalid csrf token")
		return false
	}
	return true
}

var errPartTooLarge = errors.New("part too large")

// part reads a file field of the form. A missing field returns nil, nil;
// an unreadable or oversized field returns an error so callers never confuse
// a failed upload with an omitted part.
func (a *App) part(r *http.Request, name string) ([]byte, error) {
	files := r.MultipartForm.File[name]
	if len(files) == 0 {
		return nil, nil
	}
	file, err := files[0].Open()
	if err != nil {
		return nil, fmt.Errorf("open part %s: %w", name, err)
	}
	defer file.Close()
	limit := a.cfg.MaxContent + 64<<10
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read part %s: %w", name, err)
	}
	if int64(len(data)) > limit {
		return nil, errPartTooLarge
	}
	return data, nil
}

func (a *App) failSealedPart(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errPartTooLarge) {
		a.keyringFail(w, http.StatusRequestEntityTooLarge, "too_large", "")
		return
	}
	a.sealedFail(w, r, http.StatusBadRequest, "bad_request", err)
}

func base64Field(r *http.Request, name string) []byte {
	value, err := base64.RawURLEncoding.DecodeString(r.FormValue(name))
	if err != nil {
		return nil
	}
	return value
}

// versionFields gathers the earlier versions a request carries, named
// version_<n>_<field>.
func versionNumbers(r *http.Request) []int {
	seen := map[int]bool{}
	var numbers []int
	collect := func(key string) {
		if !strings.HasPrefix(key, "version_") {
			return
		}
		rest := strings.TrimPrefix(key, "version_")
		number, err := strconv.Atoi(rest[:max(strings.IndexByte(rest, '_'), 0)])
		if err == nil && number > 0 && !seen[number] {
			seen[number] = true
			numbers = append(numbers, number)
		}
	}
	for key := range r.MultipartForm.Value {
		collect(key)
	}
	for key := range r.MultipartForm.File {
		collect(key)
	}
	return numbers
}

func (a *App) handleSealedIndex(w http.ResponseWriter, r *http.Request, user User, sessionID string) {
	if r.Method == http.MethodPost {
		a.handleSealedCreate(w, r, user, sessionID)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, POST")
		writePlainError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	query := r.URL.Query()
	var entries []store.SealedEntry
	var err error
	if query.Get("trash") == "1" {
		entries, err = a.db.TrashedSealedIndex(r.Context(), user.ID)
	} else {
		kind := query.Get("kind")
		if kind != store.KindResource && kind != store.KindQuickShare {
			kind = ""
		}
		entries, err = a.db.SealedIndexBy(r.Context(), user.ID, kind, resourceTags(query["tag"]))
	}
	if err != nil {
		a.serverError(w, "list sealed resources", err)
		return
	}
	type entry struct {
		ID         string `json:"id"`
		SealedKey  string `json:"sealed_key"`
		SealedMeta string `json:"sealed_meta"`
	}
	out := make([]entry, 0, len(entries))
	encode := base64.RawURLEncoding.EncodeToString
	for _, e := range entries {
		out = append(out, entry{ID: e.ID, SealedKey: encode(e.SealedKey), SealedMeta: encode(e.SealedMeta)})
	}
	w.Header().Set("Cache-Control", "no-store")
	a.writeJSON(w, http.StatusOK, map[string]any{"resources": out})
}

func (a *App) handleSealedCreate(w http.ResponseWriter, r *http.Request, user User, sessionID string) {
	if !a.readSealedForm(w, r, sessionID) {
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	var (
		resource Resource
		err      error
	)
	folderID := strings.TrimSpace(r.FormValue("folder_id"))
	if uploadToken := r.FormValue("upload_token"); uploadToken != "" {
		var ticket store.UploadTicket
		ticket, err = a.verifyUploadToken(uploadToken, uploadPurposeSealedCreate, user.ID, r.FormValue("id"))
		if err == nil {
			resource, err = a.db.CreateSealedResourceFromUploadInFolder(r.Context(), user.ID, folderID, ticket,
				base64Field(r, "meta"), base64Field(r, "sealed_key"))
		}
	} else {
		var content []byte
		content, err = a.part(r, "content")
		if err != nil {
			a.failSealedPart(w, r, err)
			return
		}
		var fallbackUploadID string
		fallbackUploadID, err = a.fallbackUploadID(r.FormValue("fallback_upload_token"), uploadPurposeSealedCreate, user.ID, r.FormValue("id"))
		if err == nil {
			resource, err = a.db.CreateSealedResourceInFolder(r.Context(), user.ID, r.FormValue("id"), folderID, fallbackUploadID,
				store.SealedPart{Content: content, Meta: base64Field(r, "meta")}, base64Field(r, "sealed_key"))
		}
	}
	if err != nil {
		a.sealedFail(w, r, http.StatusBadRequest, "refused", err)
		return
	}
	a.writeJSON(w, http.StatusCreated, map[string]string{"location": appendModalParam("/resources/"+resource.ID+"?created=1", modalModeFromRequest(r))})
}

var errStageLimited = errors.New("conversion stage rate limited")

func (a *App) stageLimited(w http.ResponseWriter, r *http.Request, retry time.Duration) {
	secs := min(max(int((retry+time.Second-1)/time.Second), 1), 600)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	msg := fmt.Sprintf(translate(requestLanguage(r).Locale, "seal_rate_limited"), secs)
	a.keyringFail(w, http.StatusTooManyRequests, "rate_limited", msg)
}

func (a *App) handleSealedAction(w http.ResponseWriter, r *http.Request, user User, sessionID, resourceID string) {
	if !a.readSealedForm(w, r, sessionID) {
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	base := versionNumber(r.FormValue("base_version"))
	var err error
	answer := map[string]any{}
	if action := r.FormValue("action"); action == "seal" || action == "unseal" {
		// Final verification reads history before taking the publication lock.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(15 * time.Minute))
	}
	switch r.FormValue("action") {
	case "save":
		var result store.SaveResult
		if uploadToken := r.FormValue("upload_token"); uploadToken != "" {
			var ticket store.UploadTicket
			ticket, err = a.verifyUploadToken(uploadToken, uploadPurposeSealedSave, user.ID, resourceID)
			if err == nil {
				result, err = a.db.SaveSealedResourceFromUpload(r.Context(), user.ID, resourceID, base, ticket,
					base64Field(r, "meta"))
			}
		} else {
			var content []byte
			content, err = a.part(r, "content")
			if err != nil {
				a.failSealedPart(w, r, err)
				return
			}
			var fallbackUploadID string
			fallbackUploadID, err = a.fallbackUploadID(r.FormValue("fallback_upload_token"), uploadPurposeSealedSave, user.ID, resourceID)
			if err == nil {
				result, err = a.db.SaveSealedResourceWithFallbackUpload(r.Context(), user.ID, resourceID, fallbackUploadID, base,
					store.SealedPart{Content: content, Meta: base64Field(r, "meta")})
			}
		}
		if err == nil {
			saved := "0"
			if result.NewVersion {
				saved = strconv.Itoa(result.Version)
			}
			location := "/resources/" + resourceID + "?saved=" + saved
			if result.Trimmed > 0 {
				location += "&trimmed=" + strconv.Itoa(result.Trimmed)
			}
			answer["location"] = appendModalParam(location, modalModeFromRequest(r))
		}
	case "abort_conversion":
		err = a.db.AbortConversion(r.Context(), user.ID, resourceID, r.FormValue("batch"))
	case "stage_seal", "stage_unseal":
		if !a.limits.stageConc.acquire(user.ID) {
			a.limits.stageGuard.concurrencyDenied.Add(1)
			a.stageLimited(w, r, 2*time.Second)
			return
		}
		defer a.limits.stageConc.release(user.ID)
		content, partErr := a.part(r, "content")
		if partErr != nil {
			a.failSealedPart(w, r, partErr)
			return
		}
		action := r.FormValue("action")
		batch := r.FormValue("batch")
		number := versionNumber(r.FormValue("number"))
		retry := a.limits.stageGuard.byteRetry(user.ID, len(content), time.Now().UTC())
		if retry > 0 {
			a.stageLimited(w, r, retry)
			return
		}
		gate := func(id string) error {
			// Use the same UUID identity as the validated database rows.
			batchID, err := uuid.Parse(batch)
			if err != nil {
				return err
			}
			var ok bool
			ok, retry = a.limits.allowConversionStage(user.ID, id, action, batchID.String(), number, len(content), time.Now().UTC())
			if !ok {
				return errStageLimited
			}
			return nil
		}
		err = a.db.StageConversionWithGate(r.Context(), user.ID, resourceID, batch, base, number, action == "stage_seal",
			content, base64Field(r, "meta"), strings.TrimSpace(r.FormValue("filename")), gate)
		if errors.Is(err, errStageLimited) {
			a.stageLimited(w, r, retry)
			return
		}
	case "seal":
		versions := map[int]store.SealedPart{}
		for _, number := range versionNumbers(r) {
			prefix := fmt.Sprintf("version_%d_", number)
			versionContent, partErr := a.part(r, prefix+"content")
			if partErr != nil {
				a.failSealedPart(w, r, partErr)
				return
			}
			versions[number] = store.SealedPart{Content: versionContent, Meta: base64Field(r, prefix+"meta")}
		}
		content, partErr := a.part(r, "content")
		if partErr != nil {
			a.failSealedPart(w, r, partErr)
			return
		}
		var revoked int
		revoked, err = a.db.SealResourceBatch(r.Context(), user.ID, resourceID, base, r.FormValue("batch"),
			store.SealedPart{Content: content, Meta: base64Field(r, "meta")}, versions, base64Field(r, "sealed_key"))
		if err == nil {
			answer["location"] = appendModalParam("/resources/"+resourceID+"?sealed=1", modalModeFromRequest(r))
			answer["revoked"] = revoked
		}
	case "unseal":
		versions := map[int]store.PlainPart{}
		for _, number := range versionNumbers(r) {
			prefix := fmt.Sprintf("version_%d_", number)
			versionContent, partErr := a.part(r, prefix+"content")
			if partErr != nil {
				a.failSealedPart(w, r, partErr)
				return
			}
			versions[number] = store.PlainPart{Content: versionContent, Filename: strings.TrimSpace(r.FormValue(prefix + "filename"))}
		}
		content, partErr := a.part(r, "content")
		if partErr != nil {
			a.failSealedPart(w, r, partErr)
			return
		}
		err = a.db.UnsealResourceBatch(r.Context(), user.ID, resourceID, base, r.FormValue("batch"), store.PlainPart{
			Content: content, Name: strings.TrimSpace(r.FormValue("name")), Filename: strings.TrimSpace(r.FormValue("filename")),
		}, versions)
		if err == nil {
			answer["location"] = appendModalParam("/resources/"+resourceID+"?unsealed=1", modalModeFromRequest(r))
		}
	default:
		a.keyringFail(w, http.StatusBadRequest, "bad_request", "")
		return
	}
	var conflict *store.VersionConflict
	switch {
	case errors.As(err, &conflict):
		w.Header().Set("Content-Type", "application/json")
		a.writeJSON(w, http.StatusConflict, map[string]any{"error": "conflict", "current_version": conflict.Current,
			"message": localizePageError(requestLanguage(r).Locale, conflict.Error())})
	case errors.Is(err, store.ErrNotFound):
		a.keyringFail(w, http.StatusNotFound, "not_found", "")
	case err != nil:
		a.sealedFail(w, r, http.StatusBadRequest, "refused", err)
	default:
		a.writeJSON(w, http.StatusOK, answer)
	}
}

// createSealedShare makes a link to an encrypted resource with the keys the
// browser made for it.
func (a *App) createSealedShare(r *http.Request, user User, resourceID string) error {
	ttl, err := shareTTL(r)
	if err != nil {
		ttl = defaultShareTTL
	}
	maxUses, err := shareUses(r)
	if err != nil {
		maxUses = defaultShareUses
	}
	_, err = a.db.CreateSealedShare(r.Context(), user.ID, resourceID, r.FormValue("link_id"), strings.TrimSpace(r.FormValue("name")),
		ttl, maxUses, base64Field(r, "sealed_key"), base64Field(r, "owner_key"))
	return err
}

// Serve conversion metadata in bounded pages, after handleVersions has
// checked ownership. The final conversion still checks the exact version set.
func (a *App) handleHistoryMetadata(w http.ResponseWriter, r *http.Request, user User, resource Resource) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writePlainError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if resource.TakenDown || resource.QuickShare() {
		writePlainError(w, http.StatusNotFound, "resource not found")
		return
	}
	before := versionNumber(r.URL.Query().Get("before"))
	if before <= 0 || before > resource.Version {
		writePlainError(w, http.StatusBadRequest, "invalid cursor")
		return
	}
	versions, err := a.db.VersionsBefore(r.Context(), user.ID, resource.ID, before, 51)
	if err != nil {
		a.serverError(w, "read conversion history", err)
		return
	}
	next := 0
	if len(versions) > 50 {
		versions = versions[:50]
		next = versions[49].Number
	}
	type entry struct {
		Number   int    `json:"n"`
		Filename string `json:"f,omitempty"`
		Type     string `json:"t,omitempty"`
		Encoding string `json:"e,omitempty"`
		Meta     string `json:"m,omitempty"`
	}
	out := make([]entry, 0, len(versions))
	for _, v := range versions {
		e := entry{Number: v.Number, Filename: v.Filename, Type: v.ContentType, Encoding: v.ContentEncoding}
		if len(v.SealedMeta) > 0 {
			e = entry{Number: v.Number, Meta: base64.RawURLEncoding.EncodeToString(v.SealedMeta)}
		}
		out = append(out, e)
	}
	a.writeJSON(w, http.StatusOK, map[string]any{"versions": out, "next": next, "current": resource.Version})
}
