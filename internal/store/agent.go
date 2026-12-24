package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// A grant is the security principal. Instance is only a client-selected
// partition within it, never a credential or a trusted display name.
type Agent struct {
	access   OAuthAccess
	Instance string
}

func (a OAuthAccess) Agent(instance string) (Agent, error) {
	if instance == "" {
		instance = uuid.Nil.String()
	}
	id, err := uuid.Parse(instance)
	if err != nil || id.String() != instance {
		return Agent{}, refusal("instance must be a canonical UUID")
	}
	return Agent{access: a, Instance: instance}, nil
}

// Lock the live grant and exact access token through publication. Never
// substitute the wider grant scope for a narrowed refresh token.
func (a Agent) check(ctx context.Context, tx pgx.Tx, owner, scope string) error {
	if a.access.tokenHash == "" || !a.access.Has(scope) {
		return ErrNotFound
	}
	var ok bool
	err := tx.QueryRow(ctx, `SELECT true FROM oauth_grants g JOIN oauth_tokens t ON t.grant_id=g.id
 WHERE g.user_id=$1 AND g.id=$2 AND g.resource=$3 AND t.token_hash=$4 AND t.kind='access'
 AND g.folder_id IS NOT DISTINCT FROM NULLIF($6,'')::uuid AND (g.expires_at IS NULL OR g.expires_at>clock_timestamp()) AND t.expires_at>clock_timestamp()
 AND t.scope=$7 AND $5=ANY(string_to_array(t.scope,' ')) AND $5=ANY(string_to_array(g.scope,' '))
 FOR SHARE OF g,t`, owner, a.access.GrantID, a.access.Resource, a.access.tokenHash, scope, a.access.FolderID, a.access.Scope).Scan(&ok)
	return translateNotFound(err)
}

type Attribution struct {
	AgentID  string    `json:"agent_id"`
	Instance string    `json:"instance_id"`
	Start    int64     `json:"start"`
	End      int64     `json:"end"`
	Version  int       `json:"version"`
	At       time.Time `json:"at"`
}
type Delivery struct {
	Text      string        `json:"text"`
	Version   int           `json:"version"`
	More      bool          `json:"more"`
	Start     int64         `json:"start"`
	End       int64         `json:"end"`
	Ack       string        `json:"ack,omitempty"`
	Authors   []Attribution `json:"authors,omitempty"`
	Truncated bool          `json:"authors_truncated,omitempty"`
}

type checkpoint struct {
	Grant, Instance, ID, Generation, Previous string
	Position, End                             int64
}

var ErrProgressConflict = errors.New("progress changed, read again")

// Reading does not advance progress. A replacement requires an explicit
// resync and only acknowledging its first page replaces the old checkpoint.
func (d *Store) ReadAgentPage(ctx context.Context, owner, id string, a Agent, limit int, resync bool) (Delivery, error) {
	if !validUUIDs(owner, id) || owner == AnonymousUserID {
		return Delivery{}, ErrNotFound
	}
	if limit < 4 || limit > MaxAppendBytes {
		return Delivery{}, refusal("limit must be 4..65536 bytes")
	}
	var head Resource
	ctx = a.access.ProjectContext(ctx)
	cp := checkpoint{Grant: a.access.GrantID, Instance: a.Instance}
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		if err := a.check(ctx, tx, owner, OAuthScopeRead); err != nil {
			return err
		}
		var err error
		params := []any{owner, id, cp.Grant, cp.Instance}
		clause := projectClause(ctx, &params)
		head, err = scanResource(tx.QueryRow(ctx, `SELECT `+resourceColumns+`,r.read_generation::text,coalesce(o.generation::text,''),coalesce(o.position,0)
 FROM resources r JOIN users u ON r.owner_id=u.id
 LEFT JOIN agent_offsets o ON o.resource_id=r.id AND o.grant_id=$3 AND o.instance_id=$4
 WHERE r.owner_id=$1 AND r.id=$2 AND r.deleted_at IS NULL AND r.taken_down_at IS NULL AND u.suspended_at IS NULL`+clause, params...), &cp.Generation, &cp.Previous, &cp.Position)
		return translateNotFound(err)
	})
	if err != nil {
		return Delivery{}, err
	}
	if head.QuickShare() || head.Sealed() || !head.Editable() || head.ContentEncoding != defaultTextEncoding {
		return Delivery{}, ErrNotAppendable
	}
	cp.ID = head.ID
	start := cp.Position
	if cp.Previous != "" && cp.Previous != cp.Generation {
		if !resync {
			return Delivery{}, ErrResync
		}
		start = 0
	}
	if start > head.ContentSize {
		return Delivery{}, ErrResync
	}
	page, err := d.incrementPage(ctx, head, start, limit, "")
	if err != nil {
		return Delivery{}, err
	}
	cp.End = start + int64(len(page.Text))
	out := Delivery{Text: page.Text, Version: page.Version, More: page.More, Start: start, End: cp.End}
	if cp.End == start && (cp.Previous == "" || cp.Previous == cp.Generation) {
		return out, nil
	}
	rows, err := d.db.Query(ctx, `SELECT agent_id::text,instance_id::text,start_byte,end_byte,revision,created_at FROM append_receipts
 WHERE resource_id=$1 AND generation=$2 AND agent_id IS NOT NULL AND end_byte>$3 AND start_byte<$4 ORDER BY end_byte LIMIT 65`, cp.ID, cp.Generation, start, cp.End)
	if err != nil {
		return Delivery{}, err
	}
	out.Authors, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Attribution])
	if err != nil {
		return Delivery{}, err
	}
	if len(out.Authors) > 64 {
		out.Authors = out.Authors[:64]
		out.Truncated = true
	}
	b, err := json.Marshal(cp)
	if err != nil {
		return Delivery{}, err
	}
	raw, err := d.cipher.seal("ack:" + string(b))
	if err != nil {
		return Delivery{}, err
	}
	out.Ack = base64.RawURLEncoding.EncodeToString(raw)
	return out, nil
}

// Serialize confirmations per grant, including first-use quota checks.
// A stale acknowledgement cannot skip unseen bytes or rewind another reader.
func (d *Store) AckAgentPage(ctx context.Context, owner, id string, a Agent, token string) (int64, error) {
	if !validUUIDs(owner, id) || len(token) > 1024 {
		return 0, ErrResync
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil {
		return 0, ErrResync
	}
	plain, err := d.cipher.open(raw)
	var cp checkpoint
	if err != nil || !strings.HasPrefix(plain, "ack:") || json.Unmarshal([]byte(plain[4:]), &cp) != nil || cp.Grant != a.access.GrantID || cp.Instance != a.Instance || cp.ID != id {
		return 0, ErrResync
	}
	err = d.withTx(ctx, func(tx pgx.Tx) error {
		// Match checkProjectTx: account, grant/token, then resource. Lock
		// the grant exclusively up front so concurrent ACKs never upgrade.
		var ok bool
		if err := tx.QueryRow(ctx, "SELECT true FROM users WHERE id=$1 AND suspended_at IS NULL FOR SHARE", owner).Scan(&ok); err != nil {
			return translateNotFound(err)
		}
		if err := tx.QueryRow(ctx, "SELECT true FROM oauth_grants WHERE id=$1 AND user_id=$2 FOR UPDATE", cp.Grant, owner).Scan(&ok); err != nil {
			return translateNotFound(err)
		}
		if err := a.check(ctx, tx, owner, OAuthScopeRead); err != nil {
			return err
		}
		params := []any{owner, id}
		clause := projectClause(a.access.ProjectContext(ctx), &params)
		var generation string
		err := tx.QueryRow(ctx, `SELECT r.read_generation::text FROM resources r
 WHERE r.owner_id=$1 AND r.id=$2 AND r.deleted_at IS NULL AND r.taken_down_at IS NULL
 AND r.sealed_key IS NULL AND r.expires_at IS NULL`+clause+" FOR SHARE OF r", params...).Scan(&generation)
		if err != nil {
			return translateNotFound(err)
		}
		if generation != cp.Generation {
			return ErrResync
		}
		var pos int64
		var prev string
		err = tx.QueryRow(ctx, "SELECT generation::text,position FROM agent_offsets WHERE grant_id=$1 AND resource_id=$2 AND instance_id=$3", cp.Grant, id, cp.Instance).Scan(&prev, &pos)
		if errors.Is(err, pgx.ErrNoRows) {
			if err := tx.QueryRow(ctx, "SELECT count(*)<1024 FROM agent_offsets WHERE grant_id=$1", cp.Grant).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return refusal("consumer limit reached for this grant")
			}
		} else if err != nil {
			return err
		}
		if prev == generation && pos == cp.End {
			return nil
		}
		if prev != cp.Previous || pos != cp.Position {
			return ErrProgressConflict
		}
		_, err = tx.Exec(ctx, `INSERT INTO agent_offsets VALUES($1,$2,$3,$4,$5) ON CONFLICT(grant_id,resource_id,instance_id)
 DO UPDATE SET generation=excluded.generation,position=excluded.position`, cp.Grant, id, cp.Instance, generation, cp.End)
		return err
	})
	if err != nil {
		return 0, err
	}
	return cp.End, nil
}
