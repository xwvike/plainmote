package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

// The tools that change or share resources. All tools are available under a
// single MCP authorization once approved on the consent page.
//
// A link is the one thing here that reaches past the account: anyone holding
// its address can open what it points at. So the tool says so in its
// description and annotations, which lead clients to ask before calling it;
// it refuses encrypted resources, whose key it does not have; it is limited
// per authorization; every link it makes carries the app's name, which the
// resource page shows beside it; and every one ends within mcpShareMax. An app
// can be talked into a call by what it reads, and a link that never ends
// would keep handing out every later save to whoever got it. A link without
// an end is made on the resource's page.
const (
	mcpNameMaxRunes  = 200
	mcpShareDefault  = 7 * 24 * time.Hour
	mcpShareMax      = 30 * 24 * time.Hour
	mcpShareMaxUses  = 1_000_000
	mcpShareNameRune = 100
)

var mcpMessageSchema = map[string]any{"type": "string", "maxLength": 200, "description": "Optional single-line change summary for the new version. Never include secrets."}

var mcpWriteAnnotations = map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false, "openWorldHint": false}

var mcpWriteTools = []*mcpTool{
	{
		Name:        "create_resource",
		Title:       "Create a resource",
		Description: "Create a private text resource in PlainMote (pmt), in the root directory or a specified folder.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"content":  map[string]any{"type": "string", "minLength": 1, "description": "Nonempty text content."},
				"filename": map[string]any{"type": "string", "description": "Filename (e.g. nginx.conf)."},
				"name":     map[string]any{"type": "string", "description": "Display name; defaults to filename."},
				"folder":   folderRefSchema,
				"tags":     mcpTagsSchema("Initial tags."),
			},
			"required":             []string{"content"},
			"additionalProperties": false,
		},
		OutputSchema: mcpResourceOut,
		Annotations:  mcpWriteAnnotations,
		run:          (*App).mcpCreateResource,
	},
	{
		Name:        "update_resource",
		Title:       "Save a new version",
		Description: "Replace the entire text of a resource (requires base_version; snapshots the previous version). Exact retries matching text and metadata are idempotent no-ops. Preserves encoding and line endings.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"resource":     resourceRefSchema,
				"message":      mcpMessageSchema,
				"base_version": map[string]any{"type": "integer", "minimum": 1, "description": "Current version read from read_resource."},
				"content":      map[string]any{"type": "string", "minLength": 1, "description": "Complete nonempty new text."},
				"name":         map[string]any{"type": "string", "description": "New display name; omit to keep."},
				"filename":     map[string]any{"type": "string", "description": "New filename; omit to keep."},
			},
			"required":             []string{"resource", "base_version", "content"},
			"additionalProperties": false,
		},
		OutputSchema: mcpSaveOut,
		Annotations:  mcpWriteAnnotations,
		run:          (*App).mcpUpdateResource,
	},
	{
		Name:        "edit_resource",
		Title:       "Edit a resource",
		Description: "Apply ordered substring replacements to a text resource (requires current base_version; snapshots the previous version). Each old_text must match uniquely unless replace_all is true. Preserves encoding and line endings.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"resource":     resourceRefSchema,
				"message":      mcpMessageSchema,
				"base_version": map[string]any{"type": "integer", "minimum": 1, "description": "Current version read from read_resource."},
				"edits": map[string]any{
					"type": "array", "minItems": 1, "maxItems": mcpEditMax,
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"old_text":    map[string]any{"type": "string", "description": "Exact substring to replace."},
							"new_text":    map[string]any{"type": "string", "description": "Replacement text (empty to delete)."},
							"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences instead of requiring one."},
						},
						"required":             []string{"old_text", "new_text"},
						"additionalProperties": false,
					},
				},
			},
			"required":             []string{"resource", "base_version", "edits"},
			"additionalProperties": false,
		},
		OutputSchema: mcpSaveOut,
		Annotations:  mcpWriteAnnotations,
		run:          (*App).mcpEditResource,
	},
	{
		Name:        "restore_version",
		Title:       "Restore a text version",
		Description: "Restore a retained text version as a new current version without sending its contents. Keeps history and records the source. Existing links serve the restored text.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"resource":     resourceRefSchema,
				"version":      map[string]any{"type": "integer", "minimum": 1, "description": "Earlier version from list_versions."},
				"base_version": map[string]any{"type": "integer", "minimum": 2, "description": "Expected current version."},
			},
			"required":             []string{"resource", "version", "base_version"},
			"additionalProperties": false,
		},
		OutputSchema: mcpRestoreOut,
		Annotations:  map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false},
		run:          (*App).mcpRestoreVersion,
	},
	{
		Name:        "tag_resource",
		Title:       "Tag a resource",
		Description: "Atomically remove and/or add tags (up to 24 chars each, case-insensitive) without changing content or version.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"resource": resourceRefSchema,
				"add":      mcpTagsSchema("Tags to add."),
				"remove":   mcpTagsSchema("Tags to remove."),
			},
			"required":             []string{"resource"},
			"additionalProperties": false,
		},
		OutputSchema: mcpTagResourceOut,
		Annotations:  map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false},
		run:          (*App).mcpTagResource,
	},
	{
		Name:        "delete_resource",
		Title:       "Move a resource to the trash",
		Description: "Move an unencrypted resource or quick share to the 30-day web trash and revoke its share links. Only call when the user asks to delete it.",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{"resource": resourceRefSchema},
			"required":             []string{"resource"},
			"additionalProperties": false,
		},
		OutputSchema: mcpDeleteResourceOut,
		Annotations:  map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false, "openWorldHint": false},
		run:          (*App).mcpDeleteResource,
	},
}

func mcpTagsSchema(description string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": description}
}

var mcpShareTools = []*mcpTool{
	{
		Name:        "share_resource",
		Title:       "Create a share link",
		Description: "Create a public read-only share link for an unencrypted resource (default 7d, max 30d). Anyone with the URL can read it; only call when the user asks.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"resource":   resourceRefSchema,
				"name":       map[string]any{"type": "string", "description": "Optional note shown in the share list."},
				"expires_in": map[string]any{"type": "string", "description": "Duration up to 30d (e.g. 1h, 24h, 7d; default 7d)."},
				"max_uses":   map[string]any{"type": "integer", "minimum": 0, "description": "Use limit (0 = unlimited)."},
			},
			"required":             []string{"resource"},
			"additionalProperties": false,
		},
		OutputSchema: mcpShareResourceOut,
		Annotations:  map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false, "openWorldHint": true},
		run:          (*App).mcpShareResource,
	},
	{
		Name:        "unshare_resource",
		Title:       "Revoke share links",
		Description: "Revoke one share link (by link_id or URL) or all active share links of a resource only when link is omitted. Repeating a revocation returns revoked: 0.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"resource": resourceRefSchema,
				"link":     map[string]any{"type": "string", "minLength": 1, "description": "Specific link_id from list_resources(shares_for) or share URL; omit to revoke all."},
			},
			"required":             []string{"resource"},
			"additionalProperties": false,
		},
		OutputSchema: mcpUnshareResourceOut,
		Annotations:  map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": true, "openWorldHint": false},
		run:          (*App).mcpUnshareResource,
	},
}

// mcpStoreProblem turns what the store refused into words a model can act
// on. Anything else is the service failing, and is returned as an error.
func mcpStoreProblem(err error) (mcpOutcome, error) {
	if errors.Is(err, store.ErrQuotaExceeded) {
		return mcpProblem("content_too_large: %s", localizePageError("en", err.Error()))
	}
	if store.IsRefusal(err) {
		msg := localizePageError("en", err.Error())
		lower := strings.ToLower(msg)
		switch {
		case strings.Contains(lower, "encrypted"):
			return mcpProblem("encrypted_resource: %s", msg)
		case strings.Contains(lower, "already exists") || strings.Contains(lower, "into itself") || strings.Contains(lower, "subfolders") || strings.Contains(lower, "limit reached") || strings.Contains(lower, "nested"):
			return mcpProblem("conflict: %s", msg)
		case strings.Contains(lower, "too large") || strings.Contains(lower, "must not exceed") || strings.Contains(lower, "storage full"):
			return mcpProblem("content_too_large: %s", msg)
		case strings.Contains(lower, "quick share"):
			return mcpProblem("read_only_resource: %s", msg)
		default:
			return mcpProblem("invalid_arguments: %s", msg)
		}
	}
	return mcpOutcome{}, err
}

func (a *App) mcpCreateResource(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Content  *string  `json:"content"`
		Filename string   `json:"filename"`
		Name     string   `json:"name"`
		Folder   *string  `json:"folder"`
		Tags     []string `json:"tags"`
	}
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	if in.Content == nil {
		return mcpProblem("invalid_arguments: content is required.")
	}
	if problem := a.mcpTextProblem(*in.Content, in.Name); problem != "" {
		return mcpProblem("%s", problem)
	}
	if err := checkTags(in.Tags); err != nil {
		return mcpStoreProblem(err)
	}
	ctx := x.r.Context()
	targetFolderID := x.access.FolderID
	folderPath := ""
	if in.Folder != nil && strings.TrimSpace(*in.Folder) != "" {
		tree, err := a.mcpFolderTree(ctx, x.user.ID, x.access.FolderID)
		if err != nil {
			return mcpOutcome{}, err
		}
		var problem string
		targetFolderID, folderPath, problem = tree.resolve(a.baseURL(x.r), *in.Folder, true)
		if problem != "" {
			return mcpProblem("%s", problem)
		}
		if folderPath == "/" {
			folderPath = ""
		}
	} else if targetFolderID != "" {
		if tree, err := a.mcpFolderTree(ctx, x.user.ID, x.access.FolderID); err == nil {
			folderPath = tree.pathFor(targetFolderID)
		}
	}
	resource, err := a.db.CreateResourceWithFallbackUploadInFolder(ctx, x.user.ID, targetFolderID, "", in.Name, in.Filename, []byte(*in.Content), "")
	if err != nil {
		return mcpStoreProblem(err)
	}
	if len(in.Tags) > 0 {
		if resource.Tags, err = a.db.SetResourceTags(ctx, x.user.ID, resource.ID, in.Tags); err != nil {
			return mcpStoreProblem(err)
		}
	}
	item := a.mcpResourceItem(x.r, resource, folderPath)
	return mcpOutcome{structured: item, text: []string{fmt.Sprintf("Created %s (id %s) as version 1. It is private; its page is %s.",
		mcpLabel(resource), resource.ID, item.URL)}}, nil
}

// mcpTextProblem checks text sent to be kept: its size, and a name a list can
// show.
func (a *App) mcpTextProblem(content, name string) string {
	if int64(len(content)) > a.cfg.MaxContent {
		return fmt.Sprintf("content_too_large: The content is %d bytes; a resource can hold at most %d.", len(content), a.cfg.MaxContent)
	}
	if utf8.RuneCountInString(name) > mcpNameMaxRunes {
		return fmt.Sprintf("invalid_arguments: name can be at most %d characters.", mcpNameMaxRunes)
	}
	return ""
}

func (a *App) mcpUpdateResource(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Resource    string  `json:"resource"`
		Message     string  `json:"message"`
		BaseVersion int     `json:"base_version"`
		Content     *string `json:"content"`
		Name        *string `json:"name"`
		Filename    *string `json:"filename"`
	}
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	if in.BaseVersion < 1 {
		return mcpProblem("invalid_arguments: base_version is required: the version the new text was made from, as read_resource gave it.")
	}
	if in.Content == nil {
		return mcpProblem("invalid_arguments: content is required: the whole new text.")
	}
	resource, problem, err := a.mcpResolve(x, in.Resource)
	if err != nil || problem != "" {
		return mcpOutcome{problem: problem}, err
	}
	name, filename := resource.Name, resource.Filename
	if in.Name != nil {
		name = *in.Name
	}
	if in.Filename != nil {
		filename = *in.Filename
	}
	if problem := mcpUnwritable(resource); problem != "" {
		return mcpProblem("%s", problem)
	}
	// The new text is written the way the file is: in its encoding, with its
	// line endings, as the editor on the resource page does.
	eol := store.EOLLF
	if stored, err := a.db.ReadContent(x.r.Context(), resource); err == nil {
		if text, _, err := store.DecodeText(stored, resource.ContentEncoding); err == nil {
			eol = store.DetectEOL(text)
		}
	}
	return a.mcpSaveText(x, resource, name, filename, *in.Content, eol, in.BaseVersion, in.Message)
}

func (a *App) mcpRestoreVersion(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Resource    string `json:"resource"`
		Version     int    `json:"version"`
		BaseVersion int    `json:"base_version"`
	}
	// Never silently ignore a caller's extra conditions or a dry-run flag.
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return mcpProblem("invalid_arguments: Expected only resource, version and base_version.")
	}
	if in.Version < 1 || in.Version >= in.BaseVersion || in.BaseVersion > 2147483647 {
		return mcpProblem("invalid_arguments: version must be a retained version earlier than base_version. Use list_versions for both numbers.")
	}
	r, problem, err := a.mcpResolve(x, in.Resource)
	if err != nil || problem != "" {
		return mcpOutcome{problem: problem}, err
	}
	if problem := mcpUnwritable(r); problem != "" {
		return mcpProblem("%s", problem)
	}
	result, err := a.db.RestoreTextVersion(x.r.Context(), x.user.ID, r.ID, in.Version, in.BaseVersion, a.cfg.MaxContent)
	var conflict *store.VersionConflict
	switch {
	case errors.As(err, &conflict):
		return mcpProblem("version_conflict: Nothing was restored. Review the current version (%d) with list_versions before retrying.", conflict.Current)
	case errors.Is(err, store.ErrNotFound):
		return mcpProblem("not_found: The resource or version is unavailable. Check list_versions.")
	case errors.Is(err, store.ErrRestoreTextOnly):
		return mcpProblem("read_only_resource: Only unencrypted text versions can be restored here.")
	case errors.Is(err, store.ErrRestoreTooLarge):
		return mcpProblem("content_too_large: The version exceeds the current file size limit.")
	case err != nil:
		return mcpStoreProblem(err)
	}
	return mcpOutcome{structured: map[string]any{
		"id": r.ID, "version": result.Version, "restored_from": in.Version,
		"new_version": result.NewVersion, "url": a.baseURL(x.r) + "/resources/" + r.ID,
	}}, nil
}

// mcpEditMax bounds the replacements one call makes.
const mcpEditMax = 100

func (a *App) mcpEditResource(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Resource    string `json:"resource"`
		Message     string `json:"message"`
		BaseVersion int    `json:"base_version"`
		Edits       []struct {
			Old        *string `json:"old_text"`
			New        *string `json:"new_text"`
			ReplaceAll bool    `json:"replace_all"`
		} `json:"edits"`
	}
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	if in.BaseVersion < 1 {
		return mcpProblem("invalid_arguments: base_version is required: the version the edits were made against, as read_resource gave it.")
	}
	if len(in.Edits) == 0 || len(in.Edits) > mcpEditMax {
		return mcpProblem("invalid_arguments: edits must hold from 1 to %d replacements.", mcpEditMax)
	}
	resource, problem, err := a.mcpResolve(x, in.Resource)
	if err != nil || problem != "" {
		return mcpOutcome{problem: problem}, err
	}
	if problem := mcpUnwritable(resource); problem != "" {
		return mcpProblem("%s", problem)
	}
	if resource.Version != in.BaseVersion {
		return mcpConflict(resource, in.BaseVersion, resource.Version)
	}
	stored, err := a.db.ReadContent(x.r.Context(), resource)
	if err != nil {
		return mcpOutcome{}, err
	}
	text, _, err := store.DecodeText(stored, resource.ContentEncoding)
	if err != nil {
		return mcpProblem("read_only_resource: %s is not readable as text, so it cannot be edited here.", mcpLabel(resource))
	}
	// Matching is on line breaks as LF, whatever the file uses, and the file
	// gets its own back when it is written.
	eol := store.DetectEOL(text)
	text = store.ApplyEOL(text, store.EOLLF)
	replaced := 0
	for i, edit := range in.Edits {
		if edit.Old == nil || edit.New == nil {
			return mcpProblem("invalid_arguments: edit %d needs old_text and new_text.", i+1)
		}
		old, replacement := store.ApplyEOL(*edit.Old, store.EOLLF), store.ApplyEOL(*edit.New, store.EOLLF)
		if old == "" {
			return mcpProblem("invalid_arguments: edit %d has an empty old_text. To write the whole text, use update_resource.", i+1)
		}
		switch count := strings.Count(text, old); {
		case count == 0:
			return mcpProblem("edit_mismatch: Nothing was saved: the old_text of edit %d is not in version %d of %s%s. "+
				"Copy it exactly as read_resource gave it, spaces and line breaks included.", i+1, resource.Version, mcpLabel(resource), mcpAfterEarlier(i))
		case count > 1 && !edit.ReplaceAll:
			return mcpProblem("edit_mismatch: Nothing was saved: the old_text of edit %d appears %d times in %s%s. "+
				"Include more of the text around it to pick one, or set replace_all to change every one.", i+1, count, mcpLabel(resource), mcpAfterEarlier(i))
		default:
			replacements := int64(1)
			if edit.ReplaceAll {
				replacements = int64(count)
			}
			if delta := int64(len(replacement)) - int64(len(old)); delta > 0 {
				room := a.cfg.MaxContent - int64(len(text))
				if room < 0 || replacements > room/delta {
					return mcpProblem("content_too_large: Nothing was saved: edit %d would make %s larger than the %d-byte limit.", i+1, mcpLabel(resource), a.cfg.MaxContent)
				}
			}
			if edit.ReplaceAll {
				text = strings.ReplaceAll(text, old, replacement)
				replaced += count
			} else {
				text = strings.Replace(text, old, replacement, 1)
				replaced++
			}
		}
	}
	outcome, err := a.mcpSaveText(x, resource, resource.Name, resource.Filename, text, eol, in.BaseVersion, in.Message)
	if structured, ok := outcome.structured.(map[string]any); ok {
		structured["replacements"] = replaced
	}
	return outcome, err
}

func mcpAfterEarlier(edit int) string {
	if edit == 0 {
		return ""
	}
	return " as the edits before it left it"
}

// mcpUnwritable says why a resource's text cannot be replaced here, if it
// cannot.
func mcpUnwritable(resource Resource) string {
	switch {
	case mcpEncrypted(resource):
		return mcpEncryptedText
	case resource.QuickShare():
		return fmt.Sprintf("read_only_resource: %s is a quick share, which is read only until it is kept as a resource on its page.", mcpLabel(resource))
	case !store.TextLike(resource.ContentType):
		return fmt.Sprintf("read_only_resource: %s holds %s content, which cannot be replaced with text here.", mcpLabel(resource), resource.ContentType)
	}
	return ""
}

func mcpConflict(resource Resource, base, current int) (mcpOutcome, error) {
	return mcpProblem("version_conflict: Nothing was saved: %s has been saved since version %d and is now at version %d. "+
		"Read it again with read_resource, make the change to that text, and save with base_version %d.",
		mcpLabel(resource), base, current, current)
}

// mcpSaveText saves text as a resource's next version, in its encoding and
// with the line endings eol names, unless it was saved since base.
func (a *App) mcpSaveText(x mcpExchange, resource Resource, name, filename, text, eol string, base int, note string) (mcpOutcome, error) {
	note, err := store.NormalizeVersionMessage(note)
	if err != nil {
		return mcpStoreProblem(err)
	}
	if problem := a.mcpTextProblem(text, name); problem != "" {
		return mcpProblem("%s", problem)
	}
	encoded, encoding, err := store.EncodeText(store.ApplyEOL(text, eol), resource.ContentEncoding)
	if err != nil {
		return mcpStoreProblem(err)
	}
	if int64(len(encoded)) > a.cfg.MaxContent {
		return mcpProblem("content_too_large: The encoded content is %d bytes; a resource can hold at most %d.", len(encoded), a.cfg.MaxContent)
	}
	result, err := a.db.SaveResource(x.r.Context(), x.user.ID, resource.ID, store.ResourceEdit{
		Name: name, Filename: filename, Content: encoded, ContentEncoding: encoding, BaseVersion: base, VersionMessage: note,
	})
	if conflict := (*store.VersionConflict)(nil); errors.As(err, &conflict) {
		return mcpConflict(resource, base, conflict.Current)
	}
	if errors.Is(err, store.ErrNotFound) {
		return mcpProblem("not_found: %s no longer exists.", mcpLabel(resource))
	}
	if err != nil {
		return mcpStoreProblem(err)
	}
	// Match the store's normalization on both saves and idempotent retries.
	previousFilename := resource.Filename
	resource.Name, resource.Filename = strings.TrimSpace(name), strings.TrimSpace(filename)
	if resource.Name == "" {
		resource.Name = resource.Filename
	}
	structured := map[string]any{
		"id": resource.ID, "name": resource.Name, "filename": resource.Filename, "version": result.Version, "new_version": result.NewVersion,
		"url": a.baseURL(x.r) + "/resources/" + resource.ID,
	}
	message := fmt.Sprintf("Saved %s as version %d.", mcpLabel(resource), result.Version)
	if !result.NewVersion {
		message = fmt.Sprintf("The text is what %s already holds; it stays at version %d.", mcpLabel(resource), result.Version)
	}
	if resource.Filename != previousFilename && resource.Filename != resource.Name {
		if resource.Filename == "" {
			message += " The filename was cleared."
		} else {
			message += fmt.Sprintf(" The saved filename is %q.", resource.Filename)
		}
	}
	if result.Trimmed > 0 {
		structured["history_trimmed"] = result.Trimmed
		message += fmt.Sprintf(" To make room, the %d oldest earlier versions were removed from the account's history.", result.Trimmed)
	}
	return mcpOutcome{structured: structured, text: []string{message}}, nil
}

func (a *App) mcpShareResource(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Resource  string `json:"resource"`
		Name      string `json:"name"`
		ExpiresIn string `json:"expires_in"`
		MaxUses   int    `json:"max_uses"`
	}
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	ttl := mcpShareDefault
	switch value := strings.ToLower(strings.TrimSpace(in.ExpiresIn)); value {
	case "":
	case "never":
		return mcpProblem("invalid_arguments: A link made by an app lasts at most 30 days. A link that never expires can only be made by the owner, on the resource's page.")
	default:
		parsed, err := parseShareDuration(value)
		if err != nil || parsed <= 0 || parsed > mcpShareMax {
			return mcpProblem("invalid_arguments: expires_in must be a duration such as 1h, 24h or 7d, at most 30d.")
		}
		ttl = parsed
	}
	if in.MaxUses < 0 || in.MaxUses > mcpShareMaxUses {
		return mcpProblem("invalid_arguments: max_uses must be 0 for no limit, or a number of uses up to %d.", mcpShareMaxUses)
	}
	if utf8.RuneCountInString(in.Name) > mcpShareNameRune {
		return mcpProblem("invalid_arguments: name can be at most %d characters.", mcpShareNameRune)
	}
	resource, problem, err := a.mcpResolve(x, in.Resource)
	if err != nil || problem != "" {
		return mcpOutcome{problem: problem}, err
	}
	if mcpEncrypted(resource) {
		return mcpProblem("encrypted_resource: This resource is end-to-end encrypted. A link to it can only be made in the browser, which holds its key.")
	}
	if !a.limits.mcpShares.allow(x.access.GrantID, time.Now().UTC()) {
		return mcpProblem("rate_limited: This app has made too many share links in the last hour. Try again later, or make the link on the resource's page.")
	}
	link, err := a.db.CreateAppShare(x.r.Context(), x.user.ID, resource.ID, strings.TrimSpace(in.Name), ttl, in.MaxUses, x.access.ClientName)
	if errors.Is(err, store.ErrNotFound) {
		return mcpProblem("not_found: %s no longer exists.", mcpLabel(resource))
	}
	if err != nil {
		return mcpStoreProblem(err)
	}
	address := a.baseURL(x.r) + shareAddress(link.Token, deliveryFilename(resource, resource.ContentType))
	structured := map[string]any{"link_id": link.ID, "url": address, "resource_id": resource.ID, "max_uses": link.MaxUses}
	terms := "until it is revoked"
	if link.ExpiresAt != nil {
		structured["expires_at"] = link.ExpiresAt
		terms = "until " + link.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if link.MaxUses > 0 {
		terms += fmt.Sprintf(", at most %d times", link.MaxUses)
	}
	return mcpOutcome{structured: structured, text: []string{fmt.Sprintf(
		"Anyone with this address can open %s %s: %s\nIt can be revoked with unshare_resource (link_id %s) or on the resource's page.",
		mcpLabel(resource), terms, address, link.ID)}}, nil
}

func (a *App) mcpUnshareResource(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var fields map[string]json.RawMessage
	if problem := mcpArguments(args, &fields); problem != "" {
		return mcpProblem("%s", problem)
	}
	for key := range fields {
		if key != "resource" && key != "link" {
			return mcpProblem("invalid_arguments: Expected resource and optional link.")
		}
	}
	var ref string
	if json.Unmarshal(fields["resource"], &ref) != nil || strings.TrimSpace(ref) == "" {
		return mcpProblem("invalid_arguments: resource is required.")
	}
	var target *string
	if raw, present := fields["link"]; present {
		var link string
		if json.Unmarshal(raw, &link) != nil || strings.TrimSpace(link) == "" {
			return mcpProblem("invalid_arguments: link must be a nonempty link ID or URL.")
		}
		link = strings.TrimSpace(link)
		if id, err := uuid.Parse(link); err == nil {
			link = id.String()
		} else {
			parsed, err := url.Parse(link)
			base, _ := url.Parse(a.baseURL(x.r))
			if err != nil || base == nil || parsed.Scheme != base.Scheme || !strings.EqualFold(parsed.Host, base.Host) || parsed.User != nil {
				return mcpProblem("not_found: No matching share link.")
			}
			token, ok := splitDeliveryPath(parsed.Path)
			if !ok {
				return mcpProblem("not_found: No matching share link.")
			}
			link = token
		}
		target = &link
	}
	resource, problem, err := a.mcpResolve(x, ref)
	if err != nil || problem != "" {
		return mcpOutcome{problem: problem}, err
	}
	id, count, err := a.db.RevokeMCPLinks(x.r.Context(), x.user.ID, resource.ID, target)
	if errors.Is(err, store.ErrNotFound) {
		return mcpProblem("not_found: No matching share link.")
	}
	if err != nil {
		return mcpOutcome{}, err
	}
	out := map[string]any{"resource_id": resource.ID, "revoked": count}
	if id != "" {
		out["link_id"] = id
	}
	return mcpOutcome{structured: out, text: []string{fmt.Sprintf("Newly revoked links for %s: %d.", mcpLabel(resource), count)}}, nil
}

func (a *App) mcpDeleteResource(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Resource string `json:"resource"`
	}
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	resource, problem, err := a.mcpResolve(x, in.Resource)
	if err != nil || problem != "" {
		return mcpOutcome{problem: problem}, err
	}
	if mcpEncrypted(resource) {
		return mcpProblem("encrypted_resource: This resource is end-to-end encrypted. It can only be deleted by its owner in the browser, not through this server.")
	}
	now := time.Now().UTC()
	if !a.limits.mcpDeletes.allow(x.access.GrantID, now) {
		return mcpProblem("rate_limited: This app has moved too many resources to the trash in the last hour. Try again later, or delete resources on the web interface.")
	}
	revoked, err := a.db.TrashPlainResource(x.r.Context(), x.user.ID, resource.ID, now)
	if errors.Is(err, store.ErrNotFound) {
		return mcpProblem("not_found: %s no longer exists.", mcpLabel(resource))
	}
	if err != nil {
		return mcpStoreProblem(err)
	}
	purgeAfter := now.Add(store.TrashRetention)
	if resource.ExpiresAt != nil && resource.ExpiresAt.Before(purgeAfter) {
		purgeAfter = *resource.ExpiresAt
	}
	structured := map[string]any{
		"id":            resource.ID,
		"name":          mcpLabel(resource),
		"trashed":       true,
		"revoked_links": revoked,
		"purge_after":   purgeAfter,
	}
	if resource.Filename != "" {
		structured["filename"] = resource.Filename
	}
	message := fmt.Sprintf("Moved %s (id %s) to the trash", mcpLabel(resource), resource.ID)
	if revoked == 1 {
		message += " and revoked 1 active share link"
	} else if revoked > 1 {
		message += fmt.Sprintf(" and revoked %d active share links", revoked)
	}
	message += fmt.Sprintf(". The owner can restore or permanently delete it in the web trash (%s/account/trash) before %s; MCP cannot access the trash.",
		a.baseURL(x.r), purgeAfter.UTC().Format(time.RFC3339))
	return mcpOutcome{structured: structured, text: []string{message}}, nil
}
