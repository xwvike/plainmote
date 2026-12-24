package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

type projectKey struct{}

// ProjectContext carries only the authenticated grant, never a folder from
// tool arguments. Use the same boundary for lookup, pagination and mutation.
func (a OAuthAccess) ProjectContext(ctx context.Context) context.Context {
	if a.GrantID == "" {
		return ctx
	}
	return context.WithValue(ctx, projectKey{}, a)
}

func project(ctx context.Context) OAuthAccess {
	a, _ := ctx.Value(projectKey{}).(OAuthAccess)
	return a
}

// Only placeholders are interpolated. Filter before counting, limiting,
// resolving ambiguous names or grouping tags. The resource alias is r.
func projectClause(ctx context.Context, args *[]any) string {
	a := project(ctx)
	if a.GrantID == "" {
		return ""
	}
	// A token may expire or be revoked between authentication and this query.
	*args = append(*args, a.GrantID, a.tokenHash, a.Scope)
	grant := fmt.Sprintf(` FROM oauth_grants g JOIN oauth_tokens t ON t.grant_id=g.id
 WHERE g.id=$%d AND t.token_hash=$%d AND t.scope=$%d AND t.kind='access'
 AND (g.expires_at IS NULL OR g.expires_at>now()) AND t.expires_at>now()`, len(*args)-2, len(*args)-1, len(*args))
	if a.FolderID == "" {
		return " AND r.owner_id IN (SELECT g.user_id" + grant + " AND g.folder_id IS NULL)"
	}
	*args = append(*args, a.FolderID)
	return " AND (r.owner_id,r.folder_id) IN (SELECT g.user_id,project_folders(g.user_id,g.folder_id)" + grant + fmt.Sprintf(" AND g.folder_id=$%d)", len(*args))
}

// Folder and resource moves take the account lock. Check membership in a
// fresh statement after acquiring it and keep the lock through commit.
func checkProjectTx(ctx context.Context, tx pgx.Tx, owner, id, scope string) error {
	a := project(ctx)
	if a.GrantID == "" {
		return nil
	}
	var ok bool
	if err := tx.QueryRow(ctx, "SELECT true FROM users WHERE id=$1 AND suspended_at IS NULL FOR SHARE", owner).Scan(&ok); err != nil {
		return translateNotFound(err)
	}
	if err := (Agent{access: a}).check(ctx, tx, owner, scope); err != nil {
		return err
	}
	if id == "" {
		return nil
	}
	args := []any{owner, id}
	clause := projectClause(ctx, &args)
	return translateNotFound(tx.QueryRow(ctx, "SELECT true FROM resources r WHERE r.owner_id=$1 AND r.id=$2 AND "+liveResource+clause+" FOR UPDATE", args...).Scan(&ok))
}

// A project-issued public URL must not keep delivering a file moved into a
// private folder. Revoke permanently, even if the file later moves back.
func revokeDepartedLinks(ctx context.Context, tx pgx.Tx, owner string) error {
	_, err := tx.Exec(ctx, `UPDATE links l SET revoked_at=now() FROM resources r
 WHERE l.project_id IS NOT NULL AND l.revoked_at IS NULL AND r.id=l.resource_id AND r.owner_id=$1
 AND NOT EXISTS (SELECT FROM project_folders($1,l.project_id) f(id) WHERE f.id=r.folder_id)`, owner)
	return err
}

func (d *Store) revokeProjectLinks(ctx context.Context, owner, id, link string) error {
	return d.withTx(ctx, func(tx pgx.Tx) error {
		if err := checkProjectTx(ctx, tx, owner, id, OAuthScopeShare); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE links SET revoked_at=now() WHERE resource_id=$1 AND revoked_at IS NULL
 AND ($2='' OR id=NULLIF($2,'')::uuid)`, id, link)
		if err == nil && link != "" && tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return err
	})
}
