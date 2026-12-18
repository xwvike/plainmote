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
	if a.FolderID == "" {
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
	if a.FolderID == "" {
		return ""
	}
	*args = append(*args, a.FolderID, a.GrantID)
	return fmt.Sprintf(` AND (r.owner_id,r.folder_id) IN (SELECT g.user_id,project_folders(g.user_id,g.folder_id)
 FROM oauth_grants g WHERE g.folder_id=$%d AND g.id=$%d AND g.expires_at>now())`, len(*args)-1, len(*args))
}

// Folder and resource moves take the account lock. Check membership in a
// fresh statement after acquiring it and keep the lock through commit.
func checkProjectTx(ctx context.Context, tx pgx.Tx, owner, id, scope string) error {
	a := project(ctx)
	if a.FolderID == "" {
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
