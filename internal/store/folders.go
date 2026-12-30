package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	FolderMaxDepth      = 10
	FolderNameMaxRunes  = 80
	FolderMaxPerAccount = 500
)

func validateFolderName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", refusal("文件夹名称不能为空")
	}
	if !utf8.ValidString(name) {
		return "", refusal("文件夹名称必须是有效的 UTF-8 文本")
	}
	if utf8.RuneCountInString(name) > FolderNameMaxRunes {
		return "", refusalf("文件夹名称最长 %d 个字符", FolderNameMaxRunes)
	}
	if name == "." || name == ".." {
		return "", refusal("文件夹名称不能是 . 或 ..")
	}
	for _, r := range name {
		switch {
		case r == '/' || r == '\\':
			return "", refusal("文件夹名称不能包含路径分隔符")
		case unicode.IsControl(r):
			return "", refusal("文件夹名称不能包含控制字符")
		case unicode.Is(unicode.Bidi_Control, r):
			return "", refusal("文件夹名称不能包含文字方向控制符")
		}
	}
	return name, nil
}

func checkFolderInProjectTx(ctx context.Context, q storeQuerier, ownerID, folderID string) error {
	a := project(ctx)
	if a.FolderID == "" {
		return nil
	}
	if folderID == "" || !validUUIDs(folderID) {
		return ErrNotFound
	}
	var ok bool
	return translateNotFound(q.QueryRow(ctx, `SELECT true FROM project_folders($1, $2) p(id) WHERE p.id = $3::uuid`, ownerID, a.FolderID, folderID).Scan(&ok))
}

func checkDestinationFolder(ctx context.Context, tx pgx.Tx, ownerID, folderID string) error {
	if folderID == "" {
		if project(ctx).FolderID != "" {
			return ErrNotFound
		}
		return nil
	}
	if !validUUIDs(folderID) {
		return ErrNotFound
	}
	if err := checkFolderInProjectTx(ctx, tx, ownerID, folderID); err != nil {
		return err
	}
	var id string
	return translateNotFound(tx.QueryRow(ctx, `SELECT id FROM folders WHERE id = $1 AND owner_id = $2`, folderID, ownerID).Scan(&id))
}

// folderDepthTx returns the 1-based depth of folderID (1 = top-level folder),
// or ErrNotFound if folderID does not exist under ownerID.
func folderDepthTx(ctx context.Context, q storeQuerier, ownerID, folderID string) (int, error) {
	var depth int
	err := q.QueryRow(ctx, `
WITH RECURSIVE chain AS (
  SELECT id, parent_id, 1 AS depth
  FROM folders
  WHERE id = $1 AND owner_id = $2
  UNION ALL
  SELECT f.id, f.parent_id, c.depth + 1
  FROM folders f
  JOIN chain c ON f.id = c.parent_id
  WHERE f.owner_id = $2 AND c.depth < $3
)
SELECT MAX(depth) FROM chain
`, folderID, ownerID, FolderMaxDepth+2).Scan(&depth)
	if err != nil {
		return 0, translateNotFound(err)
	}
	if depth == 0 {
		return 0, ErrNotFound
	}
	return depth, nil
}

// All tree writers, including web-only renames, serialize on the owner
// before checking scope or looking up individual path components.
func lockFolderTree(ctx context.Context, tx pgx.Tx, ownerID string) error {
	var locked string
	return translateNotFound(tx.QueryRow(ctx, "SELECT id FROM users WHERE id = $1 FOR UPDATE", ownerID).Scan(&locked))
}

// CreateFolder creates a folder under parentID (or at the root when parentID is
// empty). Folder names are unique case-insensitively among siblings.
func (d *Store) CreateFolder(ctx context.Context, ownerID, parentID, rawName string) (Folder, error) {
	folder, _, err := d.createFolders(ctx, ownerID, parentID, []string{rawName}, false)
	return folder, err
}

// EnsureFolderPath serializes path lookup and creation with other changes to
// this owner's tree. A failed suffix rolls back every new ancestor.
func (d *Store) EnsureFolderPath(ctx context.Context, ownerID, parentID string, segments []string) (Folder, bool, error) {
	return d.createFolders(ctx, ownerID, parentID, segments, true)
}

func (d *Store) createFolders(ctx context.Context, ownerID, parentID string, segments []string, reuse bool) (Folder, bool, error) {
	if !validUUIDs(ownerID) || ownerID == AnonymousUserID || (parentID != "" && !validUUIDs(parentID)) {
		return Folder{}, false, ErrNotFound
	}
	if len(segments) == 0 || len(segments) > FolderMaxDepth {
		return Folder{}, false, refusalf("目录层级最多嵌套 %d 层", FolderMaxDepth)
	}
	names := make([]string, len(segments))
	for i, raw := range segments {
		name, err := validateFolderName(raw)
		if err != nil {
			return Folder{}, false, err
		}
		names[i] = name
	}
	var folder Folder
	var created bool
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		if err := lockFolderTree(ctx, tx, ownerID); err != nil {
			return err
		}
		if err := checkProjectTx(ctx, tx, ownerID, ""); err != nil {
			return err
		}
		if err := checkDestinationFolder(ctx, tx, ownerID, parentID); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM folders WHERE owner_id = $1`, ownerID).Scan(&count); err != nil {
			return fmt.Errorf("count folders: %w: %w", ErrInternal, err)
		}
		if parentID != "" {
			depth, err := folderDepthTx(ctx, tx, ownerID, parentID)
			if err != nil {
				return err
			}
			if depth+len(names) > FolderMaxDepth {
				return refusalf("目录层级最多嵌套 %d 层", FolderMaxDepth)
			}
		}
		now := time.Now().UTC()
		for _, name := range names {
			if reuse && !created {
				err := tx.QueryRow(ctx, `
SELECT id, owner_id, COALESCE(parent_id::text, ''), name, created_at, updated_at FROM folders
WHERE owner_id = $1 AND parent_id IS NOT DISTINCT FROM NULLIF($2, '')::uuid AND lower(name) = lower($3)
`, ownerID, parentID, name).Scan(&folder.ID, &folder.OwnerID, &folder.ParentID, &folder.Name, &folder.CreatedAt, &folder.UpdatedAt)
				if err == nil {
					parentID = folder.ID
					continue
				}
				if !errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("lookup folder: %w: %w", ErrInternal, err)
				}
			}
			if count >= FolderMaxPerAccount {
				return refusalf("文件夹数量已达上限（最多 %d 个）", FolderMaxPerAccount)
			}
			folder = Folder{ID: uuid.NewString(), OwnerID: ownerID, ParentID: parentID, Name: name, CreatedAt: now, UpdatedAt: now}
			if _, err := tx.Exec(ctx, `
INSERT INTO folders(id, owner_id, parent_id, name, created_at, updated_at)
VALUES($1, $2, NULLIF($3, '')::uuid, $4, $5, $5)
`, folder.ID, ownerID, parentID, name, now); err != nil {
				if isUniqueViolation(err) {
					return refusal("当前目录已存在同名文件夹")
				}
				return fmt.Errorf("create folder: %w: %w", ErrInternal, err)
			}
			count++
			parentID = folder.ID
			created = true
		}
		return nil
	})
	if err != nil {
		return Folder{}, false, err
	}
	return folder, created, nil
}

// FolderForOwner reads one folder owned by ownerID.
func (d *Store) FolderForOwner(ctx context.Context, ownerID, folderID string) (Folder, error) {
	if !validUUIDs(ownerID, folderID) {
		return Folder{}, ErrNotFound
	}
	var f Folder
	err := d.db.QueryRow(ctx, `
SELECT id, owner_id, COALESCE(parent_id::text, ''), name, created_at, updated_at
FROM folders
WHERE id = $1 AND owner_id = $2
`, folderID, ownerID).Scan(&f.ID, &f.OwnerID, &f.ParentID, &f.Name, &f.CreatedAt, &f.UpdatedAt)
	if err != nil {
		return Folder{}, translateNotFound(err)
	}
	return f, nil
}

// FolderBreadcrumbs returns the path from the top-level ancestor down to
// folderID. An empty folderID returns nil, nil.
func (d *Store) FolderBreadcrumbs(ctx context.Context, ownerID, folderID string) ([]Folder, error) {
	if folderID == "" {
		return nil, nil
	}
	if !validUUIDs(ownerID, folderID) {
		return nil, ErrNotFound
	}
	rows, err := d.db.Query(ctx, `
WITH RECURSIVE chain AS (
  SELECT id, owner_id, parent_id, name, created_at, updated_at, 0 AS dist
  FROM folders
  WHERE id = $1 AND owner_id = $2
  UNION ALL
  SELECT f.id, f.owner_id, f.parent_id, f.name, f.created_at, f.updated_at, c.dist + 1
  FROM folders f
  JOIN chain c ON f.id = c.parent_id
  WHERE f.owner_id = $2 AND c.dist < $3
)
SELECT id, owner_id, COALESCE(parent_id::text, ''), name, created_at, updated_at
FROM chain
ORDER BY dist DESC
`, folderID, ownerID, FolderMaxDepth+2)
	if err != nil {
		return nil, fmt.Errorf("folder breadcrumbs: %w: %w", ErrInternal, err)
	}
	defer rows.Close()
	var crumbs []Folder
	for rows.Next() {
		var f Folder
		if err := rows.Scan(&f.ID, &f.OwnerID, &f.ParentID, &f.Name, &f.CreatedAt, &f.UpdatedAt); err != nil {
			return nil, fmt.Errorf("folder breadcrumbs: %w: %w", ErrInternal, err)
		}
		crumbs = append(crumbs, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(crumbs) == 0 {
		return nil, ErrNotFound
	}
	return crumbs, nil
}

// ListChildFolders returns the direct subfolders of parentID (empty = root),
// sorted by name, along with each folder's direct item count.
func (d *Store) ListChildFolders(ctx context.Context, ownerID, parentID string) ([]Folder, error) {
	if !validUUIDs(ownerID) {
		return nil, ErrNotFound
	}
	if parentID != "" && !validUUIDs(parentID) {
		return nil, nil
	}
	rows, err := d.db.Query(ctx, `
SELECT f.id, f.owner_id, COALESCE(f.parent_id::text, ''), f.name, f.created_at, f.updated_at,
       (SELECT COUNT(*) FROM folders cf WHERE cf.parent_id = f.id) +
       (SELECT COUNT(*) FROM resources r WHERE r.owner_id = f.owner_id AND r.folder_id = f.id AND `+liveResource+`)
FROM folders f
WHERE f.owner_id = $1 AND (($2 = '' AND f.parent_id IS NULL) OR ($2 <> '' AND f.parent_id = NULLIF($2, '')::uuid))
ORDER BY lower(f.name), f.name, f.id
`, ownerID, parentID)
	if err != nil {
		return nil, fmt.Errorf("list folders: %w: %w", ErrInternal, err)
	}
	defer rows.Close()
	var out []Folder
	for rows.Next() {
		var f Folder
		if err := rows.Scan(&f.ID, &f.OwnerID, &f.ParentID, &f.Name, &f.CreatedAt, &f.UpdatedAt, &f.ItemCount); err != nil {
			return nil, fmt.Errorf("list folders: %w: %w", ErrInternal, err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListAllFolders returns every folder belonging to ownerID, ordered by name,
// for building move dialogs and path lookups.
func (d *Store) ListAllFolders(ctx context.Context, ownerID string) ([]Folder, error) {
	if !validUUIDs(ownerID) {
		return nil, ErrNotFound
	}
	rows, err := d.db.Query(ctx, `
SELECT id, owner_id, COALESCE(parent_id::text, ''), name, created_at, updated_at
FROM folders
WHERE owner_id = $1
ORDER BY lower(name), name, id
`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("list all folders: %w: %w", ErrInternal, err)
	}
	defer rows.Close()
	var out []Folder
	for rows.Next() {
		var f Folder
		if err := rows.Scan(&f.ID, &f.OwnerID, &f.ParentID, &f.Name, &f.CreatedAt, &f.UpdatedAt); err != nil {
			return nil, fmt.Errorf("list all folders: %w: %w", ErrInternal, err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListFoldersWithCounts returns every visible folder of ownerID with its
// direct child-folder + live-resource count, respecting any project boundary.
func (d *Store) ListFoldersWithCounts(ctx context.Context, ownerID string) ([]Folder, error) {
	if !validUUIDs(ownerID) {
		return nil, ErrNotFound
	}
	var out []Folder
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		if err := checkProjectTx(ctx, tx, ownerID, ""); err != nil {
			return err
		}
		a := project(ctx)
		query := `
SELECT f.id, f.owner_id, COALESCE(f.parent_id::text, ''), f.name, f.created_at, f.updated_at,
       (SELECT COUNT(*) FROM folders cf WHERE cf.parent_id = f.id) +
       (SELECT COUNT(*) FROM resources r WHERE r.owner_id = f.owner_id AND r.folder_id = f.id AND ` + liveResource + `)
FROM folders f
WHERE f.owner_id = $1`
		args := []any{ownerID}
		if a.FolderID != "" {
			query += ` AND f.id IN (SELECT p.id FROM project_folders($1, $2) p(id))`
			args = append(args, a.FolderID)
		}
		query += ` ORDER BY lower(f.name), f.name, f.id`
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("list folders with counts: %w: %w", ErrInternal, err)
		}
		defer rows.Close()
		for rows.Next() {
			var f Folder
			if err := rows.Scan(&f.ID, &f.OwnerID, &f.ParentID, &f.Name, &f.CreatedAt, &f.UpdatedAt, &f.ItemCount); err != nil {
				return fmt.Errorf("list folders with counts: %w: %w", ErrInternal, err)
			}
			out = append(out, f)
		}
		return rows.Err()
	})
	return out, err
}

// RenameFolder changes a folder's name within its current parent directory.
func (d *Store) RenameFolder(ctx context.Context, ownerID, folderID, rawName string) (Folder, error) {
	if !validUUIDs(ownerID, folderID) {
		return Folder{}, ErrNotFound
	}
	name, err := validateFolderName(rawName)
	if err != nil {
		return Folder{}, err
	}
	now := time.Now().UTC()
	var f Folder
	err = d.withTx(ctx, func(tx pgx.Tx) error {
		if err := lockFolderTree(ctx, tx, ownerID); err != nil {
			return err
		}
		if err := checkProjectTx(ctx, tx, ownerID, ""); err != nil {
			return err
		}
		if a := project(ctx); a.FolderID != "" {
			if folderID == a.FolderID {
				return ErrNotFound
			}
			if err := checkFolderInProjectTx(ctx, tx, ownerID, folderID); err != nil {
				return err
			}
		}
		err := tx.QueryRow(ctx, `
UPDATE folders
SET name = $3, updated_at = $4
WHERE id = $1 AND owner_id = $2
RETURNING id, owner_id, COALESCE(parent_id::text, ''), name, created_at, updated_at
`, folderID, ownerID, name, now).Scan(&f.ID, &f.OwnerID, &f.ParentID, &f.Name, &f.CreatedAt, &f.UpdatedAt)
		if err != nil {
			if isUniqueViolation(err) {
				return refusal("当前目录已存在同名文件夹")
			}
			return translateNotFound(err)
		}
		return nil
	})
	return f, err
}

// MoveFolder moves folderID under targetParentID (empty = root), refusing
// cycles and depth overflows.
func (d *Store) MoveFolder(ctx context.Context, ownerID, folderID, targetParentID string) error {
	return d.MoveAndRenameFolder(ctx, ownerID, folderID, targetParentID, nil)
}

// MoveAndRenameFolder checks sibling uniqueness only at the final path.
func (d *Store) MoveAndRenameFolder(ctx context.Context, ownerID, folderID, targetParentID string, rawName *string) error {
	var name *string
	if rawName != nil {
		normalized, err := validateFolderName(*rawName)
		if err != nil {
			return err
		}
		name = &normalized
	}
	if !validUUIDs(ownerID, folderID) {
		return ErrNotFound
	}
	if targetParentID != "" && !validUUIDs(targetParentID) {
		return ErrNotFound
	}
	if folderID == targetParentID {
		return refusal("不能将文件夹移动到自身")
	}
	now := time.Now().UTC()
	return d.withTx(ctx, func(tx pgx.Tx) error {
		if err := lockFolderTree(ctx, tx, ownerID); err != nil {
			return err
		}
		if err := checkProjectTx(ctx, tx, ownerID, ""); err != nil {
			return err
		}
		if a := project(ctx); a.FolderID != "" {
			if folderID == a.FolderID {
				return ErrNotFound
			}
			if err := checkFolderInProjectTx(ctx, tx, ownerID, folderID); err != nil {
				return err
			}
		}
		if err := checkDestinationFolder(ctx, tx, ownerID, targetParentID); err != nil {
			return err
		}
		var currentParent string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(parent_id::text, '') FROM folders WHERE id = $1 AND owner_id = $2`, folderID, ownerID).Scan(&currentParent); err != nil {
			return translateNotFound(err)
		}
		if currentParent == targetParentID && name == nil {
			return nil
		}
		targetDepth := 0
		if targetParentID != "" {
			var err error
			targetDepth, err = folderDepthTx(ctx, tx, ownerID, targetParentID)
			if err != nil {
				return err
			}
			// Check whether targetParentID lies inside folderID's subtree.
			var inSubtree bool
			if err := tx.QueryRow(ctx, `
WITH RECURSIVE sub AS (
  SELECT id FROM folders WHERE id = $1 AND owner_id = $2
  UNION ALL
  SELECT f.id FROM folders f JOIN sub s ON f.parent_id = s.id WHERE f.owner_id = $2
)
SELECT EXISTS (SELECT 1 FROM sub WHERE id = $3)
`, folderID, ownerID, targetParentID).Scan(&inSubtree); err != nil {
				return fmt.Errorf("check folder cycle: %w: %w", ErrInternal, err)
			}
			if inSubtree {
				return refusal("不能将文件夹移动到其子目录中")
			}
		}
		// Compute height of folderID's subtree (1 if leaf).
		var height int
		if err := tx.QueryRow(ctx, `
WITH RECURSIVE sub AS (
  SELECT id, 1 AS h FROM folders WHERE id = $1 AND owner_id = $2
  UNION ALL
  SELECT f.id, s.h + 1 FROM folders f JOIN sub s ON f.parent_id = s.id WHERE f.owner_id = $2 AND s.h < $3
)
SELECT MAX(h) FROM sub
`, folderID, ownerID, FolderMaxDepth+2).Scan(&height); err != nil {
			return fmt.Errorf("folder height: %w: %w", ErrInternal, err)
		}
		if targetDepth+height > FolderMaxDepth {
			return refusalf("目录层级最多嵌套 %d 层", FolderMaxDepth)
		}
		if _, err := tx.Exec(ctx, `
UPDATE folders SET parent_id = NULLIF($3, '')::uuid, updated_at = $4, name = COALESCE($5, name)
WHERE id = $1 AND owner_id = $2
`, folderID, ownerID, targetParentID, now, name); err != nil {
			if isUniqueViolation(err) {
				return refusal("目标目录已存在同名文件夹")
			}
			return fmt.Errorf("move folder: %w: %w", ErrInternal, err)
		}
		if currentParent == targetParentID {
			return nil
		}
		return revokeDepartedLinks(ctx, tx, ownerID)
	})
}

// effectiveResourceFilename returns the display filename used for sibling
// uniqueness checks. Unnamed and sealed resources (both empty) return "".
func effectiveResourceFilename(name, filename string) string {
	if f := strings.TrimSpace(filename); f != "" {
		return f
	}
	return strings.TrimSpace(name)
}

func isUntitledBaseName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "untitled resource", "未命名资源", "未命名資源", "無題のリソース", "ressource sans titre", "unbenannte ressource":
		return true
	default:
		return false
	}
}

// hasSiblingFilenameTx reports whether ownerID already has another live
// resource with the same case-insensitive filename in folderID ("" = root).
func hasSiblingFilenameTx(ctx context.Context, q storeQuerier, ownerID, folderID, excludeID, displayName string) (bool, error) {
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		return false, nil
	}
	matchEmpty := isUntitledBaseName(displayName)
	var exists bool
	err := q.QueryRow(ctx, `
SELECT EXISTS (
  SELECT 1 FROM resources r
  WHERE r.owner_id = $1
    AND (r.folder_id IS NOT DISTINCT FROM NULLIF($2, '')::uuid)
    AND ($3 = '' OR r.id <> NULLIF($3, '')::uuid)
    AND `+liveResource+`
    AND (
      lower(COALESCE(NULLIF(r.filename, ''), r.name)) = lower($4)
      OR ($5 AND r.filename = '' AND r.name = '' AND r.sealed_key IS NULL)
    )
)
`, ownerID, folderID, excludeID, displayName, matchEmpty).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check sibling filename: %w: %w", ErrInternal, err)
	}
	return exists, nil
}

// splitFilenameExt splits a filename into stem and extension while keeping
// dotfiles like ".env" intact without treating the leading dot as an extension.
func splitFilenameExt(name string) (string, string) {
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 || dot == len(name)-1 {
		return name, ""
	}
	return name[:dot], name[dot:]
}

// uniqueSiblingFilenameTx returns filename unchanged when free in folderID, or
// appends " (2)", " (3)", ... before the extension for automatic flows (quick
// share, trash restore, version copy) so they never fail unexpectedly.
func uniqueSiblingFilenameTx(ctx context.Context, q storeQuerier, ownerID, folderID, excludeID, filename string) (string, error) {
	filename = strings.TrimSpace(filename)
	if filename == "" {
		return "", nil
	}
	exists, err := hasSiblingFilenameTx(ctx, q, ownerID, folderID, excludeID, filename)
	if err != nil || !exists {
		return filename, err
	}
	stem, ext := splitFilenameExt(filename)
	for n := 2; n <= 1000; n++ {
		candidate := fmt.Sprintf("%s (%d)%s", stem, n, ext)
		taken, err := hasSiblingFilenameTx(ctx, q, ownerID, folderID, excludeID, candidate)
		if err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
	}
	return filename, nil
}

// MoveResource moves a live resource into targetFolderID (empty = root),
// refusing when the target folder already holds a live file with the same name.
func (d *Store) MoveResource(ctx context.Context, ownerID, resourceID, targetFolderID string) error {
	_, err := d.MoveResourceSnapshot(ctx, ownerID, resourceID, targetFolderID)
	return err
}

// MoveResourceSnapshot returns the metadata under the same lock as the move,
// including a concurrent edit that committed before the lock was acquired.
func (d *Store) MoveResourceSnapshot(ctx context.Context, ownerID, resourceID, targetFolderID string) (Resource, error) {
	if !validUUIDs(ownerID, resourceID) || (targetFolderID != "" && !validUUIDs(targetFolderID)) {
		return Resource{}, ErrNotFound
	}
	var moved Resource
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		if err := lockFolderTree(ctx, tx, ownerID); err != nil {
			return err
		}
		if err := checkProjectTx(ctx, tx, ownerID, resourceID); err != nil {
			return err
		}
		if err := checkDestinationFolder(ctx, tx, ownerID, targetFolderID); err != nil {
			return err
		}
		var err error
		moved, err = scanResource(tx.QueryRow(ctx, `SELECT `+resourceColumns+`
 FROM resources r WHERE r.id=$1 AND r.owner_id=$2 AND `+liveResource+` FOR UPDATE`, resourceID, ownerID))
		if err != nil {
			return translateNotFound(err)
		}
		if moved.FolderID == targetFolderID {
			return nil
		}
		if targetFolderID != "" {
			var ok string
			if err := tx.QueryRow(ctx, `SELECT id FROM folders WHERE id = $1 AND owner_id = $2`, targetFolderID, ownerID).Scan(&ok); err != nil {
				return translateNotFound(err)
			}
		}
		if eff := effectiveResourceFilename(moved.Name, moved.Filename); eff != "" {
			exists, err := hasSiblingFilenameTx(ctx, tx, ownerID, targetFolderID, resourceID, eff)
			if err != nil {
				return err
			}
			if exists {
				return refusal("目标文件夹已存在同名文件")
			}
		}
		tag, err := tx.Exec(ctx, `
UPDATE resources r
SET folder_id = NULLIF($3, '')::uuid
WHERE r.id = $1 AND r.owner_id = $2 AND `+liveResource, resourceID, ownerID, targetFolderID)
		if err != nil {
			return fmt.Errorf("move resource: %w: %w", ErrInternal, err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return revokeDepartedLinks(ctx, tx, ownerID)
	})
	if err != nil {
		return Resource{}, err
	}
	moved.FolderID = targetFolderID
	return moved, nil
}

// TrashFolder removes folderID and all of its subfolders while moving every
// live resource inside that subtree to the trash and revoking their active
// share links (mirroring OS Finder/Explorer behavior). Trashed resources clear
// their folder_id so restoring them returns them cleanly to the root directory.
func (d *Store) TrashFolder(ctx context.Context, ownerID, folderID string, now time.Time) (trashedResources, revokedLinks int, err error) {
	return d.trashFolder(ctx, ownerID, folderID, now, false)
}

// TrashPlainFolder deletes a folder subtree like TrashFolder, refusing if any
// live resource inside is end-to-end encrypted.
func (d *Store) TrashPlainFolder(ctx context.Context, ownerID, folderID string, now time.Time) (trashedResources, revokedLinks int, err error) {
	return d.trashFolder(ctx, ownerID, folderID, now, true)
}

func (d *Store) trashFolder(ctx context.Context, ownerID, folderID string, now time.Time, plainOnly bool) (trashedResources, revokedLinks int, err error) {
	if !validUUIDs(ownerID, folderID) {
		return 0, 0, ErrNotFound
	}
	err = d.withTx(ctx, func(tx pgx.Tx) error {
		if err := lockFolderTree(ctx, tx, ownerID); err != nil {
			return err
		}
		if err := checkProjectTx(ctx, tx, ownerID, ""); err != nil {
			return err
		}
		if a := project(ctx); a.FolderID != "" {
			if folderID == a.FolderID {
				return ErrNotFound
			}
			if err := checkFolderInProjectTx(ctx, tx, ownerID, folderID); err != nil {
				return err
			}
		}
		var exists string
		if err := tx.QueryRow(ctx, `SELECT id FROM folders WHERE id = $1 AND owner_id = $2`, folderID, ownerID).Scan(&exists); err != nil {
			return translateNotFound(err)
		}
		subRows, err := tx.Query(ctx, `
WITH RECURSIVE sub AS (
  SELECT id FROM folders WHERE id = $1 AND owner_id = $2
  UNION ALL
  SELECT f.id FROM folders f JOIN sub s ON f.parent_id = s.id WHERE f.owner_id = $2
)
SELECT id::text FROM sub
`, folderID, ownerID)
		if err != nil {
			return fmt.Errorf("folder subtree: %w: %w", ErrInternal, err)
		}
		folderIDs, err := pgx.CollectRows(subRows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("folder subtree: %w: %w", ErrInternal, err)
		}
		resRows, err := tx.Query(ctx, `
SELECT id::text FROM resources
WHERE owner_id = $1 AND folder_id = ANY($2::uuid[])
  AND deleted_at IS NULL AND (expires_at IS NULL OR expires_at > $3)
FOR UPDATE
`, ownerID, folderIDs, now)
		if err != nil {
			return fmt.Errorf("lock folder resources: %w: %w", ErrInternal, err)
		}
		resIDs, err := pgx.CollectRows(resRows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("lock folder resources: %w: %w", ErrInternal, err)
		}
		if plainOnly && len(resIDs) > 0 {
			var hasEncrypted bool
			if err := tx.QueryRow(ctx, `
SELECT EXISTS (
  SELECT 1 FROM resources
  WHERE id = ANY($1::uuid[]) AND owner_id = $2
    AND (sealed_key IS NOT NULL OR content_type = $3)
)`, resIDs, ownerID, EncryptedContentType).Scan(&hasEncrypted); err != nil {
				return fmt.Errorf("check encrypted folder resources: %w: %w", ErrInternal, err)
			}
			if hasEncrypted {
				return refusal("end-to-end encrypted resources can only be deleted in the browser")
			}
		}
		if len(resIDs) > 0 {
			if err := tx.QueryRow(ctx, `
SELECT COUNT(*) FROM links
WHERE resource_id = ANY($1::uuid[]) AND revoked_at IS NULL
  AND (expires_at IS NULL OR expires_at > $2)
  AND (max_uses = 0 OR used_count < max_uses)
`, resIDs, now).Scan(&revokedLinks); err != nil {
				return fmt.Errorf("count live shares: %w: %w", ErrInternal, err)
			}
			if _, err := tx.Exec(ctx, `
UPDATE links SET revoked_at = $1
WHERE resource_id = ANY($2::uuid[]) AND revoked_at IS NULL
`, now, resIDs); err != nil {
				return fmt.Errorf("revoke folder shares: %w: %w", ErrInternal, err)
			}
			tag, err := tx.Exec(ctx, `
UPDATE resources SET deleted_at = $1, folder_id = NULL
WHERE id = ANY($2::uuid[]) AND owner_id = $3
`, now, resIDs, ownerID)
			if err != nil {
				return fmt.Errorf("trash folder resources: %w: %w", ErrInternal, err)
			}
			trashedResources = int(tag.RowsAffected())
		}
		if _, err := tx.Exec(ctx, `
UPDATE resources SET folder_id = NULL
WHERE owner_id = $1 AND folder_id = ANY($2::uuid[])
`, ownerID, folderIDs); err != nil {
			return fmt.Errorf("detach folder resources: %w: %w", ErrInternal, err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM folders WHERE id = $1 AND owner_id = $2`, folderID, ownerID); err != nil {
			return fmt.Errorf("delete folder: %w: %w", ErrInternal, err)
		}
		return nil
	})
	return trashedResources, revokedLinks, err
}
