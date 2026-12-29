package web

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"plainmote/internal/store"
)

// dashboardPath is where an account's own resources live now that the root is
// the page anyone can open.
const dashboardPath = "/resources/"

// batchHeader marks an incremental cursor-batch fetch from file-browser.js.
// Unlike X-PlainMote-Fragment (which replaces the whole directory view), a
// batch request queries only the next slice of resources and returns pure item
// markup to append into the active grid or list.
const batchHeader = "X-PlainMote-Batch"
const revisionHeader = "X-PlainMote-Revision"

const (
	// Table-view pagination defaults (used by Trash and Access Logs).
	defaultPageSize = 10
	// Finder browser streams directories in keyset-cursor batches instead of
	// numbered OFFSET pages, preventing item skips/duplicates during mutations.
	finderBatchSize = 60
	// Keep search URLs and LIKE patterns bounded without cutting a UTF-8 rune.
	maxQueryLength = 256
	pageWindow     = 7
)

// dashboardBatchLimit defaults to finderBatchSize and may be overridden in tests.
var dashboardBatchLimit = finderBatchSize

var pageSizes = []int{10, 20, 50}

func encodeResourceCursor(c *store.ResourceCursor) string {
	if c == nil || c.At.IsZero() || c.ID == "" {
		return ""
	}
	raw := fmt.Sprintf("%d.%s", c.At.UTC().UnixMicro(), c.ID)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeResourceCursor(token string) *store.ResourceCursor {
	token = strings.TrimSpace(token)
	if token == "" || len(token) > 128 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil
	}
	usStr, id, ok := strings.Cut(string(raw), ".")
	if !ok {
		return nil
	}
	us, err := strconv.ParseInt(usStr, 10, 64)
	if err != nil || us <= 0 {
		return nil
	}
	parsedID, err := uuid.Parse(id)
	if err != nil {
		return nil
	}
	return &store.ResourceCursor{
		At: time.UnixMicro(us).UTC(),
		ID: parsedID.String(),
	}
}

// handleDashboard lists the account's own resources. It sits under /resources/
// rather than at the root, because the root is the one page in this service
// that anyone is meant to be able to open.
func (a *App) handleDashboard(w http.ResponseWriter, r *http.Request, user User, openResource *Resource) {
	if r.Method != http.MethodGet {
		writePlainError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	query := r.URL.Query()
	search := strings.TrimSpace(query.Get("q"))
	search = truncateBytes(search, maxQueryLength)
	folderID := strings.TrimSpace(query.Get("folder"))
	var openResourceID string
	if openResource != nil {
		folderID = openResource.FolderID
		openResourceID = openResource.ID
	}
	parts := wantsParts(r)
	var revision string
	if !parts && r.Header.Get(batchHeader) == "" {
		// Check before reading the listing. A concurrent write may cause an
		// extra refresh, but cannot make an old listing look up to date.
		var err error
		revision, err = a.db.DashboardRevision(r.Context(), user.ID)
		if err != nil {
			if r.Context().Err() == nil {
				a.renderError(w, http.StatusInternalServerError, err)
			}
			return
		}
		w.Header().Add("Vary", revisionHeader)
		if r.Header.Get(revisionHeader) == revision {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	viewMode := a.resolveViewMode(w, r)
	after := decodeResourceCursor(query.Get("cursor"))

	filter := store.ResourceFilter{Query: search, Kind: query.Get("kind"), Tags: resourceTags(query["tag"])}
	if filter.Kind != store.KindResource && filter.Kind != store.KindQuickShare {
		filter.Kind = ""
	}

	browsingFolder := search == "" && len(filter.Tags) == 0 && filter.Kind != store.KindQuickShare
	if browsingFolder {
		filter.UseFolder = true
		filter.FolderID = folderID
	} else {
		folderID = ""
	}

	batchLimit := dashboardBatchLimit
	if batchLimit <= 0 {
		batchLimit = finderBatchSize
	}

	// Fast path for incremental cursor streaming: skip folder tree, tag sidebar,
	// breadcrumbs, and storage quota queries completely.
	if r.Header.Get(batchHeader) != "" {
		batch, err := a.db.ListResourcesCursor(r.Context(), user.ID, filter, batchLimit, after)
		if err != nil {
			if r.Context().Err() == nil {
				a.renderError(w, http.StatusInternalServerError, err)
			}
			return
		}
		nextURL := ""
		if batch.NextCursor != nil {
			nextURL = dashboardURL(filter, encodeResourceCursor(batch.NextCursor), viewMode)
		}
		a.renderTemplate(w, r, http.StatusOK, "dashboard.html#batch", pageData{
			CSRF:      csrfValue(r),
			Resources: batch.Resources,
			ViewMode:  viewMode,
			Pager: pager{
				Total:   batch.Total,
				NextURL: nextURL,
			},
		})
		return
	}

	// The sidebar, move dialog and top bar stay mounted during navigation.
	// A fragment only needs a tag lookup if its tag filter has gone empty.
	group, ctx := errgroup.WithContext(r.Context())
	var (
		allFolders, childFolders, crumbs []store.Folder
		batch                            store.ResourceBatch
		tags                             []store.Tag
		quota                            store.UserQuota
		hasKeyring                       bool
	)
	group.Go(func() (err error) {
		batch, err = a.db.ListResourcesCursor(ctx, user.ID, filter, batchLimit, after)
		if err == nil && parts && len(filter.Tags) > 0 && batch.Total == 0 {
			tags, err = a.db.AccountTags(ctx, user.ID)
		}
		return err
	})
	group.Go(func() (err error) {
		quota, err = a.db.QuotaForUser(ctx, user.ID, time.Now().UTC())
		return err
	})
	if browsingFolder && after == nil {
		group.Go(func() (err error) {
			childFolders, err = a.db.ListChildFolders(ctx, user.ID, folderID)
			return err
		})
	}
	if !parts {
		group.Go(func() (err error) {
			allFolders, err = a.db.ListAllFolders(ctx, user.ID)
			return err
		})
		group.Go(func() (err error) {
			tags, err = a.db.AccountTags(ctx, user.ID)
			return err
		})
		group.Go(func() error {
			hasKeyring = a.navigationKeyring(ctx, user.ID)
			return nil
		})
	} else if folderID != "" {
		group.Go(func() (err error) {
			crumbs, err = a.db.FolderBreadcrumbs(ctx, user.ID, folderID)
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return err
		})
	}
	if err := group.Wait(); err != nil {
		if r.Context().Err() == nil {
			a.renderError(w, http.StatusInternalServerError, err)
		}
		return
	}
	// An open tab or bookmark can still select a tag whose last resource
	// was trashed. Empty search results alone do not invalidate a tag.
	if len(filter.Tags) > 0 && (!parts || batch.Total == 0) {
		live := slices.DeleteFunc(filter.Tags, func(name string) bool {
			return !slices.ContainsFunc(tags, func(tag store.Tag) bool { return strings.EqualFold(tag.Name, name) })
		})
		if len(live) != len(filter.Tags) {
			query["tag"] = live
			query.Del("cursor")
			target := r.URL.Path
			if encoded := query.Encode(); encoded != "" {
				target += "?" + encoded
			}
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, target, http.StatusSeeOther)
			return
		}
	}
	if folderID != "" {
		if !parts {
			crumbs, _ = buildFolderBreadcrumbs(allFolders, folderID)
		}
		if len(crumbs) == 0 {
			http.Redirect(w, r, dashboardPath, http.StatusSeeOther)
			return
		}
	}

	// If a stale no-JS cursor landed past the end of a non-empty list, bounce
	// cleanly to the top of the current directory/filter.
	if after != nil && len(batch.Resources) == 0 && batch.Total > 0 {
		http.Redirect(w, r, dashboardURL(filter, "", ""), http.StatusSeeOther)
		return
	}

	nextURL := ""
	if batch.NextCursor != nil {
		nextURL = dashboardURL(filter, encodeResourceCursor(batch.NextCursor), viewMode)
	}
	clear := filter
	clear.Tags = nil
	p := pager{
		Query:          search,
		Kind:           filter.Kind,
		FolderID:       folderID,
		Tags:           filter.Tags,
		ClearTagsURL:   dashboardURL(clear, "", ""),
		SealedIndexURL: "/resources/sealed?" + url.Values{"kind": {filter.Kind}, "tag": filter.Tags}.Encode(),
		Total:          batch.Total,
		NextURL:        nextURL,
	}

	newResourceURL := "/resources/new"
	if folderID != "" {
		newResourceURL += "?folder=" + url.QueryEscape(folderID)
	}
	var chips []tagChip
	if !parts {
		chips = dashboardTags(tags, filter.Tags)
	}
	folderTrashed, _ := strconv.Atoi(query.Get("folder_trashed"))
	a.renderTemplate(w, r, http.StatusOK, "dashboard.html", pageData{
		User:            user,
		CSRF:            csrfValue(r),
		Active:          "resources",
		BaseURL:         a.baseURL(r),
		MaxContent:      a.cfg.MaxContent,
		SignedIn:        true,
		HasKeyring:      hasKeyring,
		keyringChecked:  true,
		Error:           strings.TrimSpace(query.Get("error")),
		Resources:       batch.Resources,
		Folders:         childFolders,
		FolderCrumbs:    crumbs,
		FolderOptions:   buildFolderOptions(allFolders),
		CurrentFolderID: folderID,
		ListRevision:    revision,
		OpenResourceID:  openResourceID,
		BrowsingFolder:  browsingFolder,
		ViewMode:        viewMode,
		IconViewURL:     dashboardURL(filter, "", viewIcon),
		ListViewURL:     dashboardURL(filter, "", viewList),
		NewResourceURL:  newResourceURL,
		Tags:            chips,
		Quota:           quota,
		Pager:           p,
		TrashDays:       int(store.TrashRetention / (24 * time.Hour)),
		Trashed:         query.Get("trashed") == "1",
		FolderDeleted:   query.Get("folder_deleted") == "1",
		FolderTrashed:   folderTrashed,
	})
}

// buildFolderBreadcrumbs derives the ancestor path from top-level down to
// folderID using the already-loaded folder list, avoiding an extra DB CTE query.
func buildFolderBreadcrumbs(all []store.Folder, folderID string) ([]store.Folder, bool) {
	if folderID == "" {
		return nil, true
	}
	byID := make(map[string]store.Folder, len(all))
	for _, f := range all {
		byID[f.ID] = f
	}
	cur, ok := byID[folderID]
	if !ok {
		return nil, false
	}
	var chain []store.Folder
	seen := make(map[string]struct{}, store.FolderMaxDepth+2)
	for len(chain) < store.FolderMaxDepth+2 {
		if _, dup := seen[cur.ID]; dup {
			break
		}
		seen[cur.ID] = struct{}{}
		chain = append(chain, cur)
		if cur.ParentID == "" {
			break
		}
		parent, ok := byID[cur.ParentID]
		if !ok {
			break
		}
		cur = parent
	}
	slices.Reverse(chain)
	return chain, true
}

func dashboardTags(tags []store.Tag, selectedTags []string) []tagChip {
	chips := make([]tagChip, 0, len(tags))
	for _, tag := range tags {
		chips = append(chips, tagChip{Name: tag.Name, Count: tag.Count, On: containsFold(selectedTags, tag.Name)})
	}
	return chips
}

func resourceTags(values []string) []string {
	var tags []string
	for _, value := range values {
		tag := truncateBytes(strings.TrimSpace(value), maxQueryLength)
		if tag != "" && !containsFold(tags, tag) {
			tags = append(tags, tag)
		}
	}
	return tags
}

// truncateBytes cuts a string to a byte budget without splitting a character
// in half, which a plain slice would do to any non-ASCII search term.
func truncateBytes(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

func normalizePageSize(value string) int {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return defaultPageSize
	}
	for _, allowed := range pageSizes {
		if parsed == allowed {
			return parsed
		}
	}
	return defaultPageSize
}

func lastPage(total, size int) int {
	if total <= 0 || size <= 0 {
		return 1
	}
	return (total + size - 1) / size
}

func dashboardURL(filter store.ResourceFilter, cursor, view string) string {
	values := url.Values{}
	if view != "" {
		values.Set("view", view)
	}
	if filter.UseFolder && filter.FolderID != "" {
		values.Set("folder", filter.FolderID)
	}
	if filter.Query != "" {
		values.Set("q", filter.Query)
	}
	if filter.Kind != "" {
		values.Set("kind", filter.Kind)
	}
	for _, tag := range filter.Tags {
		values.Add("tag", tag)
	}
	if cursor != "" {
		values.Set("cursor", cursor)
	}
	if len(values) == 0 {
		return dashboardPath
	}
	return dashboardPath + "?" + values.Encode()
}

func buildPager(page, size, total int, sizes []int, pageURL func(int) string) pager {
	last := lastPage(total, size)
	result := pager{Size: size, Sizes: sizes, Total: total}
	if total > 0 {
		result.From = (page-1)*size + 1
		result.To = page * size
		if result.To > total {
			result.To = total
		}
	}
	if page > 1 {
		result.PrevURL = pageURL(page - 1)
	}
	if page < last {
		result.NextURL = pageURL(page + 1)
	}

	first := 1
	if last > pageWindow {
		first = page - pageWindow/2
		if first < 1 {
			first = 1
		}
		if first+pageWindow-1 > last {
			first = last - pageWindow + 1
		}
	}
	for number := first; number <= last && number < first+pageWindow; number++ {
		result.Links = append(result.Links, pageLink{
			Num:     number,
			URL:     pageURL(number),
			Current: number == page,
		})
	}
	return result
}
