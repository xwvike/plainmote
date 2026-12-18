package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"plainmote/internal/store"
)

// The terms a new share starts with. The lifetime is what limits it, not a use
// count: a link sent through a chat app is fetched first by that app's preview
// crawler, so a single-use default was spent before the recipient ever saw it.
// An hour keeps a forwarded link from staying useful for long, and lands on a
// preset the settings dialog can show as selected. Both are one click away
// from being changed.
const (
	defaultShareTTL  = time.Hour
	defaultShareUses = 0
)

func (a *App) handleResources(w http.ResponseWriter, r *http.Request) {
	user, sessionID, ok := a.requireUser(w, r)
	if !ok {
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/resources/")
	if path == "new" || path == "new/" {
		a.handleNewResource(w, r, user, sessionID)
		return
	}
	if path == sealedPath {
		a.handleSealedIndex(w, r, user, sessionID)
		return
	}
	if path == foldersPath || path == foldersPath+"/" {
		a.handleFolders(w, r, user, sessionID)
		return
	}
	if path == movePath || path == movePath+"/" {
		a.handleMoveResource(w, r, user, sessionID)
		return
	}
	if path == renamePath || path == renamePath+"/" {
		a.handleRenameResource(w, r, user, sessionID)
		return
	}
	if path == trashPath || path == trashPath+"/" {
		http.Redirect(w, r, accountTrashPath, http.StatusFound)
		return
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		a.handleDashboard(w, r, user, nil)
		return
	}
	resourceID := parts[0]
	switch {
	case len(parts) == 1:
		a.handleResource(w, r, user, sessionID, resourceID)
	case len(parts) == 2 && parts[1] == "raw":
		a.handleRawPreview(w, r, user, resourceID)
	case len(parts) == 2 && parts[1] == "tags":
		a.handleResourceTags(w, r, user, sessionID, resourceID)
	case len(parts) == 2 && parts[1] == "share":
		a.handleShare(w, r, user, sessionID, resourceID)
	case len(parts) == 2 && parts[1] == "logs":
		a.handleResourceLogs(w, r, user, resourceID)
	case len(parts) == 2 && parts[1] == sealedPath:
		a.handleSealedAction(w, r, user, sessionID, resourceID)
	case len(parts) >= 2 && parts[1] == "versions":
		a.handleVersions(w, r, user, sessionID, resourceID, parts[2:])
	default:
		writePlainError(w, http.StatusNotFound, "not found")
	}
}

// actionDelete removes the resource for good. It is reached from a confirm
// dialog rather than the save bar, because nothing here undoes it.
const actionDelete = "delete"

// actionKeep makes a quick share an ordinary resource.
const actionKeep = "keep"

// handleNewResource renders the same page as an existing resource, with empty
// fields: creating and editing are one screen. A chosen file is read into the
// editor and saved from there, the same as text that was typed.
func (a *App) handleNewResource(w http.ResponseWriter, r *http.Request, user User, sessionID string) {
	if r.Method == http.MethodGet {
		data := a.basePage(r, user)
		data.IsNew = true
		data.ModalMode = modalModeFromRequest(r)
		var ext string
		switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type"))) {
		case "md", "markdown":
			ext = "md"
		case "txt", "text":
			ext = "txt"
		case "json":
			ext = "json"
		case "yaml", "yml":
			ext = "yaml"
		case "conf", "ini", "cfg":
			ext = "conf"
		case "sh", "bash":
			ext = "sh"
		}
		if ext != "" {
			data.Resource.Filename = translate(requestLanguage(r).Locale, "untitled_stem") + "." + ext
		}
		if folderID := strings.TrimSpace(r.URL.Query().Get("folder")); folderID != "" {
			if crumbs, err := a.db.FolderBreadcrumbs(r.Context(), user.ID, folderID); err == nil {
				data.CurrentFolderID = folderID
				data.FolderCrumbs = crumbs
			}
		}
		var err error
		if data.HasKeyring, err = a.db.HasKeyring(r.Context(), user.ID); err != nil {
			a.renderError(w, http.StatusInternalServerError, err)
			return
		}
		data.keyringChecked = true
		a.renderTemplate(w, r, http.StatusOK, "resource.html", data)
		return
	}
	if r.Method != http.MethodPost {
		writePlainError(w, http.StatusForbidden, "invalid request")
		return
	}
	cleanup, parseErr := prepareResourcePost(w, r, a.cfg.MaxContent)
	defer cleanup()
	modalMode := modalModeFromRequest(r)
	if parseErr != nil {
		text, status := a.writeErrorText("create resource", parseErr)
		if isOversizeError(parseErr) {
			status = http.StatusRequestEntityTooLarge
			text = "content is too large"
		}
		if wantsUploadJSON(r) {
			a.writeAPI(w, status, map[string]string{"message": localizePageError(requestLanguage(r).Locale, text)})
			return
		}
		data := a.basePageWithError(r, user, text)
		data.IsNew = true
		data.ModalMode = modalMode
		a.renderTemplate(w, r, status, "resource.html", data)
		return
	}
	if !a.checkCSRF(r, sessionID) {
		writePlainError(w, http.StatusForbidden, "invalid request")
		return
	}
	form, err := readResourceForm(r, a.cfg.MaxContent)
	folderID := strings.TrimSpace(r.FormValue("folder_id"))
	if err == nil {
		if form.Filename == "" && form.Name == "" && form.UploadFilename == "" && form.UploadToken == "" {
			form.Filename = translate(requestLanguage(r).Locale, "untitled_resource")
			form.Name = form.Filename
		}
		var resource Resource
		if form.UploadToken != "" {
			var ticket store.UploadTicket
			ticket, err = a.verifyUploadToken(form.UploadToken, uploadPurposeResourceCreate, user.ID, "")
			if err == nil {
				resource, err = a.db.CreateResourceFromUploadInFolder(r.Context(), user.ID, folderID, ticket, form.Name, form.Filename, uploadName(form.UploadFilename), form.ContentEncoding)
			}
		} else {
			var fallbackUploadID string
			fallbackUploadID, err = a.fallbackUploadID(form.FallbackUploadToken, uploadPurposeResourceCreate, user.ID, "")
			if err == nil {
				resource, err = a.db.CreateResourceWithFallbackUploadInFolder(r.Context(), user.ID, folderID, fallbackUploadID, form.Name, form.Filename, form.Content, form.ContentEncoding)
			}
		}
		if err == nil {
			location := appendModalParam("/resources/"+resource.ID+"?created=1", modalMode)
			if wantsUploadJSON(r) {
				a.writeAPI(w, http.StatusCreated, map[string]string{"location": location})
				return
			}
			http.Redirect(w, r, location, http.StatusSeeOther)
			return
		}
	}
	text, status := a.writeErrorText("create resource", err)
	if wantsUploadJSON(r) {
		a.writeAPI(w, status, map[string]string{"message": localizePageError(requestLanguage(r).Locale, text)})
		return
	}
	body, recovered := editableText(form.Content, form.Filename, form.ContentEncoding)
	if form.Uploaded && !recovered {
		// The only body that cannot be handed back. Saying so beats a page
		// that silently comes back without the file that was just read.
		text += "（该内容无法在页面中保留，请重新选择文件）"
	}
	data := a.basePageWithError(r, user, text)
	data.IsNew = true
	data.ModalMode = modalMode
	data.CurrentFolderID = strings.TrimSpace(r.FormValue("folder_id"))
	data.Resource = Resource{Name: form.Name, Filename: form.Filename, ContentSize: int64(len(form.Content)), ContentEncoding: form.ContentEncoding}
	data.ContentEncoding = form.ContentEncoding
	data.ContentEOL = form.ContentEOL
	data.ContentText = body
	a.renderTemplate(w, r, status, "resource.html", data)
}

// editableText is what a refused save can put back in the editor. A browser
// cannot refill a file input, so a page that comes back without the body has
// thrown the upload away; anything that decodes as text goes back, and the
// caller is told when it could not.
func editableText(content []byte, filename, encoding string) (string, bool) {
	if len(content) == 0 {
		return "", false
	}
	text, encodingName, err := store.DecodeText(content, encoding)
	if err != nil {
		return "", false
	}
	if contentType, _ := store.DetectContent(filename, content, encodingName); !store.TextLike(contentType) {
		return "", false
	}
	return text, true
}

// resourceForm is one submission of the resource screen. An uploaded file wins
// over the textarea, so picking a file and saving replaces the content.
type resourceForm struct {
	Name     string
	Filename string
	Content  []byte
	// ContentEncoding is the source file encoding selected or detected in the
	// editor. Uploaded bytes already use it; textarea content is converted to
	// it before reaching the store.
	ContentEncoding string
	// ContentEOL is the line ending the body is written with. It is not stored:
	// it is detected from the bytes whenever the page is rendered, so there is
	// nothing to migrate and nothing that can go stale against the content.
	ContentEOL          string
	Uploaded            bool
	UploadToken         string
	FallbackUploadToken string
	UploadFilename      string
	UploadSHA256        string

	// ContentGiven separates "the editor sent an empty box" from "this form
	// had no content field at all". A binary resource is edited through a
	// preview, not a textarea, so saving its name must leave the bytes alone
	// rather than read the absent field as a deletion.
	ContentGiven bool
}

func isOversizeError(err error) bool {
	if err == nil {
		return false
	}
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr) || strings.Contains(err.Error(), "too large")
}

// prepareResourcePost applies the upload size limit and write deadline and
// parses the request body once, before any form field (including CSRF) is read.
func prepareResourcePost(w http.ResponseWriter, r *http.Request, maxBytes int64) (func(), error) {
	noop := func() {}
	limit := maxBytes + 64*1024
	if r.ContentLength > limit {
		return noop, errors.New("content is too large")
	}
	// The length check above only sees a declared length. A chunked request
	// declares none, and ParseMultipartForm spills whatever does not fit in
	// memory to a temporary file with no ceiling of its own - on /tmp, which
	// is tmpfs in the production container. Bounding the reader bounds both.
	allowUpload(w, limit)
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		if err := r.ParseMultipartForm(min(maxBytes+1, 32<<20)); err != nil {
			return noop, fmt.Errorf("read upload: %w", err)
		}
		return func() {
			if r.MultipartForm != nil {
				_ = r.MultipartForm.RemoveAll()
			}
		}, nil
	}
	if err := r.ParseForm(); err != nil {
		return noop, fmt.Errorf("read form: %w", err)
	}
	return noop, nil
}

func readResourceForm(r *http.Request, maxBytes int64) (resourceForm, error) {
	var form resourceForm
	multipartForm := strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data")
	filename := strings.TrimSpace(r.FormValue("filename"))
	name := r.FormValue("name")
	if r.Form["name"] == nil {
		// Single-filename UI omits the redundant Name field; unify both.
		name = filename
	}
	form = resourceForm{
		Name:                name,
		Filename:            filename,
		Content:             []byte(r.FormValue("content")),
		ContentEncoding:     strings.TrimSpace(r.FormValue("content_encoding")),
		ContentEOL:          store.NormalizeEOLName(r.FormValue("content_eol")),
		ContentGiven:        r.Form["content"] != nil,
		UploadToken:         strings.TrimSpace(r.FormValue("upload_token")),
		FallbackUploadToken: strings.TrimSpace(r.FormValue("fallback_upload_token")),
		UploadFilename:      strings.TrimSpace(r.FormValue("upload_filename")),
		UploadSHA256:        strings.TrimSpace(r.FormValue("upload_sha256")),
	}
	if form.UploadToken != "" {
		form.Content = nil
		form.ContentGiven = true
		form.Uploaded = true
		return form, nil
	}
	// Only a multipart submission can carry a file; anything else simply has
	// none, which is not an error.
	if multipartForm {
		if uploaded, uploadedAs, err := readUploadedFile(r, maxBytes); err != nil {
			return form, err
		} else if uploaded != nil {
			form.Content = uploaded
			form.ContentGiven = true
			form.Uploaded = true
			form.Filename = store.RefitFilename(form.Filename, uploadedAs, uploaded)
		}
	}
	if form.ContentGiven && !form.Uploaded {
		// Line endings first: the submitted value has been through a textarea,
		// which the browser normalises to CRLF on the way out no matter what
		// the file actually used.
		body := store.ApplyEOL(string(form.Content), form.ContentEOL)
		encoded, encodingName, err := store.EncodeText(body, form.ContentEncoding)
		if err != nil {
			return form, err
		}
		form.Content = encoded
		form.ContentEncoding = encodingName
	}
	if int64(len(form.Content)) > maxBytes {
		return form, errors.New("content is too large")
	}
	return form, nil
}

// readUploadedFile returns the chosen file's bytes and the name it was
// chosen under.
func readUploadedFile(r *http.Request, maxBytes int64) ([]byte, string, error) {
	file, header, err := r.FormFile("upload")
	if errors.Is(err, http.ErrMissingFile) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("read upload: %w", err)
	}
	defer file.Close()
	if header.Size > maxBytes {
		return nil, "", errors.New("uploaded file is too large")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("read upload: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, "", errors.New("uploaded file is too large")
	}
	if len(data) == 0 {
		return nil, "", nil
	}
	return data, uploadName(header.Filename), nil
}

func (a *App) handleResource(w http.ResponseWriter, r *http.Request, user User, sessionID, resourceID string) {
	resource, err := a.db.ResourceForOwner(r.Context(), user.ID, resourceID)
	if errors.Is(err, store.ErrNotFound) {
		writePlainError(w, http.StatusNotFound, "resource not found")
		return
	}
	if err != nil {
		a.renderError(w, http.StatusInternalServerError, err)
		return
	}
	if r.Method == http.MethodPost {
		cleanup, parseErr := prepareResourcePost(w, r, a.cfg.MaxContent)
		defer cleanup()
		if parseErr != nil {
			text, status := a.writeErrorText("save resource", parseErr)
			if isOversizeError(parseErr) {
				status = http.StatusRequestEntityTooLarge
				text = "content is too large"
			}
			if wantsUploadJSON(r) {
				a.writeAPI(w, status, map[string]string{"message": localizePageError(requestLanguage(r).Locale, text)})
				return
			}
			a.renderResourcePage(w, r, user, resource, text, status, nil, nil)
			return
		}
		if !a.checkCSRF(r, sessionID) {
			writePlainError(w, http.StatusForbidden, "invalid csrf token")
			return
		}
		if r.FormValue("action") == actionDelete {
			if _, err := a.db.TrashResource(r.Context(), user.ID, resourceID, time.Now().UTC()); err != nil {
				text, status := a.writeErrorText("delete resource", err)
				a.renderResourcePage(w, r, user, resource, text, status, nil, nil)
				return
			}
			http.Redirect(w, r, folderDashboardURL(strings.TrimSpace(r.FormValue("return_folder")), url.Values{"trashed": {"1"}}), http.StatusSeeOther)
			return
		}
		if r.FormValue("action") == actionKeep {
			if err := a.db.KeepQuickShare(r.Context(), user.ID, resourceID, time.Now().UTC()); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					writePlainError(w, http.StatusNotFound, "resource not found")
					return
				}
				text, status := a.writeErrorText("keep quick share", err)
				a.renderResourcePage(w, r, user, resource, text, status, nil, nil)
				return
			}
			http.Redirect(w, r, appendModalParam("/resources/"+resourceID+"?kept=1", modalModeFromRequest(r)), http.StatusSeeOther)
			return
		}
		// Deleting and keeping are all a quick share takes. The store refuses
		// the rest too; this keeps a stale form from reaching it.
		if resource.QuickShare() {
			a.renderResourcePage(w, r, user, resource, translate(requestLanguage(r).Locale, "quick_share_read_only"), http.StatusBadRequest, nil, nil)
			return
		}
		form, err := readResourceForm(r, a.cfg.MaxContent)
		if err != nil {
			a.renderResourcePage(w, r, user, resource, err.Error(), http.StatusBadRequest, nil, nil)
			return
		}
		content := form.Content
		if !form.ContentGiven {
			// A nil body tells the store to retain the current object.
			content = nil
		}
		base := versionNumber(r.FormValue("base_version"))
		var result store.SaveResult
		if form.UploadToken != "" {
			var ticket store.UploadTicket
			ticket, err = a.verifyUploadToken(form.UploadToken, uploadPurposeResourceSave, user.ID, resourceID)
			if err == nil {
				result, err = a.db.SaveResourceFromUpload(r.Context(), user.ID, resourceID, ticket, form.Name, form.Filename, uploadName(form.UploadFilename), form.ContentEncoding, base)
			}
		} else {
			var fallbackUploadID string
			fallbackUploadID, err = a.fallbackUploadID(form.FallbackUploadToken, uploadPurposeResourceSave, user.ID, resourceID)
			if err == nil {
				result, err = a.db.SaveResource(r.Context(), user.ID, resourceID, store.ResourceEdit{
					Name: form.Name, Filename: form.Filename, Content: content,
					ContentEncoding: form.ContentEncoding, BaseVersion: base,
					FallbackUploadID: fallbackUploadID,
				})
			}
		}
		if conflict := (*store.VersionConflict)(nil); errors.As(err, &conflict) {
			if wantsUploadJSON(r) {
				a.writeAPI(w, http.StatusConflict, map[string]string{"message": localizePageError(requestLanguage(r).Locale, conflict.Error())})
				return
			}
			// Nothing was written, and nothing is lost: the page comes back
			// with the submission in the editor, says what happened, and the
			// next save is made against the version that is current - which
			// is how "save anyway" works, with no flag of its own.
			pending := resource
			pending.Name, pending.Filename = form.Name, form.Filename
			pending.ContentEncoding = form.ContentEncoding
			a.renderResourcePage(w, r, user, pending, "", http.StatusConflict, content, func(data *pageData) {
				data.Conflict, data.ConflictBase = conflict, base
			})
			return
		}
		if err != nil {
			text, status := a.writeErrorText("update resource", err)
			if wantsUploadJSON(r) {
				a.writeAPI(w, status, map[string]string{"message": localizePageError(requestLanguage(r).Locale, text)})
				return
			}
			// The refused page comes back carrying the submission, not the
			// stored row: the fields as they were typed, and the body as it
			// was sent. Bytes that cannot go in a textarea are the one thing
			// that cannot come back, and the page says so instead of quietly
			// showing the old version in their place.
			pending := resource
			pending.Name, pending.Filename = form.Name, form.Filename
			pendingBody := content
			if pendingBody != nil {
				pending.ContentEncoding = form.ContentEncoding
				if _, ok := editableText(pendingBody, form.Filename, form.ContentEncoding); !ok {
					pendingBody = nil
					text += "（该内容无法在页面中保留，请重新选择文件）"
				}
			}
			a.renderResourcePage(w, r, user, pending, text, status, pendingBody, nil)
			return
		}
		// saved=0 is a save that changed only the name: the
		// content, and so the version, stayed where it was.
		values := url.Values{"saved": {"0"}}
		if result.NewVersion {
			values.Set("saved", strconv.Itoa(result.Version))
		}
		if result.Trimmed > 0 {
			values.Set("trimmed", strconv.Itoa(result.Trimmed))
		}
		location := appendModalParam("/resources/"+resourceID+"?"+values.Encode(), modalModeFromRequest(r))
		if wantsUploadJSON(r) {
			a.writeAPI(w, http.StatusOK, map[string]string{"location": location})
			return
		}
		http.Redirect(w, r, location, http.StatusSeeOther)
		return
	}
	if r.Method != http.MethodGet {
		writePlainError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	// A direct browser visit opens Finder. Modal requests and action redirects
	// carry their own query parameters and still need the resource template.
	if r.URL.RawQuery == "" && !wantsParts(r) && (wantsHTML(r) || r.Header.Get("Sec-Fetch-Dest") == "document") {
		a.handleDashboard(w, r, user, &resource)
		return
	}
	a.renderResourcePage(w, r, user, resource, r.URL.Query().Get("error"), http.StatusOK, nil, nil)
}

// writeErrorText is what the person whose request failed is told, and with
// which status. A refusal - about their own request: a bad field, a quota
// reached - is told in full. Anything else is the service failing, however it
// got here, and its text, which can name tables, hosts and object keys, goes
// to stderr behind one sentence. Nothing is shown merely because nobody
// marked it internal.
func (a *App) writeErrorText(what string, err error) (string, int) {
	if errors.Is(err, store.ErrNotAppendable) {
		return "此文件不支持可写分享。", http.StatusBadRequest
	}
	if store.IsRefusal(err) {
		return err.Error(), http.StatusBadRequest
	}
	fmt.Fprintf(os.Stderr, "%s: %v\n", what, err)
	return serviceFailure, http.StatusInternalServerError
}

// serviceFailure is what a failure of the service is called on a page.
const serviceFailure = "服务暂时无法完成该操作，请稍后重试。"

// pendingBody is the body the user just submitted, for a save that was
// refused: their work only exists in that request, so re-reading the stored
// object would quietly replace it with the version they were editing away
// from. nil means there is nothing pending and the stored object is the truth.
//
// adjust, when given, sets whatever else the page is to say before it renders.
func (a *App) renderResourcePage(w http.ResponseWriter, r *http.Request, user User, resource Resource, pageError string, status int, pendingBody []byte, adjust func(*pageData)) {
	now := time.Now().UTC()
	data := a.basePage(r, user)
	data.Error = pageError
	data.ModalMode = modalModeFromRequest(r)
	parts := wantsParts(r)
	edit := data.ModalMode == "edit"
	share := data.ModalMode == "share"
	detail := !edit && !share
	var err error
	if !parts && !share {
		if data.HasKeyring, err = a.db.HasKeyring(r.Context(), user.ID); err != nil {
			a.renderError(w, http.StatusInternalServerError, err)
			return
		}
	}
	data.keyringChecked = true
	// Only a visible seal switch needs the version metadata and link warning.
	canSeal := !parts && data.HasKeyring && !resource.QuickShare() && !resource.TakenDown
	if canSeal {
		data.HistoryJSON, data.HistoryCount, err = a.historyJSON(r, user.ID, resource.ID)
	} else if detail && !resource.QuickShare() {
		data.HistoryCount, err = a.db.HistoryCount(r.Context(), user.ID, resource.ID)
	}
	if err != nil {
		a.renderError(w, http.StatusInternalServerError, err)
		return
	}
	var shares, ended []Link
	if !edit {
		shares, ended, err = a.listShares(r.Context(), user.ID, resource.ID, now)
		resource.LiveShares = len(shares)
	} else if canSeal {
		resource.LiveShares, err = a.db.LiveShareCount(r.Context(), user.ID, resource.ID, now)
	}
	if err != nil {
		a.renderError(w, http.StatusInternalServerError, err)
		return
	}
	if share && !parts {
		data.AccessLogCount, _ = a.db.CountAccessByResource(r.Context(), user.ID, resource.ID)
	}
	if detail {
		if resource.FolderID != "" {
			data.CurrentFolderID = resource.FolderID
			data.FolderCrumbs, _ = a.db.FolderBreadcrumbs(r.Context(), user.ID, resource.FolderID)
		}
		tags, err := a.db.AccountTags(r.Context(), user.ID)
		if err != nil {
			a.renderError(w, http.StatusInternalServerError, err)
			return
		}
		data.Tags = tagSuggestions(tags, resource.Tags)
	}
	query := r.URL.Query()
	// The confirmations are read from the address the action redirected to,
	// and only believed while they are still true: a restore notice for
	// content that has since been saved over would be wrong.
	if restored := versionNumber(query.Get("restored")); restored > 0 && restored == resource.RestoredFrom {
		data.RestoredFrom = restored
		if resource.Version > 1 {
			if _, err := a.db.VersionForOwner(r.Context(), user.ID, resource.ID, resource.Version-1); err == nil {
				data.UndoVersion = resource.Version - 1
			}
		}
	}
	// A creation is believed while nothing has been saved over it, and a
	// numbered save while its version is still the current one.
	data.Created = query.Get("created") == "1" && resource.Version == 1
	if query.Has("saved") && data.RestoredFrom == 0 {
		if saved := versionNumber(query.Get("saved")); saved == 0 || saved == resource.Version {
			data.Saved, data.SavedVersion = true, saved
		}
	}
	data.Trimmed = versionNumber(query.Get("trimmed"))
	data.Kept = query.Get("kept") == "1" && !resource.QuickShare()
	data.Sealed = query.Get("sealed") == "1" && resource.Sealed()
	data.Unsealed = query.Get("unsealed") == "1" && !resource.Sealed()
	// Reconsider only old opaque rows with an explicitly textual name. A known
	// image whose filename happens to end in .txt must keep its handling.
	recoverOpaqueText := resource.ContentType == "application/octet-stream" && store.TextFilename(resource.Filename)
	needsText := !parts && !share
	// A legacy resource without a filename may need its detected type for link addresses.
	if (resource.Editable() || recoverOpaqueText) && (needsText || (!edit && resource.Filename == "")) {
		text := pendingBody
		if text == nil {
			var err error
			text, err = a.db.ReadContent(r.Context(), resource)
			if err != nil {
				a.renderError(w, http.StatusInternalServerError, err)
				return
			}
		}
		decoded, encodingName, decodeErr := store.DecodeText(text, resource.ContentEncoding)
		if decodeErr == nil {
			contentType, detectedEncoding := store.DetectContent(resource.Filename, text, encodingName)
			if store.TextLike(contentType) {
				resource.ContentType = contentType
				resource.ContentEncoding = detectedEncoding
				data.ContentText = decoded
				data.ContentEOL = store.DetectEOL(decoded)
			}
		} else {
			resource.ContentType = "application/octet-stream"
			resource.ContentEncoding = ""
		}
	}
	data.Resource = resource
	data.ContentEncoding = resource.ContentEncoding
	data.Shares = buildShareViews(data.BaseURL, resource, shares, now)
	data.EndedShares = buildShareViews(data.BaseURL, resource, ended, now)

	// The list is on the page, so the only thing left to open is one share's
	// terms. A stale id opens nothing rather than an empty dialog.
	if focusID := strings.TrimSpace(query.Get("share")); focusID != "" {
		for _, view := range data.Shares {
			if view.Link.ID == focusID && !view.Link.Unreadable {
				data.FocusShare = view
				data.ShareOpen = true
				break
			}
		}
	} else if detail && query.Get("delete") != "" {
		data.DeleteOpen = true
	}
	if adjust != nil {
		adjust(&data)
	}

	a.renderTemplate(w, r, status, "resource.html", data)
}

// Links that stopped working stay on the page for a week, the latest few, so
// the owner sees a revocation or an expiry land; older ones are in the access
// history.
const (
	endedShareWindow = 7 * 24 * time.Hour
	endedShareLimit  = 5
)

func (a *App) listShares(ctx context.Context, userID, resourceID string, now time.Time) (live, ended []Link, err error) {
	if live, err = a.db.ListShares(ctx, userID, resourceID, now); err != nil {
		return nil, nil, err
	}
	ended, err = a.db.ListEndedShares(ctx, userID, resourceID, now, now.Add(-endedShareWindow), endedShareLimit)
	return live, ended, err
}

func buildShareViews(base string, resource Resource, shares []Link, now time.Time) []linkView {
	views := make([]linkView, 0, len(shares))
	for _, share := range shares {
		ttlChoice, ttlCustom := shareTTLForm(share, now)
		address := ""
		if !share.Unreadable {
			address = base + shareAddress(share.Token, deliveryFilename(resource, resource.ContentType))
		}
		ended, endedAt := share.Ending(now)
		views = append(views, linkView{
			Link:      share,
			URL:       address,
			TTLChoice: ttlChoice,
			TTLCustom: ttlCustom,
			Ended:     ended,
			EndedAt:   endedAt,
		})
	}
	return views
}

// shareTTLForm maps the stored deadline back to the choices in the settings
// dialog: a stop on the lifetime scale when the terms were one, the custom
// box with what is left otherwise.
func shareTTLForm(link Link, now time.Time) (choice, custom string) {
	if link.ExpiresAt == nil {
		return "never", ""
	}
	// Counted from when the terms began, not from the link's creation: a link
	// whose terms were changed to 24 hours is a 24-hour link.
	if value, ok := lifetimeValue(link.ExpiresAt.Sub(link.TermsAt)); ok {
		return value, ""
	}
	return "custom", shareDurationInput(link.ExpiresAt.Sub(now))
}

// shareDurationInput writes what is left as something a person reads and can
// type back: days, hours, minutes, and seconds only under a minute - "5d12h44m",
// not "477827s". Rounded up, so re-applying it never shortens the link.
func shareDurationInput(duration time.Duration) string {
	if duration <= 0 {
		return ""
	}
	unit := time.Second
	if duration >= time.Minute {
		unit = time.Minute
	}
	if remainder := duration % unit; remainder != 0 {
		duration += unit - remainder
	}
	var text strings.Builder
	for _, part := range []struct {
		size time.Duration
		mark string
	}{{24 * time.Hour, "d"}, {time.Hour, "h"}, {time.Minute, "m"}, {time.Second, "s"}} {
		if count := duration / part.size; count > 0 {
			text.WriteString(strconv.FormatInt(int64(count), 10) + part.mark)
			duration -= count * part.size
		}
	}
	return text.String()
}

// handleRawPreview serves a resource's own bytes to its owner, so the editing
// page can show an image or play a sound without inlining megabytes of base64
// into the HTML. It is signed-in only and never renders as anything a browser
// would execute: the type comes from detection, which cannot produce one, and
// nosniff stops the browser second-guessing it.
func (a *App) handleRawPreview(w http.ResponseWriter, r *http.Request, user User, resourceID string) {
	if r.Method != http.MethodGet {
		writePlainError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	resource, err := a.db.ResourceForOwner(r.Context(), user.ID, resourceID)
	if errors.Is(err, store.ErrNotFound) {
		writePlainError(w, http.StatusNotFound, "resource not found")
		return
	}
	if err != nil {
		a.renderError(w, http.StatusInternalServerError, err)
		return
	}
	a.serveOwnedBytes(w, r,
		store.ContentTypeWithEncoding(resource.ContentType, resource.ContentEncoding),
		contentDisposition(deliveryFilename(resource, resource.ContentType)),
		resource.ContentSize,
		func() (io.ReadCloser, int64, error) { return a.db.OpenContent(r.Context(), resource) },
		func(start, end int64) (io.ReadCloser, int64, error) {
			return a.db.OpenContentRange(r.Context(), resource, start, end)
		})
}

// serveOwnedBytes sends stored bytes to their owner for a page to show, whole
// or as one byte range - a video cannot be sought without ranges, and Safari
// will not play one at all. The type comes from detection, which never
// produces anything a browser would execute, and nosniff and the sandbox keep
// it that way. XML is saved rather than shown, as it is from a share link.
func (a *App) serveOwnedBytes(w http.ResponseWriter, r *http.Request, contentType, disposition string, size int64,
	open func() (io.ReadCloser, int64, error), openRange func(start, end int64) (io.ReadCloser, int64, error)) {
	if xmlType(contentType) {
		disposition = strings.Replace(disposition, "inline;", "attachment;", 1)
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", disposition)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", deliveredPolicy(contentType))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Accept-Ranges", "bytes")
	requestedRange, err := parseByteRange(r.Header.Get("Range"), size)
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		writePlainError(w, http.StatusRequestedRangeNotSatisfiable, "requested range is not satisfiable")
		return
	}
	var body io.ReadCloser
	if requestedRange == nil {
		body, size, err = open()
	} else {
		var opened int64
		body, opened, err = openRange(requestedRange.start, requestedRange.end)
		if err == nil && opened != requestedRange.length() {
			_ = body.Close()
			err = fmt.Errorf("blob range length %d, want %d", opened, requestedRange.length())
		}
	}
	if err != nil {
		a.renderError(w, http.StatusInternalServerError, err)
		return
	}
	defer body.Close()
	status := http.StatusOK
	responseSize := size
	if requestedRange != nil {
		status = http.StatusPartialContent
		responseSize = requestedRange.length()
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", requestedRange.start, requestedRange.end, size))
	}
	if responseSize > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(responseSize, 10))
	}
	w.WriteHeader(status)
	allowTransfer(w, responseSize)
	_, _ = io.Copy(w, body)
}

func (a *App) handleShare(w http.ResponseWriter, r *http.Request, user User, sessionID, resourceID string) {
	if r.Method != http.MethodPost || !a.checkCSRF(r, sessionID) {
		writePlainError(w, http.StatusForbidden, "invalid request")
		return
	}
	// Every share action lands back on the resource, where the list is, and
	// shows the list, which now holds the result - or the reason it does not.
	// A refused change of terms is the exception: see refuseShareUpdate.
	modalMode := modalModeFromRequest(r)
	back := func(message string) {
		target := "/resources/" + resourceID
		vals := url.Values{}
		if modalMode != "" {
			vals.Set("modal", modalMode)
		}
		if message != "" {
			vals.Set("error", message)
		}
		if len(vals) > 0 {
			target += "?" + vals.Encode()
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
	}
	// The message travels in the address, so a failure of the service itself
	// is named by one sentence; what failed underneath goes to the log.
	refused := func(what string, err error) {
		text, _ := a.writeErrorText(what, err)
		back(text)
	}

	switch r.FormValue("action") {
	case "", "create":
		// A link to an encrypted resource arrives with the keys the browser
		// made for it, under the id they are bound to.
		if r.FormValue("link_id") != "" {
			if err := a.createSealedShare(r, user, resourceID); err != nil {
				refused("create sealed share", err)
				return
			}
			back("")
			return
		}
		// Pressing 分享 mints the link straight away: the dialog it opens is
		// meant to already hold something you can send.
		if _, err := a.db.CreateShareWithPermission(r.Context(), user.ID, resourceID, strings.TrimSpace(r.FormValue("name")), defaultShareTTL, defaultShareUses, r.PostFormValue("permission")); err != nil {
			refused("create share", err)
			return
		}
		back("")
	case "update":
		shareID := r.FormValue("share_id")
		ttl, err := shareTTL(r)
		if err != nil {
			a.refuseShareUpdate(w, r, user, resourceID, shareID, err.Error(), http.StatusBadRequest)
			return
		}
		maxUses, err := shareUses(r)
		if err != nil {
			a.refuseShareUpdate(w, r, user, resourceID, shareID, err.Error(), http.StatusBadRequest)
			return
		}
		if err := a.db.UpdateSharePermission(r.Context(), user.ID, resourceID, shareID, strings.TrimSpace(r.FormValue("name")), ttl, maxUses, r.PostFormValue("permission")); err != nil {
			text, status := a.writeErrorText("update share", err)
			a.refuseShareUpdate(w, r, user, resourceID, shareID, text, status)
			return
		}
		back("")
	case "rekey":
		// A link's keys made again in the browser: a code instead of the
		// key in its address, a new code, or a key again.
		if err := a.db.RekeySealedShare(r.Context(), user.ID, resourceID, r.FormValue("share_id"),
			base64Field(r, "sealed_key"), base64Field(r, "owner_key")); err != nil {
			refused("rekey share", err)
			return
		}
		back("")
	case "revoke":
		if err := a.db.RevokeLink(r.Context(), user.ID, resourceID, r.FormValue("share_id")); err != nil {
			refused("revoke share", err)
			return
		}
		back("")
	case "delete":
		if err := a.db.DeleteEndedLink(r.Context(), user.ID, resourceID, r.FormValue("share_id"), time.Now().UTC()); err != nil {
			refused("delete share", err)
			return
		}
		back("")
	case "revoke_all":
		if err := a.db.RevokeShares(r.Context(), user.ID, resourceID); err != nil {
			refused("revoke shares", err)
			return
		}
		back("")
	default:
		writePlainError(w, http.StatusBadRequest, "unknown share action")
	}
}

// refuseShareUpdate answers a refused change of terms with the dialog still
// open, holding what was typed and saying what was wrong with it. Redirecting
// would reopen the dialog with the stored terms and lose the entry that was
// being corrected. A share that has gone meanwhile has no dialog to reopen,
// and the message goes on the page instead.
func (a *App) refuseShareUpdate(w http.ResponseWriter, r *http.Request, user User, resourceID, shareID, message string, status int) {
	resource, err := a.db.ResourceForOwner(r.Context(), user.ID, resourceID)
	if errors.Is(err, store.ErrNotFound) {
		writePlainError(w, http.StatusNotFound, "resource not found")
		return
	}
	if err != nil {
		a.renderError(w, http.StatusInternalServerError, err)
		return
	}
	uses, usesErr := strconv.Atoi(strings.TrimSpace(r.FormValue("uses")))
	a.renderResourcePage(w, r, user, resource, message, status, nil, func(data *pageData) {
		for _, view := range data.Shares {
			if view.Link.ID != shareID || view.Link.Unreadable {
				continue
			}
			view.Link.Name = r.FormValue("name")
			if perm := r.PostFormValue("permission"); resource.ShareWritable() && (perm == "read" || perm == "append" || perm == "edit") {
				view.Link.Permission = perm
			}
			view.TTLChoice, view.TTLCustom = r.FormValue("ttl"), r.FormValue("ttl_custom")
			if usesErr == nil {
				view.Link.MaxUses = uses
			}
			data.FocusShare, data.ShareOpen, data.DeleteOpen = view, true, false
			return
		}
	})
}

// shareUses reads the use-count radios. A missing value means no limit, which
// is the widest option and so the only safe default for an unset group.
func shareUses(r *http.Request) (int, error) {
	choice := strings.TrimSpace(r.FormValue("uses"))
	if choice == "" {
		return 0, nil
	}
	parsed, err := strconv.Atoi(choice)
	if err != nil {
		return 0, errors.New("使用次数无法识别")
	}
	switch parsed {
	case 0, 1, 2, 10:
		return parsed, nil
	default:
		return 0, errors.New("使用次数无法识别")
	}
}

// shareTTL reads the dialog's preset radios, falling back to the custom box.
// A zero duration means the share never expires.
func shareTTL(r *http.Request) (time.Duration, error) {
	choice := r.FormValue("ttl")
	if choice == "never" {
		return 0, nil
	}
	if stop, ok := lifetimeChoice(choice); ok {
		return stop.Duration, nil
	}
	// A Go duration, as the stops used to be posted.
	if choice != "custom" {
		parsed, err := time.ParseDuration(choice)
		if err != nil || parsed <= 0 {
			return 0, errors.New("存活时长无法识别")
		}
		return parsed, nil
	}
	parsed, err := parseShareDuration(r.FormValue("ttl_custom"))
	if err != nil || parsed <= 0 {
		return 0, errors.New("自定义时长无法识别，单位 s / m / h / d，例如 90m")
	}
	return parsed, nil
}

// dayDuration takes a leading number of days off a duration. Go's
// time.ParseDuration stops at hours, but the presets already offer 7 days, so
// "30d" has to work - and so does "5d12h", which is how the box shows what is
// left of a link.
var dayDuration = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)d(.*)$`)

func parseShareDuration(value string) (time.Duration, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	match := dayDuration.FindStringSubmatch(value)
	if match == nil {
		return time.ParseDuration(value)
	}
	days, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return 0, err
	}
	total := time.Duration(days * float64(24*time.Hour))
	if match[2] != "" {
		rest, err := time.ParseDuration(match[2])
		if err != nil {
			return 0, err
		}
		total += rest
	}
	return total, nil
}
