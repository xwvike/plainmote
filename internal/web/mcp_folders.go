package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

var folderRefSchema = map[string]any{
	"type":        "string",
	"description": "Folder UUID, slash path (e.g. /work/logs), or / for root.",
}

var targetFolderRefSchema = map[string]any{
	"type":        "string",
	"description": "Folder UUID or slash path (e.g. /work/logs).",
}

type mcpFolderItem struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	ParentID string `json:"parent_id,omitempty"`
	Path     string `json:"path"`
	Items    int    `json:"items"`
	Created  *bool  `json:"created,omitempty"`
}

type mcpFolderTree struct {
	rootID string
	byID   map[string]store.Folder
	paths  map[string]string
	all    []mcpFolderItem
}

func (a *App) mcpFolderTree(ctx context.Context, ownerID string, rootID string) (mcpFolderTree, error) {
	folders, err := a.db.ListFoldersWithCounts(ctx, ownerID)
	if err != nil {
		return mcpFolderTree{}, err
	}
	byID := make(map[string]store.Folder, len(folders))
	for _, f := range folders {
		byID[f.ID] = f
	}
	paths := make(map[string]string, len(folders))
	var pathOf func(string, int) string
	pathOf = func(id string, depth int) string {
		if id == "" || depth > store.FolderMaxDepth+2 {
			return ""
		}
		if cached, ok := paths[id]; ok {
			return cached
		}
		f, ok := byID[id]
		if !ok {
			return ""
		}
		parentPath := ""
		if f.ParentID != "" {
			if _, ok := byID[f.ParentID]; ok {
				parentPath = pathOf(f.ParentID, depth+1)
			}
		}
		p := parentPath + "/" + f.Name
		paths[id] = p
		return p
	}
	items := make([]mcpFolderItem, 0, len(folders))
	for _, f := range folders {
		parentID := f.ParentID
		if parentID != "" {
			if _, ok := byID[parentID]; !ok {
				parentID = ""
			}
		}
		items = append(items, mcpFolderItem{
			ID:       f.ID,
			Name:     f.Name,
			ParentID: parentID,
			Path:     pathOf(f.ID, 0),
			Items:    f.ItemCount,
		})
	}
	slices.SortFunc(items, func(x, y mcpFolderItem) int {
		if c := strings.Compare(strings.ToLower(x.Path), strings.ToLower(y.Path)); c != 0 {
			return c
		}
		return strings.Compare(x.Path, y.Path)
	})
	return mcpFolderTree{rootID: rootID, byID: byID, paths: paths, all: items}, nil
}

func (t mcpFolderTree) pathFor(folderID string) string {
	if folderID == "" {
		return ""
	}
	return t.paths[folderID]
}

func (t mcpFolderTree) itemFor(folderID string) mcpFolderItem {
	for _, item := range t.all {
		if item.ID == folderID {
			return item
		}
	}
	f := t.byID[folderID]
	parentID := f.ParentID
	if parentID != "" {
		if _, ok := t.byID[parentID]; !ok {
			parentID = ""
		}
	}
	return mcpFolderItem{ID: f.ID, Name: f.Name, ParentID: parentID, Path: t.paths[folderID], Items: f.ItemCount}
}

// resolve finds a folder by "/", UUID, dashboard URL, or slash path.
func (t mcpFolderTree) resolve(baseURL, ref string, allowRoot bool) (folderID, folderPath, problem string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", "invalid_arguments: folder cannot be empty (use / for root)."
	}
	if ref == "/" {
		if !allowRoot {
			return "", "", "invalid_arguments: folder cannot be the root directory /."
		}
		if t.rootID != "" {
			return t.rootID, t.paths[t.rootID], ""
		}
		return "", "/", ""
	}
	if parsed, err := url.Parse(ref); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" {
		base, _ := url.Parse(baseURL)
		if base == nil || !strings.EqualFold(parsed.Host, base.Host) || !strings.HasPrefix(parsed.Path, "/resources") {
			return "", "", fmt.Sprintf("not_found: no folder matches %q.", clipText(ref, 200))
		}
		qFolder := strings.TrimSpace(parsed.Query().Get("folder"))
		if qFolder == "" {
			return t.resolve(baseURL, "/", allowRoot)
		}
		ref = qFolder
	}
	if uuid.Validate(ref) == nil {
		id := strings.ToLower(ref)
		if _, ok := t.byID[id]; !ok {
			return "", "", fmt.Sprintf("not_found: no folder matches %q. Use list_folders to inspect folders.", id)
		}
		if !allowRoot && t.rootID != "" && id == t.rootID {
			return "", "", "invalid_arguments: cannot modify or delete the root folder of this grant."
		}
		return id, t.paths[id], ""
	}
	segments, bad := splitFolderPath(ref)
	if bad != "" {
		return "", "", bad
	}
	cur := t.rootID
	// For legacy folder-scoped grants, also accept paths that start with the grant root's own name.
	if cur != "" && len(segments) > 0 && strings.EqualFold(segments[0], t.byID[cur].Name) {
		segments = segments[1:]
		if len(segments) == 0 {
			if !allowRoot {
				return "", "", "invalid_arguments: cannot modify or delete the root folder of this grant."
			}
			return cur, t.paths[cur], ""
		}
	}
	for _, seg := range segments {
		found := ""
		for _, f := range t.byID {
			if f.ParentID == cur && strings.EqualFold(f.Name, seg) {
				found = f.ID
				break
			}
		}
		if found == "" {
			return "", "", fmt.Sprintf("not_found: no folder at %q. Use list_folders to inspect folders or create_folder to create it.", clipText(ref, 200))
		}
		cur = found
	}
	return cur, t.paths[cur], ""
}

func splitFolderPath(raw string) ([]string, string) {
	trimmed := strings.Trim(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return nil, ""
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) > store.FolderMaxDepth {
		return nil, fmt.Sprintf("invalid_arguments: folder path exceeds maximum depth of %d.", store.FolderMaxDepth)
	}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		seg := strings.TrimSpace(p)
		if seg == "" || seg == "." || seg == ".." || strings.ContainsRune(seg, '\\') {
			return nil, fmt.Sprintf("invalid_arguments: invalid folder path segment in %q.", clipText(raw, 200))
		}
		out = append(out, seg)
	}
	return out, ""
}

var mcpFolderReadTools = []*mcpTool{
	{
		Name:        "list_folders",
		Title:       "List folders",
		Description: "List the PlainMote (pmt) folder hierarchy with each folder's ID, slash path and direct item count. Pass parent (/ for top-level only, or a folder UUID/path) to list only direct children.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"parent": folderRefSchema,
			},
			"additionalProperties": false,
		},
		OutputSchema: mcpListFoldersOut,
		Annotations:  readOnlyTool,
		run:          (*App).mcpListFolders,
	},
}

var mcpFolderWriteTools = []*mcpTool{
	{
		Name:        "create_folder",
		Title:       "Create a folder",
		Description: "Create a PlainMote (pmt) folder or nested slash path (e.g. /work/specs) idempotently, returning the leaf folder and created=false if it already exists.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":   map[string]any{"type": "string", "description": "Folder name or nested slash path (e.g. specs or /work/specs)."},
				"parent": folderRefSchema,
			},
			"required":             []string{"path"},
			"additionalProperties": false,
		},
		OutputSchema: mcpFolderOut,
		Annotations:  map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false},
		run:          (*App).mcpCreateFolder,
	},
	{
		Name:        "update_folder",
		Title:       "Rename or move a folder",
		Description: "Rename a folder (name) and/or move it under another folder (parent, or / for root).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"folder": targetFolderRefSchema,
				"name":   map[string]any{"type": "string", "description": "New folder name (no slashes)."},
				"parent": folderRefSchema,
			},
			"required":             []string{"folder"},
			"additionalProperties": false,
		},
		OutputSchema: mcpFolderOut,
		Annotations:  mcpWriteAnnotations,
		run:          (*App).mcpUpdateFolder,
	},
	{
		Name:        "move_resource",
		Title:       "Move a resource to a folder",
		Description: "Move a resource into a folder or back to the root directory (/). Returns tags and the unencrypted file version. Links made under a legacy folder grant are revoked if the file leaves its scope.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"resource": resourceRefSchema,
				"folder":   folderRefSchema,
			},
			"required":             []string{"resource", "folder"},
			"additionalProperties": false,
		},
		OutputSchema: mcpMoveResourceOut,
		Annotations:  mcpWriteAnnotations,
		run:          (*App).mcpMoveResource,
	},
	{
		Name:        "delete_folder",
		Title:       "Delete a folder",
		Description: "Delete a folder (and subfolders) and move any unencrypted resources inside to the 30-day web trash, revoking their share links. Refused if any encrypted resource is inside. Only call when the user asks to delete it.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"folder": targetFolderRefSchema,
			},
			"required":             []string{"folder"},
			"additionalProperties": false,
		},
		OutputSchema: mcpDeleteFolderOut,
		Annotations:  map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false, "openWorldHint": false},
		run:          (*App).mcpDeleteFolder,
	},
}

func (a *App) mcpListFolders(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Parent *string `json:"parent"`
	}
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	tree, err := a.mcpFolderTree(x.r.Context(), x.user.ID, x.access.FolderID)
	if err != nil {
		return mcpOutcome{}, err
	}
	items := tree.all
	if in.Parent != nil && strings.TrimSpace(*in.Parent) != "" {
		raw := strings.TrimSpace(*in.Parent)
		parentID, _, problem := tree.resolve(a.baseURL(x.r), raw, true)
		if problem != "" {
			return mcpProblem("%s", problem)
		}
		filtered := make([]mcpFolderItem, 0, len(items))
		for _, item := range items {
			if item.ParentID == parentID {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	} else if x.access.FolderID != "" {
		filtered := make([]mcpFolderItem, 0, len(items))
		for _, item := range items {
			if item.ID != x.access.FolderID {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}
	return mcpOutcome{structured: map[string]any{"folders": items}}, nil
}

func (a *App) mcpCreateFolder(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Path   *string `json:"path"`
		Parent string  `json:"parent"`
	}
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	if in.Path == nil || strings.Trim(strings.TrimSpace(*in.Path), "/") == "" {
		return mcpProblem("invalid_arguments: path is required.")
	}
	segments, bad := splitFolderPath(*in.Path)
	if bad != "" {
		return mcpProblem("%s", bad)
	}
	ctx := x.r.Context()
	tree, err := a.mcpFolderTree(ctx, x.user.ID, x.access.FolderID)
	if err != nil {
		return mcpOutcome{}, err
	}
	parentID := x.access.FolderID
	if strings.TrimSpace(in.Parent) != "" {
		var problem string
		parentID, _, problem = tree.resolve(a.baseURL(x.r), in.Parent, true)
		if problem != "" {
			return mcpProblem("%s", problem)
		}
	} else if parentID != "" && strings.HasPrefix(strings.TrimSpace(*in.Path), "/") && len(segments) > 0 && strings.EqualFold(segments[0], tree.byID[parentID].Name) {
		segments = segments[1:]
		if len(segments) == 0 {
			created := false
			item := tree.itemFor(parentID)
			item.Created = &created
			return mcpOutcome{structured: item, text: []string{fmt.Sprintf("Folder %s (id %s) already exists.", item.Path, item.ID)}}, nil
		}
	}
	cur := parentID
	created := false
	var last store.Folder
	for _, seg := range segments {
		existing := ""
		for _, f := range tree.byID {
			if f.ParentID == cur && strings.EqualFold(f.Name, seg) {
				existing = f.ID
				last = f
				break
			}
		}
		if existing != "" {
			cur = existing
			created = false
			continue
		}
		f, err := a.db.CreateFolder(ctx, x.user.ID, cur, seg)
		if errors.Is(err, store.ErrNotFound) {
			return mcpProblem("not_found: parent folder no longer exists.")
		}
		if err != nil {
			return mcpStoreProblem(err)
		}
		tree.byID[f.ID] = f
		cur = f.ID
		last = f
		created = true
	}
	updatedTree, err := a.mcpFolderTree(ctx, x.user.ID, x.access.FolderID)
	if err != nil {
		return mcpOutcome{}, err
	}
	item := updatedTree.itemFor(last.ID)
	item.Created = &created
	msg := fmt.Sprintf("Created folder %s (id %s).", item.Path, last.ID)
	if !created {
		msg = fmt.Sprintf("Folder %s (id %s) already exists.", item.Path, last.ID)
	}
	return mcpOutcome{structured: item, text: []string{msg}}, nil
}

func (a *App) mcpUpdateFolder(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Folder string  `json:"folder"`
		Name   *string `json:"name"`
		Parent *string `json:"parent"`
	}
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	if in.Name == nil && in.Parent == nil {
		return mcpProblem("invalid_arguments: provide name, parent, or both.")
	}
	ctx := x.r.Context()
	tree, err := a.mcpFolderTree(ctx, x.user.ID, x.access.FolderID)
	if err != nil {
		return mcpOutcome{}, err
	}
	folderID, _, problem := tree.resolve(a.baseURL(x.r), in.Folder, false)
	if problem != "" {
		return mcpProblem("%s", problem)
	}
	if in.Parent != nil {
		targetParent, _, problem := tree.resolve(a.baseURL(x.r), *in.Parent, true)
		if problem != "" {
			return mcpProblem("%s", problem)
		}
		if in.Name != nil && targetParent != tree.byID[folderID].ParentID {
			// When both moving and renaming, rename after moving if the current parent already holds the new name.
			if err := a.db.MoveFolder(ctx, x.user.ID, folderID, targetParent); err != nil {
				if !store.IsRefusal(err) {
					if errors.Is(err, store.ErrNotFound) {
						return mcpProblem("not_found: folder no longer exists.")
					}
					return mcpOutcome{}, err
				}
				if _, rErr := a.db.RenameFolder(ctx, x.user.ID, folderID, *in.Name); rErr != nil {
					return mcpStoreProblem(rErr)
				}
				in.Name = nil
				if mErr := a.db.MoveFolder(ctx, x.user.ID, folderID, targetParent); mErr != nil {
					return mcpStoreProblem(mErr)
				}
			}
		} else if err := a.db.MoveFolder(ctx, x.user.ID, folderID, targetParent); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return mcpProblem("not_found: folder no longer exists.")
			}
			return mcpStoreProblem(err)
		}
	}
	if in.Name != nil {
		if _, err := a.db.RenameFolder(ctx, x.user.ID, folderID, *in.Name); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return mcpProblem("not_found: folder no longer exists.")
			}
			return mcpStoreProblem(err)
		}
	}
	updatedTree, err := a.mcpFolderTree(ctx, x.user.ID, x.access.FolderID)
	if err != nil {
		return mcpOutcome{}, err
	}
	item := updatedTree.itemFor(folderID)
	return mcpOutcome{structured: item, text: []string{fmt.Sprintf("Updated folder %s (id %s).", item.Path, item.ID)}}, nil
}

func (a *App) mcpMoveResource(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Resource string  `json:"resource"`
		Folder   *string `json:"folder"`
	}
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	if in.Folder == nil {
		return mcpProblem("invalid_arguments: folder is required (use / for root).")
	}
	resource, problem, err := a.mcpResolve(x, in.Resource)
	if err != nil || problem != "" {
		return mcpOutcome{problem: problem}, err
	}
	ctx := x.r.Context()
	tree, err := a.mcpFolderTree(ctx, x.user.ID, x.access.FolderID)
	if err != nil {
		return mcpOutcome{}, err
	}
	targetFolderID, targetPath, problem := tree.resolve(a.baseURL(x.r), *in.Folder, true)
	if problem != "" {
		return mcpProblem("%s", problem)
	}
	moved, err := a.db.MoveResourceSnapshot(ctx, x.user.ID, resource.ID, targetFolderID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return mcpProblem("not_found: %s or destination folder no longer exists.", mcpLabel(resource))
		}
		return mcpStoreProblem(err)
	}
	resource = moved
	name := resource.Name
	filename := resource.Filename
	if mcpEncrypted(resource) {
		name = mcpEncryptedName
		filename = ""
	}
	url := a.baseURL(x.r) + "/resources/" + resource.ID
	structured := map[string]any{
		"id":   resource.ID,
		"name": name,
		"url":  url,
	}
	structured["tags"] = append([]string{}, resource.Tags...)
	if !mcpEncrypted(resource) {
		structured["version"] = resource.Version
	}
	if filename != "" {
		structured["filename"] = filename
	}
	if targetFolderID != "" {
		structured["folder_id"] = targetFolderID
		structured["folder_path"] = targetPath
	}
	dest := "/"
	if targetPath != "" {
		dest = targetPath
	}
	return mcpOutcome{structured: structured, text: []string{fmt.Sprintf("Moved %s (id %s) to %s.", mcpLabel(resource), resource.ID, dest)}}, nil
}

func (a *App) mcpDeleteFolder(x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
	var in struct {
		Folder string `json:"folder"`
	}
	if problem := mcpArguments(args, &in); problem != "" {
		return mcpProblem("%s", problem)
	}
	ctx := x.r.Context()
	tree, err := a.mcpFolderTree(ctx, x.user.ID, x.access.FolderID)
	if err != nil {
		return mcpOutcome{}, err
	}
	folderID, folderPath, problem := tree.resolve(a.baseURL(x.r), in.Folder, false)
	if problem != "" {
		return mcpProblem("%s", problem)
	}
	f := tree.byID[folderID]
	now := time.Now().UTC()
	if !a.limits.mcpDeletes.allow(x.access.GrantID, now) {
		return mcpProblem("rate_limited: this app has deleted too many items in the last hour. Try again later, or delete on the web interface.")
	}
	trashed, revoked, err := a.db.TrashPlainFolder(ctx, x.user.ID, folderID, now)
	if errors.Is(err, store.ErrNotFound) {
		return mcpProblem("not_found: folder %s no longer exists.", folderPath)
	}
	if err != nil {
		return mcpStoreProblem(err)
	}
	structured := map[string]any{
		"id":                f.ID,
		"name":              f.Name,
		"path":              folderPath,
		"deleted":           true,
		"trashed_resources": trashed,
		"revoked_links":     revoked,
	}
	msg := fmt.Sprintf("Deleted folder %s (id %s).", folderPath, f.ID)
	if trashed > 0 {
		purgeAfter := now.Add(store.TrashRetention)
		structured["purge_after"] = purgeAfter
		msg = fmt.Sprintf("Deleted folder %s (id %s) and moved %d resource(s) to the trash (revoked %d active share link(s); recoverable on the web before %s).",
			folderPath, f.ID, trashed, revoked, purgeAfter.UTC().Format(time.RFC3339))
	}
	return mcpOutcome{structured: structured, text: []string{msg}}, nil
}
