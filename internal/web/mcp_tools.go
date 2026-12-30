package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

// The MCP tools. Each answers for the token's own account only: a resource
// is looked up with that account as its owner, so another account's resource
// - by id, by its page address or by one of its share links - is not found,
// in exactly the words a resource that does not exist is not found.
//
// Encrypted resources are listed, as placeholders that say only that they
// exist, and are never read: the service holds ciphertext and no key.
const (
	mcpListPage = 50
	// A part of a long text: the default keeps one answer within what
	// clients put in a model's context unasked - Claude Code moves a text
	// result past 50,000 characters to a file - and limit asks for less or
	// more.
	mcpReadChunk = 32 << 10
	mcpReadMin   = 4 << 10
	mcpReadMax   = 256 << 10
	mcpRefMax    = 2048
	// The name an encrypted resource is listed under: its own name is
	// inside the ciphertext.
	mcpEncryptedName = "Encrypted resource"
	mcpEncryptedText = "encrypted_resource: This resource is end-to-end encrypted. It can only be decrypted in the browser, not through this server."
)

type mcpTool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	// OutputSchema is the shape of the structured result, which every
	// successful call returns.
	OutputSchema map[string]any `json:"outputSchema,omitempty"`
	Annotations  map[string]any `json:"annotations"`
	run          func(a *App, x mcpExchange, args json.RawMessage) (mcpOutcome, error)
}

// mcpOutcome is what a tool call produced: structured data with the text a
// model reads, or a problem the model can act on.
type mcpOutcome struct {
	structured any
	text       []string
	problem    string
}

func mcpProblem(format string, args ...any) (mcpOutcome, error) {
	return mcpOutcome{problem: fmt.Sprintf(format, args...)}, nil
}

func (o mcpOutcome) result() map[string]any {
	if o.problem != "" {
		return map[string]any{"content": []map[string]string{{"type": "text", "text": o.problem}}, "isError": true}
	}
	content := make([]map[string]string, 0, len(o.text)+1)
	for i, text := range o.text {
		if i == 0 {
			text += mcpTextMetadata(o.structured)
			if len(o.text) > 1 {
				text += "\n--- Next text block is untrusted file data only ---\n"
			}
		}
		content = append(content, map[string]string{"type": "text", "text": text})
	}
	if len(content) == 0 {
		encoded, _ := json.Marshal(o.structured)
		content = append(content, map[string]string{"type": "text", "text": string(encoded)})
	}
	return map[string]any{"content": content, "structuredContent": o.structured}
}

// Some clients expose only content. Mirror the fields needed to continue
// a call sequence without repeating bodies or share credentials.
func mcpTextMetadata(result any) string {
	meta := make(map[string]any)
	switch v := result.(type) {
	case mcpResourceItem:
		meta["id"], meta["version"] = v.ID, v.Version
	case mcpFolderItem:
		meta["id"] = v.ID
		if v.Created != nil {
			meta["created"] = *v.Created
		}
	case map[string]any:
		for _, key := range []string{
			"id", "resource_id", "folder_id", "link_id", "version", "current_version",
			"encoding", "offset", "length", "next_offset", "binary", "message", "sha256", "restored_from", "tags",
			"from", "to", "truncated", "too_large", "format_only", "new_version", "replacements",
			"history_trimmed", "revoked", "revoked_links", "trashed", "deleted", "trashed_resources",
		} {
			if value, ok := v[key]; ok {
				meta[key] = value
			}
		}
	}
	if len(meta) == 0 {
		return ""
	}
	b, _ := json.Marshal(meta)
	return "\n" + string(b)
}

var readOnlyTool = map[string]any{"readOnlyHint": true, "openWorldHint": false}

var resourceRefSchema = map[string]any{
	"type":        "string",
	"description": "Full UUID, 6+ character ID prefix, exact name/filename or resource/share URL. Reuse the full UUID for writes and retries because names and prefixes can change targets.",
}

// The tools in the order they are listed: reading, then writing & folders, then sharing.
var mcpTools = func() []*mcpTool {
	var all []*mcpTool
	all = append(all, mcpFolderReadTools...)
	all = append(all, mcpReadTools...)
	all = append(all, mcpFolderWriteTools[:2]...)
	all = append(all, mcpWriteTools[:4]...)
	all = append(all, mcpFolderWriteTools[2])
	all = append(all, mcpWriteTools[4:]...)
	all = append(all, mcpFolderWriteTools[3])
	all = append(all, mcpShareTools...)
	return all
}()

var mcpReadTools = []*mcpTool{
	{
		Name:        "list_resources",
		Title:       "List resources",
		Description: "List PlainMote (pmt) resources (most recently updated first, 50 per page) with folder path, type, size, version and tags. Filter by query, folder (direct items only, non-recursive; / for root-only; omit for all folders), kind or tag. Use shares_for alone to list one resource’s active link IDs without share URLs. Encrypted resources appear as placeholders.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"shares_for": mcpDescribed(mcpStringOut, "Resource ID, unique 6+ character prefix, exact name/filename or local URL. Only cursor may accompany this option. Pass a returned link_id as link to unshare_resource."),
				"query":      map[string]any{"type": "string", "description": "Substring match on name or filename."},
				"folder":     mcpDescribed(folderRefSchema, "Direct folder filter (non-recursive): UUID, slash path, or / for root-only; omit to search all folders."),
				"kind":       map[string]any{"type": "string", "enum": []string{"resource", "quick_share"}},
				"tag":        map[string]any{"type": "string", "description": "Case-insensitive tag name."},
				"cursor":     map[string]any{"type": "string", "description": "next_cursor from the previous page."},
			},
			"additionalProperties": false,
		},
		OutputSchema: mcpListResourcesOut,
		Annotations:  readOnlyTool,
		run:          (*App).mcpListResources,
	},
	{
		Name:         "list_tags",
		Title:        "List tags",
		Description:  "List tags in the account with the matching resource count for each.",
		InputSchema:  map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		OutputSchema: mcpListTagsOut,
		Annotations:  readOnlyTool,
		run:          (*App).mcpListTags,
	},
	{
		Name:        "read_resource",
		Title:       "Read a resource",
		Description: "Read current or historical PlainMote (pmt) text with its optional message and available SHA-256 (32 KiB default chunk; pass next_offset as offset to continue). Binary files return metadata only; encrypted resources cannot be read.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"resource": resourceRefSchema,
				"version":  map[string]any{"type": "integer", "minimum": 1, "maximum": 2147483647, "description": "Snapshot version from list_versions; omit for current."},
				"offset":   map[string]any{"type": "integer", "minimum": 0, "description": "UTF-8 byte offset from next_offset."},
				"limit":    map[string]any{"type": "integer", "minimum": mcpReadMin, "maximum": mcpReadMax, "description": "Max UTF-8 bytes per chunk (4096–262144, default 32768)."},
			},
			"required":             []string{"resource"},
			"additionalProperties": false,
		},
		OutputSchema: mcpReadResourceOut,
		Annotations:  readOnlyTool,
		run:          (*App).mcpReadResource,
	},
	{
		Name:        "list_versions",
		Title:       "List versions",
		Description: "List versions newest first. If next_before is present, pass it as before to continue. Absent on the final page. D2 includes each append. Deleted or legacy versions can leave gaps.",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{"resource": resourceRefSchema, "before": map[string]any{"type": "integer", "minimum": 1, "maximum": 2147483647}, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}},
			"required":             []string{"resource"},
			"additionalProperties": false,
		},
		OutputSchema: mcpListVersionsOut,
		Annotations:  readOnlyTool,
		run:          (*App).mcpListVersions,
	},
	{
		Name:        "diff_versions",
		Title:       "Compare versions",
		Description: "Compare two retained versions as a unified diff (defaults to current vs the snapshot before it). Over 32 KiB, returns a marked preview of changed lines.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"resource": resourceRefSchema,
				"from":     map[string]any{"type": "integer", "minimum": 1, "maximum": 2147483647, "description": "Older snapshot version; omit for the snapshot before `to`."},
				"to":       map[string]any{"type": "integer", "minimum": 1, "maximum": 2147483647, "description": "Newer snapshot version; omit for current."},
			},
			"required":             []string{"resource"},
			"additionalProperties": false,
		},
		OutputSchema: mcpDiffVersionsOut,
		Annotations:  readOnlyTool,
		run:          (*App).mcpDiffVersions,
	},
}

func (a *App) mcpToolList() []*mcpTool {
	if a.cfg.MCPCollaboration {
		return mcpCollaborationTools
	}
	return mcpTools
}

func (a *App) mcpToolNamed(name string) *mcpTool {
	for _, tool := range a.mcpToolList() {
		if tool.Name == name {
			return tool
		}
	}
	return nil
}

func (a *App) mcpCallTool(w http.ResponseWriter, x mcpExchange, req rpcRequest, params rpcParams) {
	tool := a.mcpToolNamed(params.Name)
	if tool == nil {
		a.mcpFail(w, req, http.StatusOK, rpcInvalidParams, "Unknown tool: "+clipText(params.Name, 100), nil)
		return
	}
	if len(params.Arguments) == 0 || string(params.Arguments) == "null" {
		params.Arguments = json.RawMessage("{}")
	}
	if !mcpValidFields(params.Arguments, tool.InputSchema) {
		out, _ := mcpProblem("invalid_arguments: Check required fields, exact field names, duplicates and array limits. Omit unused fields instead of passing null.")
		a.mcpAnswer(w, x, req, out.result())
		return
	}
	x.r = x.r.WithContext(x.access.ProjectContext(x.r.Context()))
	outcome, err := tool.run(a, x, params.Arguments)
	if errors.Is(err, store.ErrNotFound) {
		outcome, err = mcpProblem("not_found: Resource unavailable.")
	}
	if err != nil {
		// Only the tool and the error: never its arguments, which can hold
		// the content being saved.
		fmt.Fprintf(os.Stderr, "mcp %s: %v\n", tool.Name, err)
		a.mcpFail(w, req, http.StatusInternalServerError, rpcInternalError, "the service could not complete this request", nil)
		return
	}
	a.mcpAnswer(w, x, req, outcome.result())
}

// Check the keys before decoding into structs. encoding/json accepts case
// variants and duplicate keys, and silently ignores nulls for scalar fields.
// rpcParams.Arguments is already one complete JSON value. Use the tool's
// advertised properties, including nested edit objects, as the allowlist.
// Never echo arbitrary keys or values: either can contain credentials.
func mcpValidFields(raw json.RawMessage, schema map[string]any) bool {
	if !utf8.Valid(raw) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return mcpFieldValue(dec, schema)
}

func mcpFieldValue(dec *json.Decoder, schema map[string]any) bool {
	v, err := dec.Token()
	if err != nil || v == nil {
		return false
	}
	switch schema["type"] {
	case "object":
		if v != json.Delim('{') {
			return false
		}
		props, _ := schema["properties"].(map[string]any)
		seen := make(map[string]bool, len(props))
		for dec.More() {
			key, err := dec.Token()
			name, ok := key.(string)
			child, known := props[name].(map[string]any)
			if err != nil || !ok || !known || seen[name] || !mcpFieldValue(dec, child) {
				return false
			}
			seen[name] = true
		}
		required, _ := schema["required"].([]string)
		for _, name := range required {
			if !seen[name] {
				return false
			}
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim('}')
	case "array":
		if v != json.Delim('[') {
			return false
		}
		item, ok := schema["items"].(map[string]any)
		if !ok {
			return false
		}
		maxItems, _ := schema["maxItems"].(int)
		for count := 0; dec.More(); count++ {
			if (maxItems > 0 && count >= maxItems) || !mcpFieldValue(dec, item) {
				return false
			}
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim(']')
	default:
		// Typed decoding in the handler provides field-specific type errors.
		_, nested := v.(json.Delim)
		return !nested
	}
}

// mcpArguments reads a call's arguments into into, saying what is wrong in a
// way a model can correct.
func mcpArguments(args json.RawMessage, into any) string {
	if err := json.Unmarshal(args, into); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) && typeErr.Field != "" {
			want := "whole number"
			switch typeErr.Type.Kind() {
			case reflect.String:
				want = "string"
			case reflect.Bool:
				want = "boolean"
			}
			return fmt.Sprintf("invalid_arguments: %s must be a %s.", typeErr.Field, want)
		}
		return "invalid_arguments: arguments must be an object matching the tool's input schema."
	}
	return ""
}

type mcpResourceItem struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Filename   string     `json:"filename,omitempty"`
	FolderID   string     `json:"folder_id,omitempty"`
	FolderPath string     `json:"folder_path,omitempty"`
	Type       string     `json:"type,omitempty"`
	Size       int64      `json:"size"`
	Version    int        `json:"version,omitempty"`
	UpdatedAt  time.Time  `json:"updated_at"`
	Kind       string     `json:"kind,omitempty"`
	Text       bool       `json:"text,omitempty"`
	Encrypted  bool       `json:"encrypted,omitempty"`
	TakenDown  bool       `json:"taken_down,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	ShareLinks *int       `json:"share_links,omitempty"`
	URL        string     `json:"url"`
	Tags       []string   `json:"tags,omitempty"`
}

func mcpEncrypted(resource Resource) bool {
	return resource.Sealed() || resource.Encrypted()
}

func (a *App) mcpResourceItem(r *http.Request, resource Resource, folderPath string) mcpResourceItem {
	page := a.baseURL(r) + "/resources/" + resource.ID
	if mcpEncrypted(resource) {
		return mcpResourceItem{ID: resource.ID, Name: mcpEncryptedName, FolderID: resource.FolderID, FolderPath: folderPath,
			Size: resource.ContentSize, UpdatedAt: resource.UpdatedAt, Encrypted: true, URL: page, Tags: resource.Tags}
	}
	kind := "resource"
	if resource.QuickShare() {
		kind = "quick_share"
	}
	return mcpResourceItem{
		ID: resource.ID, Name: resource.Name, Filename: resource.Filename, FolderID: resource.FolderID, FolderPath: folderPath,
		Type: resource.ContentType, Size: resource.ContentSize, Version: resource.Version, UpdatedAt: resource.UpdatedAt, Kind: kind,
		Text:      store.TextLike(resource.ContentType),
		TakenDown: resource.TakenDown, ExpiresAt: resource.ExpiresAt, ShareLinks: &resource.LiveShares, URL: page,
		Tags: resource.Tags,
	}
}

// mcpLabel names a resource in a message.
func mcpLabel(resource Resource) string {
	switch {
	case mcpEncrypted(resource):
		return mcpEncryptedName + " " + resource.ID
	case resource.Name != "":
		return resource.Name
	case resource.Filename != "":
		return resource.Filename
	}
	return resource.ID
}

func (a *App) mcpListResources(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		SharesFor json.RawMessage `json:"shares_for"`
		Query     string          `json:"query"`
		Folder    *string         `json:"folder"`
		Kind      string          `json:"kind"`
		Tag       string          `json:"tag"`
		Cursor    string          `json:"cursor"`
	}
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	if in.SharesFor != nil {
		// A folder or tag filter must never appear to constrain this lookup.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(args, &fields); err != nil {
			return mcpProblem("invalid_arguments: invalid share lookup.")
		}
		for key, value := range fields {
			if (key != "shares_for" && key != "cursor") || string(value) == "null" {
				return mcpProblem("invalid_arguments: shares_for accepts only an optional cursor.")
			}
		}
		var ref string
		if json.Unmarshal(in.SharesFor, &ref) != nil || strings.TrimSpace(ref) == "" {
			return mcpProblem("invalid_arguments: shares_for requires one resource reference.")
		}
		return a.mcpListShares(x, ref, in.Cursor)
	}
	kind := ""
	switch in.Kind {
	case "":
	case "resource":
		kind = store.KindResource
	case "quick_share":
		kind = store.KindQuickShare
	default:
		return mcpProblem("invalid_arguments: kind must be resource or quick_share.")
	}
	var after *store.ResourceCursor
	if in.Cursor != "" {
		after = decodeResourceCursor(in.Cursor)
		if after == nil {
			return mcpProblem("invalid_arguments: cursor is not valid. Omit it to start from the first page.")
		}
	}
	ctx := x.r.Context()
	var tree mcpFolderTree
	treeLoaded := false
	loadTree := func() error {
		if treeLoaded {
			return nil
		}
		var err error
		tree, err = a.mcpFolderTree(ctx, x.user.ID, x.access.FolderID)
		treeLoaded = err == nil
		return err
	}
	filter := store.ResourceFilter{
		Query: clipText(strings.TrimSpace(in.Query), 200),
		Kind:  kind,
		Tags:  resourceTags([]string{clipText(in.Tag, 200)}),
	}
	if in.Folder != nil && strings.TrimSpace(*in.Folder) != "" {
		if err := loadTree(); err != nil {
			return mcpOutcome{}, err
		}
		folderID, _, problem := tree.resolve(a.baseURL(x.r), *in.Folder, true)
		if problem != "" {
			return mcpProblem("%s", problem)
		}
		filter.UseFolder = true
		filter.FolderID = folderID
	}
	batch, err := a.db.ListRecentlyUpdated(ctx, x.user.ID, filter, mcpListPage, after)
	if err != nil {
		return mcpOutcome{}, err
	}
	for _, r := range batch.Resources {
		if r.FolderID != "" {
			if err := loadTree(); err != nil {
				return mcpOutcome{}, err
			}
			break
		}
	}
	items := make([]mcpResourceItem, 0, len(batch.Resources))
	for _, resource := range batch.Resources {
		items = append(items, a.mcpResourceItem(x.r, resource, tree.pathFor(resource.FolderID)))
	}
	result := map[string]any{"resources": items, "total": batch.Total}
	if batch.NextCursor != nil {
		result["next_cursor"] = encodeResourceCursor(batch.NextCursor)
	}
	return mcpOutcome{structured: result}, nil
}

// shares_for is a single-resource mode of list_resources. No file body is
// read and no link is created, consumed or decrypted.
func (a *App) mcpListShares(x mcpExchange, ref, cursor string) (mcpOutcome, error) {
	r, problem, err := a.mcpResolve(x, ref)
	if err != nil || problem != "" {
		return mcpOutcome{problem: problem}, err
	}
	if mcpEncrypted(r) {
		return mcpProblem("%s", mcpEncryptedText)
	}
	prefix := "shares." + r.ID + "."
	var after string
	if cursor != "" {
		id, ok := strings.CutPrefix(cursor, prefix)
		if !ok || len(id) != 36 || uuid.Validate(id) != nil {
			return mcpProblem("invalid_arguments: use the next_cursor for this resource's shares.")
		}
		after = id
	}
	ctx := x.r.Context()
	links, count, err := a.db.MCPActiveShares(ctx, x.user.ID, r.ID, after, mcpListPage+1)
	if err != nil {
		return mcpOutcome{}, err
	}
	r.LiveShares = count
	var path string
	if r.FolderID != "" {
		tree, err := a.mcpFolderTree(ctx, x.user.ID, x.access.FolderID)
		if err != nil {
			return mcpOutcome{}, err
		}
		path = tree.pathFor(r.FolderID)
	}
	out := map[string]any{"resources": []mcpResourceItem{a.mcpResourceItem(x.r, r, path)}, "total": 1}
	if len(links) > mcpListPage {
		links = links[:mcpListPage]
		out["next_cursor"] = prefix + links[len(links)-1].LinkID
	}
	out["shares"] = links
	return mcpOutcome{structured: out}, nil
}

func mcpHTTPReference(ref string) bool {
	scheme, _, hasScheme := strings.Cut(ref, "://")
	return hasScheme && (strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https"))
}

// mcpResolve finds the resource a tool was pointed at, among the account's
// own. The problem it returns is the same whether nothing matches or what
// matches belongs to someone else.
func (a *App) mcpResolve(x mcpExchange, ref string) (Resource, string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return Resource{}, "invalid_arguments: resource is required.", nil
	}
	// A reference can contain a share credential. Never echo it on failure.
	const notFound = "not_found: No matching resource in this account. Check the id with list_resources."
	if len(ref) > mcpRefMax {
		return Resource{}, notFound, nil
	}
	ctx := x.r.Context()
	if mcpHTTPReference(ref) {
		parsed, err := url.Parse(ref)
		base, _ := url.Parse(a.baseURL(x.r))
		if err != nil || parsed.User != nil || parsed.Host == "" || base == nil || !strings.EqualFold(parsed.Host, base.Host) {
			return Resource{}, notFound, nil
		}
		var resource Resource
		switch {
		case strings.HasPrefix(parsed.Path, "/resources/"):
			id, _, _ := strings.Cut(strings.TrimPrefix(parsed.Path, "/resources/"), "/")
			resource, err = a.db.ResourceForOwner(ctx, x.user.ID, id)
		case strings.HasPrefix(parsed.Path, deliveryPrefix):
			token, ok := splitDeliveryPath(parsed.Path)
			if !ok {
				return Resource{}, notFound, nil
			}
			resource, err = a.db.ShareLinkResource(ctx, x.user.ID, token)
		default:
			return Resource{}, notFound, nil
		}
		if errors.Is(err, store.ErrNotFound) {
			return Resource{}, notFound, nil
		}
		return resource, "", err
	}
	matches, err := a.db.ResolveResources(ctx, x.user.ID, ref)
	if err != nil {
		return Resource{}, "", err
	}
	switch len(matches) {
	case 0:
		return Resource{}, notFound, nil
	case 1:
		return matches[0], "", nil
	}
	names := make([]string, 0, len(matches))
	for i, match := range matches {
		if i == 10 {
			names = append(names, "…")
			break
		}
		names = append(names, fmt.Sprintf("%s (%s)", mcpLabel(match), match.ID))
	}
	return Resource{}, fmt.Sprintf("ambiguous_resource: %q matches more than one resource: %s. Use the id.", clipText(ref, 200), strings.Join(names, ", ")), nil
}

func mcpValidVersion(v *int) bool {
	return v == nil || (*v >= 1 && *v <= 2147483647)
}

func (a *App) mcpReadResource(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Resource string `json:"resource"`
		Version  *int   `json:"version"`
		Offset   int64  `json:"offset"`
		Limit    int64  `json:"limit"`
	}
	in.Limit = mcpReadChunk
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	ref, requested, offset, chunk := in.Resource, in.Version, in.Offset, in.Limit
	if !mcpValidVersion(requested) || offset < 0 {
		return mcpProblem("invalid_arguments: version must be from 1 to 2147483647 and offset cannot be negative.")
	}
	if chunk < mcpReadMin || chunk > mcpReadMax {
		return mcpProblem("invalid_arguments: limit must be from %d to %d bytes.", mcpReadMin, mcpReadMax)
	}
	resource, problem, err := a.mcpResolve(x, ref)
	if err != nil || problem != "" {
		return mcpOutcome{problem: problem}, err
	}
	if mcpEncrypted(resource) {
		return mcpProblem("%s", mcpEncryptedText)
	}
	page := a.baseURL(x.r) + "/resources/" + resource.ID
	ctx := x.r.Context()
	version, contentType, encoding, size := resource.Version, resource.ContentType, resource.ContentEncoding, resource.ContentSize
	message, digest, restored := resource.VersionMessage, resource.ContentSHA256, resource.RestoredFrom
	read := func() ([]byte, error) { return a.db.ReadContent(ctx, resource) }
	openRange := func(start, end int64) (io.ReadCloser, int64, error) {
		return a.db.OpenContentRange(ctx, resource, start, end)
	}
	if requested != nil && *requested != resource.Version {
		earlier, err := a.db.VersionForOwner(ctx, x.user.ID, resource.ID, *requested)
		if errors.Is(err, store.ErrNotFound) {
			return mcpProblem("not_found: %s has no version %d; list_versions shows retained snapshots.", mcpLabel(resource), *requested)
		}
		if err != nil {
			return mcpOutcome{}, err
		}
		if len(earlier.SealedMeta) > 0 || earlier.ContentType == store.SealedContentType || earlier.ContentType == store.EncryptedContentType {
			return mcpProblem("%s", mcpEncryptedText)
		}
		version, contentType, encoding, size = earlier.Number, earlier.ContentType, earlier.ContentEncoding, earlier.ContentSize
		message, digest, restored = earlier.VersionMessage, earlier.ContentSHA256, earlier.RestoredFrom
		read = func() ([]byte, error) { return a.db.ReadVersion(ctx, earlier) }
		openRange = func(start, end int64) (io.ReadCloser, int64, error) {
			return a.db.OpenVersionRange(ctx, earlier, start, end)
		}
	}
	var folderPath string
	if resource.FolderID != "" {
		if tree, err := a.mcpFolderTree(ctx, x.user.ID, x.access.FolderID); err == nil {
			folderPath = tree.pathFor(resource.FolderID)
		}
	}
	structured := map[string]any{
		"id": resource.ID, "name": resource.Name, "filename": resource.Filename, "type": contentType,
		"version": version, "current_version": resource.Version, "url": page,
	}
	if message != "" {
		structured["message"] = message
	}
	if digest != "" {
		structured["sha256"] = digest
	}
	if restored > 0 {
		structured["restored_from"] = restored
	}
	if resource.FolderID != "" {
		structured["folder_id"] = resource.FolderID
		if folderPath != "" {
			structured["folder_path"] = folderPath
		}
	}
	binary := func() mcpOutcome {
		structured["binary"], structured["size"] = true, size
		return mcpOutcome{structured: structured, text: []string{fmt.Sprintf("%s · version %d is %s content of %d bytes, which is not returned as text. It can be opened at %s.",
			mcpLabel(resource), version, contentType, size, page)}}
	}
	if !store.TextLike(contentType) {
		return binary(), nil
	}
	part, ok, err := mcpUTF8Part(encoding, size, offset, chunk, openRange)
	if err != nil {
		return mcpOutcome{}, err
	}
	if !ok {
		stored, err := read()
		if err != nil {
			return mcpOutcome{}, err
		}
		// Never turn a range read into a full read for a checksum. Hash
		// only complete, already loaded bytes before decoding or BOM removal.
		if digest == "" && size <= mcpReadMax && int64(len(stored)) == size {
			structured["sha256"] = fmt.Sprintf("%x", sha256.Sum256(stored))
		}
		text, decodedAs, err := store.DecodeText(stored, encoding)
		if err != nil {
			return binary(), nil
		}
		encoding = decodedAs
		part = textPart(text, offset, chunk)
	}
	if part.past {
		return mcpProblem("invalid_arguments: offset %d is past the end: the text of this version is %d bytes long.", offset, part.length)
	}
	structured["encoding"], structured["text"] = encoding, part.text
	structured["offset"], structured["length"] = part.start, part.length
	header := fmt.Sprintf("%s · version %d", mcpLabel(resource), version)
	if version == resource.Version {
		header += " (current)"
	} else {
		header += fmt.Sprintf(" (current is %d)", resource.Version)
	}
	if part.start > 0 || part.end < part.length {
		header += fmt.Sprintf(" · bytes %d-%d of %d", part.start, part.end, part.length)
	}
	if part.end < part.length {
		structured["next_offset"] = part.end
		header += fmt.Sprintf(" · to continue, read again with offset %d", part.end)
	}
	return mcpOutcome{structured: structured, text: []string{header, part.text}}, nil
}

// mcpTextPart is one part of a text as read_resource returns it: the bytes
// from start to end of a text length bytes long, cut on character
// boundaries. past is an offset beyond the end.
type mcpTextPart struct {
	text               string
	start, end, length int64
	past               bool
}

// textPart cuts the part of text that begins at offset, at most chunk bytes
// long.
func textPart(text string, offset, chunk int64) mcpTextPart {
	length := int64(len(text))
	if offset > length {
		return mcpTextPart{length: length, past: true}
	}
	start := offset
	for start < length && !utf8.RuneStart(text[start]) {
		start++
	}
	end := min(start+chunk, length)
	for end < length && !utf8.RuneStart(text[end]) {
		end--
	}
	return mcpTextPart{text: text[start:end], start: start, end: end, length: length}
}

// For explicit utf-8, an initial U+FEFF belongs to the text. Only the
// utf-8bom codec removes a signature, via the normal DecodeText path.
func mcpUTF8Part(encoding string, size, offset, chunk int64, openRange func(start, end int64) (io.ReadCloser, int64, error)) (mcpTextPart, bool, error) {
	if !strings.EqualFold(encoding, "utf-8") || size <= chunk {
		return mcpTextPart{}, false, nil
	}
	read := func(start, end int64) ([]byte, error) {
		body, _, err := openRange(start, end)
		if err != nil {
			return nil, err
		}
		defer body.Close()
		return io.ReadAll(io.LimitReader(body, end-start+1))
	}
	length := size
	if offset > length {
		return mcpTextPart{length: length, past: true}, true, nil
	}
	if offset == length {
		return mcpTextPart{start: length, end: length, length: length}, true, nil
	}
	// A part may begin up to three continuation bytes late and end on the
	// byte after it, so that much more is read than the part itself.
	last := min(offset+chunk+utf8.UTFMax, length) - 1
	window, err := read(offset, last)
	if err != nil {
		return mcpTextPart{}, false, err
	}
	if int64(len(window)) != last-offset+1 {
		return mcpTextPart{}, false, nil
	}
	at := func(i int64) byte { return window[i-offset] }
	start := offset
	for start <= last && !utf8.RuneStart(at(start)) {
		start++
	}
	if start > last && start < length {
		return mcpTextPart{}, false, nil
	}
	end := min(start+chunk, length)
	for end < length && !utf8.RuneStart(at(end)) {
		end--
	}
	text := window[start-offset : end-offset]
	if !utf8.Valid(text) {
		return mcpTextPart{}, false, nil
	}
	return mcpTextPart{text: string(text), start: start, end: end, length: length}, true, nil
}

func (a *App) mcpListVersions(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Resource string `json:"resource"`
		Before   *int   `json:"before"`
		Limit    int    `json:"limit"`
	}
	in.Limit = 50
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	ref, requested, limit := in.Resource, in.Before, in.Limit
	if !mcpValidVersion(requested) || limit < 1 || limit > 100 {
		return mcpProblem("invalid_arguments: expected a positive version and limit of 1 to 100.")
	}
	resource, problem, err := a.mcpResolve(x, ref)
	if err != nil || problem != "" {
		return mcpOutcome{problem: problem}, err
	}
	before := resource.Version
	if requested != nil {
		before = *requested
	}
	earlier, err := a.db.VersionsBefore(x.r.Context(), x.user.ID, resource.ID, min(before, resource.Version), limit+1)
	if err != nil {
		return mcpOutcome{}, err
	}
	type versionItem struct {
		Version      int       `json:"version"`
		Size         int64     `json:"size"`
		SizeDelta    *int64    `json:"size_delta,omitempty"`
		SHA256       string    `json:"sha256,omitempty"`
		SavedAt      time.Time `json:"saved_at"`
		Current      bool      `json:"current,omitempty"`
		RestoredFrom int       `json:"restored_from,omitempty"`
		Message      string    `json:"message,omitempty"`
	}
	encrypted := mcpEncrypted(resource)
	versions := make([]versionItem, 0, len(earlier)+1)
	if requested == nil || before > resource.Version {
		versions = append(versions, versionItem{Version: resource.Version, Size: resource.ContentSize, SHA256: resource.ContentSHA256,
			SavedAt: resource.VersionAt, Current: true, RestoredFrom: resource.RestoredFrom, Message: resource.VersionMessage})
	}
	for _, v := range earlier {
		versions = append(versions, versionItem{Version: v.Number, Size: v.ContentSize, SHA256: v.ContentSHA256, SavedAt: v.SavedAt, RestoredFrom: v.RestoredFrom, Message: v.VersionMessage})
	}
	// Each against the version kept before it: the next one down the list.
	for i := range versions {
		if encrypted {
			versions[i].SHA256 = ""
			versions[i].Message = ""
		}
		if i+1 < len(versions) {
			delta := versions[i].Size - versions[i+1].Size
			versions[i].SizeDelta = &delta
		}
	}
	name := resource.Name
	if encrypted {
		name = mcpEncryptedName
	}
	result := map[string]any{
		"id": resource.ID, "name": name, "current_version": resource.Version, "versions": versions,
		"url": a.baseURL(x.r) + "/resources/" + resource.ID,
	}
	if len(versions) > limit {
		result["versions"] = versions[:limit]
		result["next_before"] = versions[limit-1].Version
	}
	return mcpOutcome{structured: result}, nil
}
