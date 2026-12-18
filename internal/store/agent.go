package store

import (
	"context"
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
 AND g.expires_at>clock_timestamp() AND t.expires_at>clock_timestamp()
 AND $5=ANY(string_to_array(t.scope,' ')) AND $5=ANY(string_to_array(g.scope,' '))
 FOR SHARE OF g,t`, owner, a.access.GrantID, a.access.Resource, a.access.tokenHash, scope).Scan(&ok)
	return translateNotFound(err)
}
