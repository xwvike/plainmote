package store

import (
	"errors"
	"testing"
	"time"
)

func TestMCPShareScopeAndExpiry(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	a := testAgent(t, d, u, "read share")
	scoped := a.access.ProjectContext(ctx)
	link, err := d.CreateShare(ctx, u.ID, r.ID, "limited", time.Hour, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.MCPActiveShares(ctx, u.ID, r.ID, "", 1); !errors.Is(err, ErrNotFound) {
		t.Fatal("missing grant", err)
	}
	if _, err := d.db.Exec(ctx, "UPDATE links SET token_ciphertext='x' WHERE id=$1", link.ID); err != nil {
		t.Fatal(err)
	}
	links, count, err := d.MCPActiveShares(scoped, u.ID, r.ID, "", 1)
	if err != nil || count != 1 || len(links) != 1 || links[0].LinkID != link.ID || links[0].UsedCount != 0 {
		t.Fatal("credential-free listing", err)
	}
	if _, err := d.db.Exec(ctx, "UPDATE links SET expires_at=now()-interval '1 second' WHERE id=$1", link.ID); err != nil {
		t.Fatal(err)
	}
	links, count, err = d.MCPActiveShares(scoped, u.ID, r.ID, "", 1)
	if err != nil || count != 0 || len(links) != 0 {
		t.Fatal("expired", err)
	}
	if err := d.RevokeOAuthGrant(ctx, u.ID, a.access.GrantID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.MCPActiveShares(scoped, u.ID, r.ID, "", 1); !errors.Is(err, ErrNotFound) {
		t.Fatal("revoked grant", err)
	}
}
