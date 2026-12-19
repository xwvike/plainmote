package store

import (
	"context"
	"errors"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func writableText(filename, typ, encoding string) bool {
	return encoding == defaultTextEncoding && TextLike(typ) && (path.Ext(filename) == "" || TextFilename(filename))
}

func (r Resource) ShareWritable() bool {
	return r.OwnerID != AnonymousUserID && !r.Trashed() && !r.Sealed() && !r.QuickShare() && !r.TakenDown && r.ContentKey != "" && writableText(r.Filename, r.ContentType, r.ContentEncoding)
}

func (h currentContent) checkPermission(owner, permission string) error {
	switch permission {
	case "", "read":
		return nil
	case "append", "edit":
		if owner != AnonymousUserID && !h.TakenDown && !h.Sealed && !h.QuickShare && h.Key != "" && writableText(h.Filename, h.Type, h.Encoding) {
			return nil
		}
	}
	return ErrNotAppendable
}

type shareWrite struct {
	author           string
	id, hash, action string
	meta             RequestMeta
	matches          func(Resource) bool
	resource         Resource
}

// Check before preparing objects, then repeat under the account and resource
// locks. Only a receipt replay may succeed after spending the last use.
const writeTarget = `SELECT ` + resourceColumns + `,l.id FROM links l
 JOIN resources r ON r.id=l.resource_id JOIN users u ON u.id=r.owner_id
 WHERE l.token_hash=$1 AND (l.permission='edit' OR (l.permission='append' AND $2='append'))
 AND l.revoked_at IS NULL AND (l.expires_at IS NULL OR l.expires_at>clock_timestamp())
 AND u.suspended_at IS NULL`

func (d *Store) shareTarget(ctx context.Context, token, action string, meta RequestMeta) (*shareWrite, error) {
	s := &shareWrite{hash: hashToken(token), action: action, meta: meta}
	r, err := scanResource(d.db.QueryRow(ctx, writeTarget+" AND ($2='append' OR l.max_uses=0 OR l.used_count<l.max_uses)", s.hash, action), &s.id)
	if err != nil {
		return nil, translateNotFound(err)
	}
	if !r.ShareWritable() {
		return nil, ErrNotFound
	}
	s.resource = r
	return s, nil
}

func (s *shareWrite) lock(ctx context.Context, tx pgx.Tx) error {
	var id string
	r, err := scanResource(tx.QueryRow(ctx, writeTarget+" FOR UPDATE OF l", s.hash, s.action), &id)
	if err != nil {
		return translateNotFound(err)
	}
	if id != s.id || r.ID != s.resource.ID || r.OwnerID != s.resource.OwnerID || !r.ShareWritable() {
		return ErrNotFound
	}
	if s.matches != nil && !s.matches(r) {
		return ErrVersionConflict
	}
	s.resource = r
	return nil
}

func (s *shareWrite) authorize(ctx context.Context, tx pgx.Tx) (string, error) {
	if err := s.lock(ctx, tx); err != nil {
		return "", err
	}
	identity := ":share:" + s.id
	if s.author != "" {
		identity += ":author:" + s.author
	}
	return identity, nil
}

func (*shareWrite) protectHistory() bool { return true }

func (s *shareWrite) prepare(ctx context.Context, tx pgx.Tx, head currentContent, at time.Time, data []byte) ([]byte, error) {
	if err := s.spend(ctx, tx, head, head.Version+1); err != nil {
		return nil, err
	}
	return s.entry(data, at), nil
}

var ErrShareWriteReserved = errors.New("resource reserved for another writer")

func (s *shareWrite) spend(ctx context.Context, tx pgx.Tx, head currentContent, version int) error {
	// An edit link cannot take over an assignment, even between leases.
	if head.Assigned {
		return ErrShareWriteReserved
	}
	var name string
	err := tx.QueryRow(ctx, `UPDATE links SET used_count=used_count+1,last_used_at=clock_timestamp()
 WHERE id=$1 AND (max_uses=0 OR used_count<max_uses)
 AND (expires_at IS NULL OR expires_at>clock_timestamp()) RETURNING name`, s.id).Scan(&name)
	if err != nil {
		return translateNotFound(err)
	}
	r := s.resource
	return insertAccessTx(ctx, tx, AccessEvent{ID: uuid.NewString(), OwnerID: r.OwnerID, ResourceID: r.ID, ResourceName: r.Name, ResourceFile: r.Filename, LinkID: s.id, LinkName: name, Outcome: OutcomeSuccess, Status: httpStatusOK, Detail: "share " + s.action, Version: version, Answered: true}, s.meta, time.Now().UTC())
}

// Self-reported display names never grant authority. Keep control
// characters and Markdown delimiters out of the inline code span.
var shareAuthorName = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{M}\p{N} ._-]{0,47}$`)

var ErrInvalidShareAuthor = refusal("invalid append author")

func (s *shareWrite) entry(body []byte, at time.Time) []byte {
	source := "link #" + contentSHA256([]byte(s.id))[:8]
	for _, client := range []string{"curl", "Wget", "HTTPie", "python-requests", "Go-http-client"} {
		if strings.HasPrefix(s.meta.UserAgent, client+"/") {
			source += " · " + client
			break
		}
	}
	// A blank line keeps Markdown from interpreting the rule as a heading.
	header := "\n\n---\n\n> "
	if s.author != "" {
		header += "`@" + s.author + "` · "
	}
	header += at.UTC().Format("2006-01-02 15:04:05 UTC") + " · " + source + "\n\n"
	return append([]byte(header), body...)
}

func (d *Store) AppendShared(ctx context.Context, token, requestID, author string, data []byte, maxContent int64, meta RequestMeta) (AppendResult, error) {
	if author != "" && !shareAuthorName.MatchString(author) {
		return AppendResult{}, ErrInvalidShareAuthor
	}
	s, err := d.shareTarget(ctx, token, "append", meta)
	if err != nil {
		return AppendResult{}, err
	}
	s.author = author
	return d.appendResource(ctx, s.resource.OwnerID, s.resource.ID, requestID, data, maxContent, s)
}

// EditShared replaces only the body, never the resource metadata or link terms.
func (d *Store) EditShared(ctx context.Context, token string, matches func(Resource) bool, data []byte, maxContent int64, meta RequestMeta) (SaveResult, error) {
	if int64(len(data)) > maxContent || len(data) > maxAppendDocument {
		return SaveResult{}, ErrAppendLimit
	}
	if len(data) == 0 || !utf8.Valid(data) || !likelyText(string(data)) {
		return SaveResult{}, ErrNotAppendable
	}
	s, err := d.shareTarget(ctx, token, "edit", meta)
	if err != nil {
		return SaveResult{}, err
	}
	r := s.resource
	s.matches = matches
	if matches != nil && !matches(r) {
		return SaveResult{}, ErrVersionConflict
	}
	edit := ResourceEdit{Name: r.Name, Filename: r.Filename, Content: data, ContentEncoding: defaultTextEncoding, BaseVersion: r.Version, share: s}
	for {
		result, err := d.saveResource(ctx, r.OwnerID, r.ID, s.resource, edit, true)
		if !errors.Is(err, errMetadataChanged) {
			return result, err
		}
		// shareWrite.lock refreshed s.resource and rechecked the validator.
		// Only a physical move of the same logical snapshot reaches here.
	}
}

// A link handed out while the resource is binary must not silently regain
// write access when the owner later restores a text version.
func downgradeNonTextLinks(ctx context.Context, tx pgx.Tx, id, filename, typ, encoding string) error {
	if writableText(filename, typ, encoding) {
		return nil
	}
	_, err := tx.Exec(ctx, "UPDATE links SET permission='read' WHERE resource_id=$1 AND permission<>'read'", id)
	return err
}
