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

// filenameMaxRunes bounds the name for the database column, the URL tail and
// the Content-Disposition header at once. Counted in runes, because a limit in
// bytes would give a Chinese name a third of the room an English one gets.
const filenameMaxRunes = 128

// validateFilename refuses what is dangerous and nothing else. This is the
// user's own file: Japanese, Arabic, Persian, emoji and spaces are all how
// people name things, and none of them threaten anything here - the delivery
// header carries non-ASCII in the RFC 6266 extended form and escapes the rest,
// and the URL tail is percent-encoded.
//
// What is left out is genuinely hazardous rather than merely unusual:
//
//   - path separators, so a name can never steer where a downloader writes;
//   - control characters, which would end a header line and begin one of the
//     caller's own, and which a terminal may act on rather than print;
//   - bidi controls, the one class of otherwise-printable character that makes
//     a name render as something it is not - U+202E turns "photo\u202Egnp.exe"
//     into "photoexe.png" in front of whoever received the link. Joiners are
//     deliberately not in this set: U+200C is required to write Persian
//     correctly, and U+200D holds emoji sequences together.
//
// "." and ".." are refused as whole names because they are directory entries,
// not files. Inside a name those dots are ordinary, and without a separator
// they cannot climb anywhere.
func validateFilename(name string) error {
	if name == "" {
		return nil
	}
	if !utf8.ValidString(name) {
		return refusal("文件名必须是有效的 UTF-8 文本")
	}
	if utf8.RuneCountInString(name) > filenameMaxRunes {
		return refusalf("文件名最长 %d 个字符", filenameMaxRunes)
	}
	if name == "." || name == ".." {
		return refusal("文件名不能是 . 或 ..")
	}
	for _, r := range name {
		switch {
		case r == '/' || r == '\\':
			return refusal("文件名不能包含路径分隔符")
		case unicode.IsControl(r):
			return refusal("文件名不能包含控制字符")
		case unicode.Is(unicode.Bidi_Control, r):
			return refusal("文件名不能包含文字方向控制符")
		}
	}
	return nil
}

type resourceInput struct {
	Name        string
	Filename    string
	ContentType string
	Encoding    string
	Content     []byte
}

func normalizeResourceInput(name, filename string, content []byte, contentEncoding string) (resourceInput, error) {
	filename = strings.TrimSpace(filename)
	if err := validateFilename(filename); err != nil {
		return resourceInput{}, err
	}
	if len(content) == 0 {
		return resourceInput{}, refusal("resource content must not be empty")
	}
	contentType, detectedEncoding := DetectContent(filename, content, contentEncoding)
	return resourceInput{Name: resourceName(name, filename), Filename: filename, ContentType: contentType, Encoding: detectedEncoding, Content: content}, nil
}

// resourceName is the name a resource is saved under. An empty name falls
// back to the filename, and to nothing after that. The words for "untitled"
// belong to whoever is reading the page, so they are supplied when it is
// rendered rather than stored in one language.
func resourceName(name, filename string) string {
	if name = strings.TrimSpace(name); name != "" {
		return name
	}
	return filename
}

func (d *Store) CreateResource(ctx context.Context, ownerID, name, filename string, content []byte, contentEncoding string) (Resource, error) {
	return d.CreateResourceWithFallbackUploadInFolder(ctx, ownerID, project(ctx).FolderID, "", name, filename, content, contentEncoding)
}

func (d *Store) CreateResourceWithFallbackUpload(ctx context.Context, ownerID, fallbackUploadID, name, filename string, content []byte, contentEncoding string) (Resource, error) {
	return d.CreateResourceWithFallbackUploadInFolder(ctx, ownerID, "", fallbackUploadID, name, filename, content, contentEncoding)
}

func (d *Store) CreateResourceWithFallbackUploadInFolder(ctx context.Context, ownerID, folderID, fallbackUploadID, name, filename string, content []byte, contentEncoding string) (Resource, error) {
	return d.createResourceInternal(ctx, ownerID, folderID, fallbackUploadID, name, filename, content, contentEncoding, true)
}

func (d *Store) createResourceInternal(ctx context.Context, ownerID, folderID, fallbackUploadID, name, filename string, content []byte, contentEncoding string, autoDedupe bool) (Resource, error) {
	if a := project(ctx); (a.FolderID != "" && folderID == "") || (a.GrantID != "" && fallbackUploadID != "") {
		return Resource{}, ErrNotFound
	}
	if folderID != "" && !validUUIDs(folderID) {
		return Resource{}, ErrNotFound
	}
	if fallbackUploadID != "" {
		ticket, err := d.fallbackTicket(ctx, fallbackUploadID, ownerID, "resource_create", "", content)
		if err != nil {
			return Resource{}, err
		}
		return d.CreateResourceFromUploadInFolder(ctx, ownerID, folderID, ticket, name, filename, "", contentEncoding)
	}
	input, err := normalizeResourceInput(name, filename, content, contentEncoding)
	if err != nil {
		return Resource{}, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	resource := Resource{
		ID: uuid.NewString(), OwnerID: ownerID, Name: input.Name, Filename: input.Filename,
		ContentType: input.ContentType, ContentEncoding: input.Encoding,
		CreatedAt: now, UpdatedAt: now,
		Version: 1, VersionAt: now, FolderID: folderID,
	}

	resource.ContentSize = int64(len(input.Content))
	resource.ContentSHA256 = contentSHA256(input.Content)
	resource.ContentKey, err = d.prepareBody(ctx, resource.ID, input.ContentType, input.Encoding, input.Content)
	if err != nil {
		return Resource{}, err
	}

	rolledBack, err := d.withTxStatus(ctx, func(tx pgx.Tx) error {
		limit, usage, err := quotaGate(ctx, tx, ownerID, "", now)
		if err != nil {
			return err
		}
		if err := checkProjectTx(ctx, tx, ownerID, ""); err != nil {
			return err
		}
		if err := checkDestinationFolder(ctx, tx, ownerID, folderID); err != nil {
			return err
		}
		if eff := effectiveResourceFilename(resource.Name, resource.Filename); eff != "" {
			if autoDedupe {
				next, err := uniqueSiblingFilenameTx(ctx, tx, ownerID, folderID, "", eff)
				if err != nil {
					return err
				}
				if next != eff {
					if resource.Filename != "" {
						if resource.Name == resource.Filename {
							resource.Name = next
						}
						resource.Filename = next
					} else {
						resource.Name = next
					}
				}
			} else {
				exists, err := hasSiblingFilenameTx(ctx, tx, ownerID, folderID, "", eff)
				if err != nil {
					return err
				}
				if exists {
					return refusal("当前文件夹已存在同名文件")
				}
			}
		}
		if project(ctx).FolderID != "" && (usage.Resources+1 > limit.Resources || usage.StorageBytes+resource.ContentSize > limit.StorageBytes) {
			return refusal("project storage limit reached")
		}
		if usage.Resources+1 > limit.Resources {
			return resourceQuotaError(limit.Resources, usage.Resources)
		}
		if usage.StorageBytes+resource.ContentSize > limit.StorageBytes {
			return storageQuotaError(limit.StorageBytes, usage.StorageBytes, resource.ContentSize)
		}
		if d2Key(resource.ContentKey) {
			n := int64(len(input.Content))
			if err := d.checkWritePressure(ctx, tx, ownerID, d2ChunkCount(n), n, false); err != nil {
				return err
			}
		}
		if err := publishBody(ctx, tx, ownerID, resource.ID, resource.ContentKey, input.Content); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
INSERT INTO resources(id, owner_id, name, filename, content_key, content_size, content_type, content_encoding,
                      created_at, updated_at, version, version_at, content_sha256, folder_id)
VALUES($1, $2, $3, $4, $5, $6, $7, $8, $9, $9, 1, $9, $10, NULLIF($11, '')::uuid)
`, resource.ID, ownerID, resource.Name, resource.Filename, resource.ContentKey,
			resource.ContentSize, resource.ContentType, resource.ContentEncoding, now, resource.ContentSHA256, folderID)
		if err != nil {
			return fmt.Errorf("create resource: %w: %w", ErrInternal, err)
		}
		return nil
	})
	if err != nil {
		d.dropPublishedOnError(ctx, ownerID, rolledBack, resource.ContentKey)
		return Resource{}, err
	}
	return resource, nil
}

// resourceColumns is every column a Resource is read from, for a query that
// names the resources table r. Every reader uses it with scanResource, so a
// Resource is whole wherever it comes from: a field added to one query and
// not another - whether it is taken down, say - would otherwise read as its
// zero value somewhere, and be trusted there.
const resourceColumns = `r.id, r.owner_id, r.name, r.filename, r.content_key, r.append_bytes, r.content_size, r.content_type,
       r.content_encoding, r.created_at, r.updated_at,
       r.version, COALESCE(r.version_at, r.updated_at), COALESCE(r.restored_from, 0), r.version_message, r.content_sha256,
       r.taken_down_at IS NOT NULL, r.takedown_reason, r.expires_at, r.sealed_key, r.sealed_meta, r.tags, r.deleted_at,
       COALESCE(r.folder_id::text, '')`

// unexpiredResource leaves out a quick share whose time is up but which the
// sweep has not reached yet. Quota counts live and trashed resources alike.
const unexpiredResource = `(r.expires_at IS NULL OR r.expires_at > now())`

// liveResource leaves out trashed resources and quick shares whose time is up
// but which the sweep has not reached yet: neither is active.
const liveResource = `r.deleted_at IS NULL AND ` + unexpiredResource

// DashboardRevision is an account-wide change hint for the signed-in file
// browser. Row versions also catch tag-only changes that leave updated_at
// alone. Include only live link IDs so reads don't trigger a refresh unless
// they spend the last use. No bodies or version history are read.
func (d *Store) DashboardRevision(ctx context.Context, ownerID string) (string, error) {
	if !validUUIDs(ownerID) || project(ctx).GrantID != "" {
		return "", ErrNotFound
	}
	var revision string
	err := d.db.QueryRow(ctx, `
WITH files AS (
  SELECT r.id, r.xmin AS rev FROM resources r WHERE r.owner_id = $1 AND `+liveResource+`
), changes AS (
  SELECT 'r' || id::text || ':' || rev::text AS item FROM files
  UNION ALL SELECT 'f' || id::text || ':' || xmin::text FROM folders WHERE owner_id = $1
  UNION ALL SELECT 'l' || l.id::text FROM files f JOIN links l ON l.resource_id = f.id
    WHERE l.revoked_at IS NULL AND (l.expires_at IS NULL OR l.expires_at > now())
      AND (l.max_uses = 0 OR l.used_count < l.max_uses)
)
SELECT md5($1::uuid::text || COALESCE(string_agg(item, ',' ORDER BY item), '')) FROM changes`, ownerID).Scan(&revision)
	return revision, err
}

// trashedResource selects resources in the trash that have not expired.
const trashedResource = `r.deleted_at IS NOT NULL AND ` + unexpiredResource

// scanResource reads resourceColumns, then whatever the query selected after
// them into extra.
func scanResource(row rowScanner, extra ...any) (Resource, error) {
	var r Resource
	err := row.Scan(append([]any{
		&r.ID, &r.OwnerID, &r.Name, &r.Filename, &r.ContentKey, &r.AppendBytes, &r.ContentSize, &r.ContentType,
		&r.ContentEncoding, &r.CreatedAt, &r.UpdatedAt,
		&r.Version, &r.VersionAt, &r.RestoredFrom, &r.VersionMessage, &r.ContentSHA256,
		&r.TakenDown, &r.TakedownReason, &r.ExpiresAt, &r.SealedKey, &r.SealedMeta, &r.Tags, &r.DeletedAt, &r.FolderID,
	}, extra...)...)
	return r, err
}

func (d *Store) ResourceForOwner(ctx context.Context, ownerID, id string) (Resource, error) {
	return d.resourceForOwner(ctx, d.db, ownerID, id)
}

func (d *Store) resourceForOwner(ctx context.Context, q storeQuerier, ownerID, id string) (Resource, error) {
	if !validUUIDs(ownerID, id) {
		return Resource{}, ErrNotFound
	}
	params := []any{id, ownerID}
	clause := projectClause(ctx, &params)
	resource, err := scanResource(q.QueryRow(ctx, `
SELECT `+resourceColumns+`
FROM resources r
WHERE r.id = $1 AND r.owner_id = $2 AND `+liveResource+clause, params...))
	if err != nil {
		return Resource{}, translateNotFound(err)
	}
	return resource, nil
}

// What the resource list can be narrowed to: everything, resources, or quick
// shares not yet kept.
const (
	KindResource   = "resource"
	KindQuickShare = "quick"
)

func (d *Store) ListResources(ctx context.Context, ownerID, query string, limit, offset int) ([]Resource, int, error) {
	return d.ListResourcesBy(ctx, ownerID, ResourceFilter{Query: query}, limit, offset)
}

// ResourceFilter narrows the resource list: Query by name or filename, Kind
// to resources or quick shares, Tags to those carrying every selected tag,
// and when UseFolder is true, FolderID restricts to one folder (empty = root).
type ResourceFilter struct {
	Query     string
	Kind      string
	Tags      []string
	FolderID  string
	UseFolder bool
}

const resourceFilterSQL = `r.owner_id = $1 AND ($2 = '' OR r.name ILIKE $3 ESCAPE '\' OR r.filename ILIKE $3 ESCAPE '\')
  AND ` + liveResource + ` AND ($4 = '' OR ($4 = 'quick') = (r.expires_at IS NOT NULL))
  AND NOT EXISTS (
    SELECT 1 FROM unnest($5::text[]) wanted
    WHERE NOT EXISTS (SELECT 1 FROM unnest(r.tags) t WHERE lower(t) = lower(wanted))
  )`

const liveShareCountSQL = `(SELECT COUNT(*) FROM links l WHERE l.resource_id = r.id AND l.revoked_at IS NULL
          AND (l.expires_at IS NULL OR l.expires_at > $%d)
          AND (l.max_uses = 0 OR l.used_count < l.max_uses))`

// LiveShareCount provides the seal warning without loading any link credentials.
func (d *Store) LiveShareCount(ctx context.Context, ownerID, resourceID string, now time.Time) (int, error) {
	if !validUUIDs(ownerID, resourceID) {
		return 0, ErrNotFound
	}
	var count int
	err := d.db.QueryRow(ctx, fmt.Sprintf(`SELECT `+liveShareCountSQL+` FROM resources r
WHERE r.owner_id = $1 AND r.id = $2 AND `+liveResource, 3), ownerID, resourceID, now).Scan(&count)
	if err != nil {
		return 0, translateNotFound(err)
	}
	return count, nil
}

func (d *Store) ListResourcesBy(ctx context.Context, ownerID string, filter ResourceFilter, limit, offset int) ([]Resource, int, error) {
	query := strings.TrimSpace(filter.Query)
	pattern := "%" + escapeLikePattern(query) + "%"
	kind := filter.Kind
	switch kind {
	case KindResource, KindQuickShare:
	default:
		kind = ""
	}
	folderClause := ""
	folderID := ""
	if filter.UseFolder {
		if filter.FolderID == "" {
			folderClause = ` AND r.folder_id IS NULL`
		} else {
			if !validUUIDs(filter.FolderID) {
				return nil, 0, nil
			}
			folderID = filter.FolderID
			folderClause = ` AND r.folder_id = $6::uuid`
		}
	}
	countArgs := []any{ownerID, query, pattern, kind, filter.Tags}
	if folderID != "" {
		countArgs = append(countArgs, folderID)
	}
	folderClause += projectClause(ctx, &countArgs)
	var total int
	if err := d.db.QueryRow(ctx, `SELECT COUNT(*) FROM resources r WHERE `+resourceFilterSQL+folderClause,
		countArgs...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count resources: %w: %w", ErrInternal, err)
	}
	if limit <= 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	n := len(countArgs)
	nowIdx, limitIdx, offsetIdx := n+1, n+2, n+3
	listArgs := append(countArgs, time.Now().UTC(), limit, offset)
	rows, err := d.db.Query(ctx, fmt.Sprintf(`
SELECT `+resourceColumns+`,
       `+liveShareCountSQL+`
FROM resources r
WHERE `+resourceFilterSQL+folderClause+`
ORDER BY r.created_at DESC, r.id
LIMIT $%d OFFSET $%d
`, nowIdx, limitIdx, offsetIdx), listArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	resources := make([]Resource, 0, limit)
	for rows.Next() {
		var live int
		resource, err := scanResource(rows, &live)
		if err != nil {
			return nil, 0, err
		}
		resource.LiveShares = live
		resources = append(resources, resource)
	}
	return resources, total, rows.Err()
}

// ResourceCursor identifies the last row by the listing's sort time and ID.
type ResourceCursor struct {
	At time.Time
	ID string
}

// ResourceBatch holds one cursor-paginated slice of resources along with the
// exact total count for the active directory/filter.
type ResourceBatch struct {
	Resources  []Resource
	Total      int
	NextCursor *ResourceCursor
}

// ListResourcesCursor returns up to limit resources matching filter strictly
// after the given keyset cursor (ordered by created_at DESC, id DESC), plus
// the exact total matching count and the next cursor when more items exist.
func (d *Store) ListResourcesCursor(ctx context.Context, ownerID string, filter ResourceFilter, limit int, after *ResourceCursor) (ResourceBatch, error) {
	return d.listResourcesCursor(ctx, ownerID, filter, limit, after, false)
}

// ListRecentlyUpdated uses the last update time for MCP. Finder keeps its
// creation order, even when an old file receives a new append.
func (d *Store) ListRecentlyUpdated(ctx context.Context, ownerID string, filter ResourceFilter, limit int, after *ResourceCursor) (ResourceBatch, error) {
	return d.listResourcesCursor(ctx, ownerID, filter, limit, after, true)
}

func (d *Store) listResourcesCursor(ctx context.Context, ownerID string, filter ResourceFilter, limit int, after *ResourceCursor, byUpdate bool) (ResourceBatch, error) {
	query := strings.TrimSpace(filter.Query)
	pattern := "%" + escapeLikePattern(query) + "%"
	kind := filter.Kind
	switch kind {
	case KindResource, KindQuickShare:
	default:
		kind = ""
	}
	folderClause := ""
	folderID := ""
	if filter.UseFolder {
		if filter.FolderID == "" {
			folderClause = ` AND r.folder_id IS NULL`
		} else {
			if !validUUIDs(filter.FolderID) {
				return ResourceBatch{}, nil
			}
			folderID = filter.FolderID
			folderClause = ` AND r.folder_id = $6::uuid`
		}
	}
	countArgs := []any{ownerID, query, pattern, kind, filter.Tags}
	if folderID != "" {
		countArgs = append(countArgs, folderID)
	}
	folderClause += projectClause(ctx, &countArgs)
	var total int
	if err := d.db.QueryRow(ctx, `SELECT COUNT(*) FROM resources r WHERE `+resourceFilterSQL+folderClause,
		countArgs...).Scan(&total); err != nil {
		return ResourceBatch{}, fmt.Errorf("count resources: %w: %w", ErrInternal, err)
	}
	if limit <= 0 {
		limit = 60
	}

	sortColumn := "r.created_at"
	if byUpdate {
		sortColumn = "r.updated_at"
	}
	listArgs := countArgs
	nextIdx := len(listArgs) + 1
	cursorClause := ""
	if after != nil && !after.At.IsZero() && validUUIDs(after.ID) {
		cursorClause = fmt.Sprintf(` AND (%s, r.id) < ($%d, $%d::uuid)`, sortColumn, nextIdx, nextIdx+1)
		listArgs = append(listArgs, after.At.UTC(), after.ID)
		nextIdx += 2
	}
	nowIdx := nextIdx
	limitIdx := nextIdx + 1
	listArgs = append(listArgs, time.Now().UTC(), limit+1)

	rows, err := d.db.Query(ctx, fmt.Sprintf(`
SELECT `+resourceColumns+`,
       `+liveShareCountSQL+`
FROM resources r
WHERE `+resourceFilterSQL+folderClause+cursorClause+`
ORDER BY %s DESC, r.id DESC
LIMIT $%d
`, nowIdx, sortColumn, limitIdx), listArgs...)
	if err != nil {
		return ResourceBatch{}, err
	}
	defer rows.Close()

	resources := make([]Resource, 0, limit+1)
	for rows.Next() {
		var live int
		resource, err := scanResource(rows, &live)
		if err != nil {
			return ResourceBatch{}, err
		}
		resource.LiveShares = live
		resources = append(resources, resource)
	}
	if err := rows.Err(); err != nil {
		return ResourceBatch{}, err
	}

	var nextCursor *ResourceCursor
	if len(resources) > limit {
		resources = resources[:limit]
		last := resources[limit-1]
		at := last.CreatedAt
		if byUpdate {
			at = last.UpdatedAt
		}
		nextCursor = &ResourceCursor{At: at.UTC(), ID: last.ID}
	}
	return ResourceBatch{
		Resources:  resources,
		Total:      total,
		NextCursor: nextCursor,
	}, nil
}

func escapeLikePattern(value string) string {
	return strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(value)
}

// ResourceEdit is one save of the resource screen. A nil Content keeps the
// stored bytes. BaseVersion is the version the edit was made against; a save
// that would replace newer content than that is refused with a
// VersionConflict. Zero skips the check.
type ResourceEdit struct {
	share            *shareWrite
	Name             string
	Filename         string
	Content          []byte
	ContentEncoding  string
	BaseVersion      int
	VersionMessage   string
	FallbackUploadID string
}

// UpdateResource saves without a base version: whatever is current is replaced.
func (d *Store) UpdateResource(ctx context.Context, ownerID, id, name, filename string, content []byte, contentEncoding string) error {
	_, err := d.SaveResource(ctx, ownerID, id, ResourceEdit{
		Name: name, Filename: filename, Content: content, ContentEncoding: contentEncoding,
	})
	return err
}

// SaveResource writes an edit. Content that differs from what is stored
// becomes a new version and the old content joins the history; the same bytes
// again, or a change of name alone, keep the version as it is.
func (d *Store) SaveResource(ctx context.Context, ownerID, id string, edit ResourceEdit) (SaveResult, error) {
	if edit.FallbackUploadID != "" {
		if project(ctx).GrantID != "" {
			return SaveResult{}, ErrNotFound
		}
		ticket, err := d.fallbackTicket(ctx, edit.FallbackUploadID, ownerID, "resource_save", id, edit.Content)
		if err != nil {
			return SaveResult{}, err
		}
		return d.SaveResourceFromUpload(ctx, ownerID, id, ticket, edit.Name, edit.Filename, "", edit.ContentEncoding, edit.BaseVersion)
	}
	current, err := d.ResourceForOwner(ctx, ownerID, id)
	if err != nil {
		return SaveResult{}, err
	}
	return d.saveResource(ctx, ownerID, id, current, edit, false)
}

var errMetadataChanged = errors.New("resource metadata changed before save")

// TextSaveResult includes the effective metadata from the successful attempt.
type TextSaveResult struct {
	SaveResult
	Name, Filename string
}

// SaveTextEdit preserves omitted fields, even if a rename wins the lock
// without bumping the body version. Never reinterpret the client's bytes
// after a change of encoding. Rebuild the edit outside the transaction,
// bounding repeated preparation and object uploads under contention.
func (d *Store) SaveTextEdit(ctx context.Context, ownerID string, source Resource, edit ResourceEdit, name, filename *string) (TextSaveResult, error) {
	if source.OwnerID != ownerID || edit.Content == nil || edit.BaseVersion < 1 {
		return TextSaveResult{}, ErrNotFound
	}
	current := source
	for attempt := 0; ; attempt++ {
		if attempt >= 3 || edit.BaseVersion > source.Version || !TextLike(current.ContentType) ||
			current.ContentEncoding != source.ContentEncoding ||
			(name != nil && current.Name != source.Name && current.Name != strings.TrimSpace(*name)) ||
			(filename != nil && current.Filename != source.Filename && current.Filename != strings.TrimSpace(*filename)) {
			return TextSaveResult{}, &VersionConflict{Current: current.Version, At: current.VersionAt}
		}
		edit.Name, edit.Filename = current.Name, current.Filename
		if name != nil {
			edit.Name = *name
		}
		if filename != nil {
			edit.Filename = strings.TrimSpace(*filename)
		}
		result, err := d.saveResource(ctx, ownerID, source.ID, current, edit, true)
		if !errors.Is(err, errMetadataChanged) {
			if err != nil {
				return TextSaveResult{}, err
			}
			return TextSaveResult{SaveResult: result, Name: resourceName(edit.Name, edit.Filename), Filename: edit.Filename}, nil
		}
		current, err = d.ResourceForOwner(ctx, ownerID, source.ID)
		if err != nil {
			return TextSaveResult{}, err
		}
	}
}

// PatchResourceMetadata preserves omitted fields. Filename changes can require a
// blob read for type detection, so prepare outside the lock and retry if another
// writer changed that snapshot before the transaction acquired the row.
func (d *Store) PatchResourceMetadata(ctx context.Context, ownerID, id string, name, filename *string) error {
	for {
		current, err := d.ResourceForOwner(ctx, ownerID, id)
		if err != nil {
			return err
		}
		edit := ResourceEdit{Name: current.Name, Filename: current.Filename}
		if name != nil {
			edit.Name = *name
		}
		if filename != nil {
			edit.Filename = strings.TrimSpace(*filename)
		}
		_, err = d.saveResource(ctx, ownerID, id, current, edit, true)
		if !errors.Is(err, errMetadataChanged) {
			return err
		}
	}
}

// Appended and legacy bodies may have no persisted digest. Compare only
// equal-sized candidates, and never fetch object data under the account lock.
func (d *Store) comparisonSHA(ctx context.Context, current Resource, size int64) (string, error) {
	if current.ContentSHA256 != "" || current.ContentKey == "" || current.ContentSize != size {
		return current.ContentSHA256, nil
	}
	body, err := d.ReadContent(ctx, current)
	if err != nil {
		return "", err
	}
	return contentSHA256(body), nil
}

// Use a digest computed before locking only for the snapshot it came from.
// An append can change the version without changing the storage key.
func (h *currentContent) useSnapshotSHA(snapshot Resource, digest string) {
	if h.SHA256 == "" && h.Version == snapshot.Version && h.Key == snapshot.ContentKey {
		h.SHA256 = digest
	}
}

// A stale save may only replay an identical edit. A matching body alone
// must never authorize renaming a newer file or changing its link permissions.
func (h currentContent) checkSave(base int, nextSHA string, input resourceInput) (bool, error) {
	if base <= h.Version && h.SHA256 != "" && h.SHA256 == nextSHA && h.Encoding == input.Encoding &&
		h.Name == input.Name && h.Filename == input.Filename && h.Type == input.ContentType {
		return true, nil
	}
	if base != h.Version {
		return false, &VersionConflict{Current: h.Version, At: h.VersionAt}
	}
	return false, nil
}

func (d *Store) saveResource(ctx context.Context, ownerID, id string, current Resource, edit ResourceEdit, checkSnapshot bool) (SaveResult, error) {
	var err error
	if err := refuseQuickShare(current); err != nil {
		return SaveResult{}, err
	}
	if current.Sealed() {
		return SaveResult{}, errSealedInBrowser
	}
	replaceContent := edit.Content != nil
	var input resourceInput
	switch {
	case replaceContent:
		input, err = normalizeResourceInput(edit.Name, edit.Filename, edit.Content, edit.ContentEncoding)
	case strings.TrimSpace(edit.Filename) == current.Filename:
		// A new name alone: the bytes and the filename they were typed by
		// are as they were, so the type is too, and nothing is read.
		input = resourceInput{Name: resourceName(edit.Name, current.Filename), Filename: current.Filename,
			ContentType: current.ContentType, Encoding: current.ContentEncoding}
	default:
		// A new filename can change the type, which is read from the bytes
		// and the name together. Encoding describes the stored bytes and
		// stays: a metadata-only request cannot change it without replacing
		// them, or the next read may decode the object as another charset.
		var stored []byte
		if stored, err = d.ReadContent(ctx, current); err != nil {
			return SaveResult{}, err
		}
		input, err = normalizeResourceInput(edit.Name, edit.Filename, stored, current.ContentEncoding)
		input.Content = nil
	}
	if err != nil {
		return SaveResult{}, err
	}

	if edit.share != nil && (!writableText(input.Filename, input.ContentType, input.Encoding) || input.Name != current.Name || input.Filename != current.Filename) {
		return SaveResult{}, ErrNotAppendable
	}

	// The same bytes again are not a new version. The editor always posts its
	// text, so without this every rename would file a copy of the content.
	nextSHA := ""
	storedSHA := current.ContentSHA256
	var before []byte
	var downloads int
	if replaceContent {
		nextSHA = contentSHA256(input.Content)
		if d2Key(current.ContentKey) && d2Eligible(input.ContentType, input.Encoding, input.Content) {
			before, downloads, err = d.readForSplice(ctx, current)
			if err == nil {
				digest := contentSHA256(before)
				if storedSHA != "" && storedSHA != digest {
					return SaveResult{}, errD2Corrupt
				}
				storedSHA = digest
			}
		} else {
			storedSHA, err = d.comparisonSHA(ctx, current, int64(len(input.Content)))
		}
		if err != nil {
			return SaveResult{}, err
		}
	}
	if replaceContent && nextSHA == storedSHA && input.Encoding == current.ContentEncoding {
		replaceContent = false
	}

	// Same ordering as CreateResource: the object is written before the
	// transaction, so no S3 round trip happens under the account lock.
	var change *splice
	nextKey, nextSize := "", int64(0)
	if replaceContent {
		nextSize = int64(len(input.Content))
		if before != nil {
			// Avoid carrying a costly scatter of cold fragments into a
			// small new head. An abrupt shrink can strand tiny pieces in
			// many future packs even when all bytes are still hot today.
			var delta splice
			if len(input.Content) <= d2Block && (downloads >= 8 || len(before) >= 8*len(input.Content)) {
				delta = splice{insert: input.Content}
			} else {
				delta = replacement(current, before, input.Content)
			}
			change = &delta
			nextKey = newRoot()
		} else {
			nextKey, err = d.prepareBody(ctx, id, input.ContentType, input.Encoding, input.Content)
		}
		if err != nil {
			return SaveResult{}, err
		}
	}

	now := time.Now().UTC()
	var result SaveResult
	var dropped []string
	rolledBack, err := d.withTxStatus(ctx, func(tx pgx.Tx) error {
		// The resource is left out of the usage total, so the replacement is
		// measured in place of what it replaces rather than on top of it.
		limit, usage, err := quotaGate(ctx, tx, ownerID, id, now)
		if err != nil {
			return err
		}
		if err := checkProjectTx(ctx, tx, ownerID, id); err != nil {
			return err
		}
		locked, err := lockContentTx(ctx, tx, ownerID, id)
		if err != nil {
			return err
		}
		if locked.QuickShare {
			return errQuickShareReadOnly
		}
		if locked.Sealed {
			return errSealedInBrowser
		}
		if edit.share != nil {
			if err := edit.share.lock(ctx, tx); err != nil {
				return err
			}
		}
		if checkSnapshot && (locked.Name != current.Name || locked.Filename != current.Filename ||
			locked.Version != current.Version || locked.Type != current.ContentType || locked.Encoding != current.ContentEncoding) {
			if edit.share != nil {
				return ErrVersionConflict
			}
			return errMetadataChanged
		}
		// Maintenance can relocate the same logical version. Re-read it outside
		// the lock, including its digest, before deciding whether a PUT is a no-op.
		if checkSnapshot && locked.Key != current.ContentKey {
			return errMetadataChanged
		}
		locked.useSnapshotSHA(current, storedSHA)
		if edit.BaseVersion > 0 && edit.Content != nil && edit.share == nil {
			unchanged, err := locked.checkSave(edit.BaseVersion, nextSHA, input)
			if err != nil {
				return err
			}
			if unchanged {
				// Another writer may have published our bytes during preparation.
				if nextKey != "" {
					dropped = append(dropped, nextKey)
				}
				result.Version = locked.Version
				return nil
			}
		}
		if edit.Content != nil && locked.Version != current.Version && locked.AppendBytes > 0 {
			return &VersionConflict{Current: locked.Version, At: locked.VersionAt}
		}
		// Enforce same-folder filename uniqueness when renaming (while still
		// allowing content-only edits on any pre-existing legacy duplicates).
		oldEff := effectiveResourceFilename(locked.Name, locked.Filename)
		newEff := effectiveResourceFilename(input.Name, input.Filename)
		if newEff != "" && !strings.EqualFold(newEff, oldEff) {
			exists, err := hasSiblingFilenameTx(ctx, tx, ownerID, locked.FolderID, id, newEff)
			if err != nil {
				return err
			}
			if exists {
				return refusal("当前文件夹已存在同名文件")
			}
		}
		if edit.share != nil {
			version := locked.Version
			charged := locked.Size
			if replaceContent {
				version++
				charged = nextSize
			}
			if usage.StorageBytes+charged > limit.StorageBytes {
				return ErrAppendLimit
			}
			if err := edit.share.spend(ctx, tx, version); err != nil {
				return err
			}
			// A repeated PUT must not change the validator or create history.
			if !replaceContent {
				result.Version = locked.Version
				return nil
			}
		}
		next := locked
		next.Type, next.Encoding = input.ContentType, input.Encoding
		if replaceContent {
			if change != nil {
				if locked.Key != current.ContentKey || locked.Version != current.Version {
					return &VersionConflict{Current: locked.Version, At: locked.VersionAt}
				}
				n := int64(len(change.insert))
				if err := d.checkWritePressure(ctx, tx, ownerID, d2ChunkCount(n), n, edit.share != nil); err != nil {
					return err
				}
				err = change.publish(ctx, tx, ownerID, id, nextKey)
			} else {
				if d2Key(nextKey) {
					n := int64(len(input.Content))
					if err := d.checkWritePressure(ctx, tx, ownerID, d2ChunkCount(n), n, edit.share != nil); err != nil {
						return err
					}
				}
				err = publishBody(ctx, tx, ownerID, id, nextKey, input.Content)
			}
			if err != nil {
				return err
			}
			if err := retireTx(ctx, tx, id, locked, now); err != nil {
				return err
			}
			next.Version = locked.Version + 1
			next.Key, next.Size, next.SHA256 = nextKey, nextSize, nextSHA
			next.VersionAt, next.RestoredFrom = now, 0
			next.VersionMessage = edit.VersionMessage
			result.NewVersion = true
		}
		if project(ctx).FolderID != "" {
			required := usage.StorageBytes + next.Size
			if required > limit.StorageBytes {
				return refusal("project storage limit reached")
			}
		}
		if usage.StorageBytes+next.Size > limit.StorageBytes {
			return storageQuotaError(limit.StorageBytes, usage.StorageBytes, next.Size)
		}
		tag, err := tx.Exec(ctx, `
UPDATE resources
SET name = $1, filename = $2, content_key = $3, content_size = $4, content_type = $5, content_encoding = $6,
    updated_at = $7, version = $8, version_at = $9, restored_from = NULLIF($10, 0), content_sha256 = $11, version_message = $14
WHERE id = $12 AND owner_id = $13
`, input.Name, input.Filename, next.Key, next.Size, next.Type, next.Encoding,
			now, next.Version, next.VersionAt, next.RestoredFrom, next.SHA256, id, ownerID, next.VersionMessage)
		if err != nil {
			return fmt.Errorf("update resource: %w: %w", ErrInternal, err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		if err := downgradeNonTextLinks(ctx, tx, id, input.Filename, next.Type, next.Encoding); err != nil {
			return err
		}
		result.Version = next.Version
		return nil
	})
	if err != nil {
		if replaceContent {
			d.dropPublishedOnError(ctx, ownerID, rolledBack, nextKey)
		}
		return SaveResult{}, err
	}
	d.dropObjects(ctx, dropped)
	return result, nil
}

// DeleteResource removes a resource, the links that point at it and the object
// holding its body. A quota that can only be spent is a trap: without this the
// first account to fill its plan stays full for good.
//
// The access log is deliberately not touched. Its rows carry their own owner
// and a copy of the name they were reached under, so the history of a resource
// survives the resource and stays readable to whoever owned it.
func (d *Store) DeleteResource(ctx context.Context, ownerID, id string) error {
	if !validUUIDs(ownerID, id) {
		return ErrNotFound
	}
	var contentKey string
	var history []string
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		// The row is locked before the history is read. A save files the
		// version it replaces under the same lock, so none can be added
		// between this read and the delete and be left without its object.
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id FROM resources WHERE id = $1 AND owner_id = $2 FOR UPDATE`, id, ownerID).Scan(&locked); err != nil {
			return translateNotFound(err)
		}
		rows, err := tx.Query(ctx, `SELECT content_key FROM resource_versions WHERE resource_id = $1`, id)
		if err != nil {
			return fmt.Errorf("read history: %w: %w", ErrInternal, err)
		}
		if history, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return fmt.Errorf("read history: %w: %w", ErrInternal, err)
		}
		// Links and versions go with it through ON DELETE CASCADE, so every
		// address handed out for this resource stops resolving in the same
		// statement.
		err = tx.QueryRow(ctx, `
DELETE FROM resources WHERE id = $1 AND owner_id = $2 RETURNING content_key
`, id, ownerID).Scan(&contentKey)
		return translateNotFound(err)
	})
	if err != nil {
		return err
	}
	// The objects go last. An object left behind by a failure here costs
	// storage; a row pointing at an object already gone costs a resource.
	d.dropObjects(ctx, append(history, contentKey))
	return nil
}

func contentKey(resourceID string) string {
	return resourceID + "/" + uuid.NewString()
}
