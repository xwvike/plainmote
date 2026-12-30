package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const maxShareTTL = 365 * 24 * time.Hour

type Link struct {
	Permission string
	ID         string
	ResourceID string
	Name       string
	Token      string
	MaxUses    int
	UsedCount  int
	ExpiresAt  *time.Time
	RevokedAt  *time.Time
	LastUsedAt *time.Time
	CreatedAt  time.Time
	// CreatedByApp names the MCP app that made the link, or is empty.
	CreatedByApp string
	// TermsAt is when the current expiry and use limit were set: the link's
	// creation, or the last change to its terms. ExpiresAt counts from here.
	TermsAt time.Time
	// Unreadable marks a link whose stored token no longer decrypts with the
	// configured key. Delivery looks links up by hash and never decrypts, so
	// the link still works for whoever holds the address; only its owner can
	// no longer see what that address is.
	Unreadable bool
	// SealedKey and OwnerKey are set on a link to an encrypted resource: the
	// content key wrapped by the link key, and the link key wrapped by the
	// account key - or, on a link opened by a code, the content key wrapped
	// by the key the code derives, behind its salt, and the code wrapped by
	// the account key.
	SealedKey []byte
	OwnerKey  []byte
}

// CodeLink reports a link to an encrypted resource that its recipient opens
// with a code rather than with a key in the address.
func (l Link) CodeLink() bool { return len(l.SealedKey) == sealedCodeKeyBytes }

// errTokenUnreadable is a stored token that the configured key cannot open -
// almost always PLAINMOTE_TOKEN_KEY having been changed or restored wrongly.
var errTokenUnreadable = errors.New("share token cannot be decrypted with the configured key")

func (l Link) Live(now time.Time) bool {
	switch {
	case l.RevokedAt != nil:
		return false
	case l.ExpiresAt != nil && !now.Before(*l.ExpiresAt):
		return false
	case l.MaxUses > 0 && l.UsedCount >= l.MaxUses:
		return false
	}
	return true
}

func (l Link) Never() bool { return l.ExpiresAt == nil }

// Ending says why a link stopped working and when: "revoked", "expired" or
// "exhausted", whichever came first. A live link has no ending and returns "".
func (l Link) Ending(now time.Time) (string, time.Time) {
	reason, at := "", time.Time{}
	consider := func(r string, t *time.Time) {
		if t != nil && !t.After(now) && (reason == "" || t.Before(at)) {
			reason, at = r, *t
		}
	}
	consider("revoked", l.RevokedAt)
	consider("expired", l.ExpiresAt)
	if l.MaxUses > 0 && l.UsedCount >= l.MaxUses {
		consider("exhausted", l.LastUsedAt)
	}
	return reason, at
}

func (d *Store) insertLink(ctx context.Context, q storeQuerier, link *Link, now time.Time) error {
	token, err := generateToken()
	if err != nil {
		return err
	}
	ciphertext, err := d.cipher.seal(token)
	if err != nil {
		return err
	}
	// A link to an encrypted resource comes with the id its keys were
	// bound to; every other link is given one here.
	if link.ID == "" {
		link.ID = uuid.NewString()
	}
	if link.Permission == "" {
		link.Permission = "read"
	}
	link.Token = token
	link.CreatedAt = now
	link.TermsAt = now
	_, err = q.Exec(ctx, `
INSERT INTO links(
  id, resource_id, name, token_ciphertext, token_hash, max_uses, used_count,
  expires_at, revoked_at, last_used_at, created_at, sealed_key, owner_key, created_by_app, permission
)
VALUES($1, $2, $3, $4, $5, $6, 0, $7, NULL, NULL, $8, $9, $10, $11, $12)
`, link.ID, link.ResourceID, link.Name, ciphertext, hashToken(token), link.MaxUses, link.ExpiresAt, now, link.SealedKey, link.OwnerKey, link.CreatedByApp, link.Permission)
	if err != nil {
		return fmt.Errorf("create link: %w", err)
	}
	if root := project(ctx).FolderID; root != "" {
		_, err := q.Exec(ctx, "UPDATE links SET project_id=$1 WHERE id=$2", root, link.ID)
		return err
	}
	return nil
}

const linkColumns = `id, resource_id, name, token_ciphertext, max_uses, used_count, expires_at, revoked_at, last_used_at, created_at, COALESCE(terms_at, created_at), sealed_key, owner_key, created_by_app, permission`

type rowScanner interface{ Scan(...any) error }

func timePointer(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	t := value.Time
	return &t
}

func (d *Store) scanLink(row rowScanner) (Link, error) {
	var link Link
	var ciphertext []byte
	var expires, revoked, lastUsed pgtype.Timestamptz
	if err := row.Scan(
		&link.ID, &link.ResourceID, &link.Name, &ciphertext, &link.MaxUses,
		&link.UsedCount, &expires, &revoked, &lastUsed, &link.CreatedAt, &link.TermsAt, &link.SealedKey, &link.OwnerKey, &link.CreatedByApp, &link.Permission,
	); err != nil {
		return Link{}, err
	}
	link.ExpiresAt = timePointer(expires)
	link.RevokedAt = timePointer(revoked)
	link.LastUsedAt = timePointer(lastUsed)
	token, err := d.cipher.open(ciphertext)
	if err != nil {
		// Everything but the token is still returned, so a caller that can
		// live without the address - a list the owner revokes from - can keep
		// the row instead of failing the page it is on.
		link.Unreadable = true
		return link, fmt.Errorf("%w: link %s: %v", errTokenUnreadable, link.ID, err)
	}
	link.Token = token
	return link, nil
}

func (d *Store) assertOwnsResource(ctx context.Context, ownerID, resourceID string) error {
	if !validUUIDs(ownerID, resourceID) {
		return ErrNotFound
	}
	args := []any{resourceID, ownerID}
	var found string
	err := d.db.QueryRow(ctx, `SELECT r.id FROM resources r WHERE r.id = $1 AND r.owner_id = $2 AND `+liveResource+projectClause(ctx, &args), args...).Scan(&found)
	return translateNotFound(err)
}

func validateShareTerms(ttl time.Duration, maxUses int) error {
	if ttl < 0 {
		return refusal("存活时长不能为负")
	}
	if ttl > maxShareTTL {
		return refusal("存活时长最长一年，如需更久请选择「永不过期」")
	}
	if maxUses < 0 {
		return refusal("使用次数不能为负")
	}
	return nil
}

func shareExpiry(now time.Time, ttl time.Duration) *time.Time {
	if ttl <= 0 {
		return nil
	}
	deadline := now.Add(ttl)
	return &deadline
}

// ErrTakenDown refuses a new link for a resource the operator took down.
var ErrTakenDown = refusal("此资源已被下架，不能创建分享链接")

func (d *Store) CreateShare(ctx context.Context, ownerID, resourceID, name string, ttl time.Duration, maxUses int) (Link, error) {
	return d.CreateAppShare(ctx, ownerID, resourceID, name, ttl, maxUses, "")
}

// CreateAppShare makes a link as CreateShare does, recording the MCP app
// that asked for it so its owner can tell it apart.
func (d *Store) CreateAppShare(ctx context.Context, ownerID, resourceID, name string, ttl time.Duration, maxUses int, app string) (Link, error) {
	return d.createShare(ctx, ownerID, resourceID, name, ttl, maxUses, app, "read")
}

func (d *Store) CreateShareWithPermission(ctx context.Context, ownerID, resourceID, name string, ttl time.Duration, maxUses int, permission string) (Link, error) {
	return d.createShare(ctx, ownerID, resourceID, name, ttl, maxUses, "", permission)
}

func (d *Store) createShare(ctx context.Context, ownerID, resourceID, name string, ttl time.Duration, maxUses int, app, permission string) (Link, error) {
	if !validUUIDs(ownerID, resourceID) {
		return Link{}, ErrNotFound
	}
	if err := validateShareTerms(ttl, maxUses); err != nil {
		return Link{}, err
	}
	var link Link
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		if err := checkProjectTx(ctx, tx, ownerID, resourceID); err != nil {
			return err
		}
		now := time.Now().UTC()
		link = Link{ResourceID: resourceID, Name: name, MaxUses: maxUses, ExpiresAt: shareExpiry(now, ttl), CreatedByApp: oauthText(app)}
		var takenDown, quick, sealed bool
		var head currentContent
		if err := tx.QueryRow(ctx, `
SELECT taken_down_at IS NOT NULL, expires_at IS NOT NULL, sealed_key IS NOT NULL,
       content_key, filename, content_type, content_encoding
FROM resources
WHERE id = $1 AND owner_id = $2 AND deleted_at IS NULL AND (expires_at IS NULL OR expires_at > $3)
FOR UPDATE
`, resourceID, ownerID, now).Scan(&takenDown, &quick, &sealed, &head.Key, &head.Filename, &head.Type, &head.Encoding); err != nil {
			return translateNotFound(err)
		}
		// Its link needs a key only the browser can make.
		if sealed {
			return errSealedNeedsKey
		}
		if takenDown {
			return ErrTakenDown
		}
		// A quick share has the one link it was made with; another would outlive
		// what it points at.
		if quick {
			return errQuickShareReadOnly
		}
		if err := head.checkPermission(ownerID, permission); err != nil {
			return err
		}
		link.Permission = permission
		return d.insertLink(ctx, tx, &link, now)
	})
	return link, err
}

func (d *Store) UpdateShare(ctx context.Context, ownerID, resourceID, linkID, name string, ttl time.Duration, maxUses int) error {
	return d.UpdateSharePermission(ctx, ownerID, resourceID, linkID, name, ttl, maxUses, "")
}

func (d *Store) UpdateSharePermission(ctx context.Context, ownerID, resourceID, linkID, name string, ttl time.Duration, maxUses int, permission string) error {
	if !validUUIDs(ownerID, resourceID, linkID) {
		return ErrNotFound
	}
	if err := validateShareTerms(ttl, maxUses); err != nil {
		return err
	}
	return d.withTx(ctx, func(tx pgx.Tx) error {
		head, err := lockContentTx(ctx, tx, ownerID, resourceID)
		if err != nil {
			return err
		}
		if head.QuickShare {
			return errQuickShareReadOnly
		}
		if err := head.checkPermission(ownerID, permission); err != nil {
			return err
		}
		now := time.Now().UTC()
		tag, err := tx.Exec(ctx, `
UPDATE links
SET name = $1, max_uses = $2, expires_at = $3, used_count = 0, terms_at = $4, permission = COALESCE(NULLIF($7,''),permission)
WHERE id = $5 AND resource_id = $6 AND revoked_at IS NULL
`, name, maxUses, shareExpiry(now, ttl), now, linkID, resourceID, permission)
		if err != nil {
			return fmt.Errorf("update share: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (d *Store) RevokeLink(ctx context.Context, ownerID, resourceID, linkID string) error {
	if err := d.assertOwnsResource(ctx, ownerID, resourceID); err != nil {
		return err
	}
	if !validUUIDs(linkID) {
		return ErrNotFound
	}
	if project(ctx).GrantID != "" {
		return d.revokeProjectLinks(ctx, ownerID, resourceID, linkID)
	}
	tag, err := d.db.Exec(ctx, `
UPDATE links SET revoked_at = $1
WHERE id = $2 AND resource_id = $3 AND revoked_at IS NULL
`, time.Now().UTC(), linkID, resourceID)
	if err != nil {
		return fmt.Errorf("revoke link: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteEndedLink removes a link that no longer works - revoked, expired or
// used up - from the resource. A live link has to be revoked first, so this
// can never cut off someone who is still meant to have access. Its access
// history stays: the log keeps the link's name and loses only the reference.
func (d *Store) DeleteEndedLink(ctx context.Context, ownerID, resourceID, linkID string, now time.Time) error {
	if err := d.assertOwnsResource(ctx, ownerID, resourceID); err != nil {
		return err
	}
	if !validUUIDs(linkID) {
		return ErrNotFound
	}
	tag, err := d.db.Exec(ctx, `
DELETE FROM links
WHERE id = $1 AND resource_id = $2
  AND (revoked_at IS NOT NULL
    OR (expires_at IS NOT NULL AND expires_at <= $3)
    OR (max_uses > 0 AND used_count >= max_uses))
`, linkID, resourceID, now)
	if err != nil {
		return fmt.Errorf("delete link: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RevokeMCPLinks accepts a link UUID or delivery token. Only nil selects all.
// Lock the resource and recheck the grant before distinguishing a retry from
// an unknown link. Never fetch or decrypt other links to resolve a URL.
func (d *Store) RevokeMCPLinks(ctx context.Context, owner, resource string, target *string) (string, int64, error) {
	if project(ctx).GrantID == "" || resource == "" {
		return "", 0, ErrNotFound
	}
	var id string
	var count int64
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		if err := checkProjectTx(ctx, tx, owner, resource); err != nil {
			return err
		}
		var encrypted bool
		if err := tx.QueryRow(ctx, `SELECT sealed_key IS NOT NULL OR content_type IN ($2,$3) FROM resources WHERE id=$1`,
			resource, SealedContentType, EncryptedContentType).Scan(&encrypted); err != nil {
			return translateNotFound(err)
		}
		if encrypted {
			return ErrEncryptedResource
		}
		if target != nil {
			query := `SELECT id FROM links WHERE resource_id=$1 AND id=$2`
			arg := *target
			if ValidShareToken(arg) {
				query = `SELECT id FROM links WHERE resource_id=$1 AND token_hash=$2`
				arg = hashToken(arg)
			} else if uuid.Validate(arg) != nil {
				return ErrNotFound
			}
			if err := tx.QueryRow(ctx, query, resource, arg).Scan(&id); err != nil {
				return translateNotFound(err)
			}
		}
		return tx.QueryRow(ctx, `WITH changed AS (
    UPDATE links SET revoked_at=now() WHERE resource_id=$1 AND revoked_at IS NULL
      AND ($2='' OR id=NULLIF($2,'')::uuid)
    RETURNING expires_at,max_uses,used_count
  ) SELECT count(*) FROM changed WHERE (expires_at IS NULL OR expires_at>now())
    AND (max_uses=0 OR used_count<max_uses)`, resource, id).Scan(&count)
	})
	return id, count, err
}

func (d *Store) RevokeShares(ctx context.Context, ownerID, resourceID string) error {
	if err := d.assertOwnsResource(ctx, ownerID, resourceID); err != nil {
		return err
	}
	if project(ctx).GrantID != "" {
		return d.revokeProjectLinks(ctx, ownerID, resourceID, "")
	}
	_, err := d.db.Exec(ctx, `
UPDATE links SET revoked_at = $1
WHERE resource_id = $2 AND revoked_at IS NULL
`, time.Now().UTC(), resourceID)
	if err != nil {
		return fmt.Errorf("revoke shares: %w", err)
	}
	return nil
}

func (d *Store) ListShares(ctx context.Context, ownerID, resourceID string, now time.Time) ([]Link, error) {
	if err := d.assertOwnsResource(ctx, ownerID, resourceID); err != nil {
		return nil, err
	}
	params := []any{resourceID, now}
	clause := ""
	if project(ctx).GrantID != "" {
		clause = " AND EXISTS(SELECT FROM resources r WHERE r.id=links.resource_id" + projectClause(ctx, &params) + ")"
	}
	rows, err := d.db.Query(ctx, `SELECT `+linkColumns+` FROM links
WHERE resource_id = $1 AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > $2)`+clause+`
ORDER BY created_at DESC, id DESC`, params...)
	if err != nil {
		return nil, err
	}
	return d.collectLinks(rows, func(link Link) bool { return link.Live(now) })
}

// ListEndedShares returns the links of a resource that stopped working since
// the given time - revoked, expired or used up - most recently ended first,
// at most limit of them. The owner sees what just went dead next to what is
// still live; older ones stay in the access history.
func (d *Store) ListEndedShares(ctx context.Context, ownerID, resourceID string, now, since time.Time, limit int) ([]Link, error) {
	if err := d.assertOwnsResource(ctx, ownerID, resourceID); err != nil {
		return nil, err
	}
	rows, err := d.db.Query(ctx, `
WITH ended AS (
  SELECT *, LEAST(
    revoked_at,
    CASE WHEN expires_at <= $2 THEN expires_at END,
    CASE WHEN max_uses > 0 AND used_count >= max_uses THEN last_used_at END
  ) AS ended_at
  FROM links WHERE resource_id = $1
)
SELECT `+linkColumns+` FROM ended
WHERE ended_at IS NOT NULL AND ended_at <= $2 AND ended_at >= $3
ORDER BY ended_at DESC, id DESC
LIMIT $4`, resourceID, now, since, limit)
	if err != nil {
		return nil, err
	}
	return d.collectLinks(rows, func(link Link) bool { return !link.Live(now) })
}

func (d *Store) collectLinks(rows pgx.Rows, keep func(Link) bool) ([]Link, error) {
	defer rows.Close()
	links := make([]Link, 0)
	for rows.Next() {
		link, err := d.scanLink(rows)
		if errors.Is(err, errTokenUnreadable) {
			// One undecryptable row used to fail the whole resource page. The
			// link still works for its holder and has to stay revocable, so it
			// is listed without an address and the cause goes to the log.
			fmt.Fprintf(os.Stderr, "list shares: %v\n", err)
			err = nil
		}
		if err != nil {
			return nil, err
		}
		if keep(link) {
			links = append(links, link)
		}
	}
	return links, rows.Err()
}

// Answer is how a use will be answered when the resource alone settles it,
// before any content is read: a 304, or the headers of a HEAD. The zero
// Answer is a delivery of the content.
type Answer struct {
	Status int
	Detail string
}

func (d *Store) ConsumeToken(ctx context.Context, token string, meta RequestMeta, now time.Time) (ConsumeResult, error) {
	return d.ConsumeTokenAnswering(ctx, token, meta, now, nil)
}

// ConsumeTokenAnswering spends one use of a link and records it. answer,
// given the resource, says whether the use sends no content; such a use is
// recorded as answered and may fold into the caller's earlier row, so there
// is no row of its own for the delivery to amend.
func (d *Store) ConsumeTokenAnswering(ctx context.Context, token string, meta RequestMeta, now time.Time, answer func(Resource) Answer) (result ConsumeResult, err error) {
	hash := hashToken(token)
	err = d.withTx(ctx, func(tx pgx.Tx) error {
		var linkID, linkName, resourceID string
		// A link delivers only while its resource is up and its owner is not
		// suspended; otherwise nothing is spent and the refusal says why.
		err := tx.QueryRow(ctx, `
UPDATE links l
SET used_count = l.used_count + 1, last_used_at = $1
FROM resources r JOIN users u ON u.id = r.owner_id
WHERE l.token_hash = $2
  AND r.id = l.resource_id
  AND r.deleted_at IS NULL
  AND r.taken_down_at IS NULL
  AND (r.expires_at IS NULL OR r.expires_at > $1)
  AND u.suspended_at IS NULL
  AND l.revoked_at IS NULL
  AND (l.expires_at IS NULL OR l.expires_at > $1)
  AND (l.max_uses = 0 OR l.used_count < l.max_uses)
RETURNING l.id, l.resource_id, l.name, l.sealed_key, l.permission
`, now, hash).Scan(&linkID, &resourceID, &linkName, &result.LinkSealedKey, &result.Permission)
		if errors.Is(err, pgx.ErrNoRows) {
			return d.recordRefusalTx(ctx, tx, hash, meta, now, &result)
		}
		if err != nil {
			return err
		}
		resource, err := resourceByIDTx(ctx, tx, resourceID)
		if err != nil {
			return err
		}
		// The use and its record are one write: a use is never spent without
		// a row saying who spent it, and the caller sends nothing until both
		// are committed. Whatever later goes wrong with the delivery is then
		// a correction to an existing row, never a row that failed to appear.
		event := AccessEvent{
			ID: uuid.NewString(), OwnerID: resource.OwnerID, ResourceID: resource.ID,
			ResourceName: resource.Name, ResourceFile: resource.Filename,
			LinkID: linkID, LinkName: linkName,
			Outcome: OutcomeSuccess, Status: httpStatusOK, Detail: "link accepted",
			Version: resource.Version,
		}
		if answer != nil {
			if reply := answer(resource); reply.Status != 0 {
				event.Status, event.Detail, event.Answered = reply.Status, reply.Detail, true
			}
		}
		if err := insertAccessTx(ctx, tx, event, meta, now); err != nil {
			return err
		}
		result.Resource = resource
		result.LinkID = linkID
		result.LinkName = linkName
		if !event.Answered {
			result.AccessID = event.ID
		}
		result.Allowed = true
		result.Reason = OutcomeSuccess
		return nil
	})
	if err != nil {
		return ConsumeResult{}, err
	}
	return result, nil
}

func (d *Store) recordRefusalTx(ctx context.Context, tx pgx.Tx, hash string, meta RequestMeta, now time.Time, result *ConsumeResult) error {
	var linkID, resourceID, name, ownerID, resourceName, resourceFile string
	var expires, revoked, resourceExpires pgtype.Timestamptz
	var maxUses, usedCount int
	var takenDown, suspended bool
	// The resource comes along so the refusal is recorded against an owner and
	// keeps the name it was reached under. The join is inner because a link
	// cannot outlive its resource - links cascade with it - and a row that
	// somehow did would have nothing to serve, so reading it as an unissued
	// token is the honest answer.
	err := tx.QueryRow(ctx, `
SELECT l.id, l.resource_id, l.name, l.expires_at, l.revoked_at, l.max_uses, l.used_count,
       r.owner_id, r.name, r.filename, r.expires_at, r.taken_down_at IS NOT NULL, u.suspended_at IS NOT NULL
FROM links l
JOIN resources r ON r.id = l.resource_id
JOIN users u ON u.id = r.owner_id
WHERE l.token_hash = $1 AND r.deleted_at IS NULL
`, hash).Scan(&linkID, &resourceID, &name, &expires, &revoked, &maxUses, &usedCount,
		&ownerID, &resourceName, &resourceFile, &resourceExpires, &takenDown, &suspended)
	if errors.Is(err, pgx.ErrNoRows) {
		result.Reason = ReasonInvalid
		return nil
	}
	if err != nil {
		return err
	}
	result.LinkID = linkID
	result.LinkName = name
	reason, detail := OutcomeExhausted, "link is used up"
	switch {
	case takenDown:
		reason, detail = OutcomeTakenDown, "resource was taken down"
	case suspended:
		reason, detail = OutcomeSuspended, "owner is suspended"
	case revoked.Valid:
		reason, detail = OutcomeRevoked, "link was revoked"
	case (expires.Valid && !now.Before(expires.Time)) || (resourceExpires.Valid && !now.Before(resourceExpires.Time)):
		reason, detail = OutcomeExpired, "link expired"
	}
	result.Reason = reason
	return insertAccessTx(ctx, tx, AccessEvent{
		OwnerID: ownerID, ResourceID: resourceID, ResourceName: resourceName, ResourceFile: resourceFile,
		LinkID: linkID, LinkName: result.LinkName,
		Outcome: reason, Status: httpStatusUnauthorized, Detail: detail,
	}, meta, now)
}

func resourceByIDTx(ctx context.Context, tx pgx.Tx, id string) (Resource, error) {
	return scanResource(tx.QueryRow(ctx, `SELECT `+resourceColumns+` FROM resources r WHERE r.id = $1`, id))
}

// Presentations a browser can be given in place of the bytes.
const (
	ShellNone      = ""
	ShellMedia     = "media"
	ShellEncrypted = "encrypted"
)

// ShareShell only selects the browser presentation: the media player for audio
// and video, the decryption page for an encrypted share, or none. It grants no
// access to content - the page's full-body GET must still pass ConsumeToken -
// and says nothing about whether the link is still valid.
func (d *Store) ShareShell(ctx context.Context, token string) (string, error) {
	var shell string
	err := d.db.QueryRow(ctx, `
SELECT CASE
  WHEN r.content_type = $2 OR r.sealed_key IS NOT NULL THEN 'encrypted'
  WHEN r.content_type LIKE 'audio/%' OR r.content_type LIKE 'video/%' THEN 'media'
  ELSE '' END
FROM links l JOIN resources r ON r.id = l.resource_id JOIN users u ON u.id = r.owner_id
WHERE l.token_hash = $1 AND r.deleted_at IS NULL AND r.taken_down_at IS NULL AND (r.expires_at IS NULL OR r.expires_at > now()) AND u.suspended_at IS NULL`, hashToken(token), EncryptedContentType).Scan(&shell)
	if errors.Is(err, pgx.ErrNoRows) {
		return ShellNone, nil
	}
	return shell, err
}
