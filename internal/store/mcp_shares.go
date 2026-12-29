package store

import (
	"context"
	"time"
)

// MCPShare contains only management metadata. Never load the encrypted
// address, token hash or wrapped keys when listing shares for a client.
type MCPShare struct {
	LinkID     string     `json:"link_id"`
	Name       string     `json:"name,omitempty"`
	Permission string     `json:"permission"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	MaxUses    int        `json:"max_uses"`
	UsedCount  int        `json:"used_count"`
}

// MCPActiveShares checks live membership, counts and pages in one snapshot.
// Use the link ID as a stable cursor even if the previous page is revoked.
func (d *Store) MCPActiveShares(ctx context.Context, owner, id, after string, limit int) ([]MCPShare, int, error) {
	if project(ctx).GrantID == "" || !validUUIDs(owner, id) || (after != "" && !validUUIDs(after)) || limit < 1 || limit > 51 {
		return nil, 0, ErrNotFound
	}
	args := []any{owner, id, after, limit, SealedContentType, EncryptedContentType}
	scope := projectClause(ctx, &args)
	var links []MCPShare
	var count int
	err := d.db.QueryRow(ctx, `WITH target AS (
 SELECT r.id FROM resources r JOIN users u ON u.id=r.owner_id
 WHERE r.owner_id=$1 AND r.id=$2 AND u.suspended_at IS NULL AND r.taken_down_at IS NULL
 AND r.sealed_key IS NULL AND r.content_type NOT IN ($5,$6) AND `+liveResource+scope+`
), active AS (
 SELECT l.id AS link_id, left(l.name,100) AS name, l.permission, l.created_at, l.expires_at, l.max_uses, l.used_count
 FROM links l JOIN target t ON t.id=l.resource_id
 WHERE l.revoked_at IS NULL AND (l.expires_at IS NULL OR l.expires_at>now())
 AND (l.max_uses=0 OR l.used_count<l.max_uses)
)
SELECT (SELECT count(*) FROM active),
 COALESCE((SELECT jsonb_agg(p ORDER BY p.link_id) FROM (
   SELECT * FROM active WHERE $3='' OR link_id>NULLIF($3,'')::uuid ORDER BY link_id LIMIT $4
 ) p),'[]'::jsonb)
FROM target`, args...).Scan(&count, &links)
	if err != nil {
		return nil, 0, translateNotFound(err)
	}
	return links, count, nil
}
