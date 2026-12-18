package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func projectGrant(t *testing.T, d *Store, u User, folder, scope string) (OAuthTokens, OAuthAccess) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	client, err := d.RegisterOAuthClient(ctx, "Project", "", []string{"https://example.test/cb"}, "", now)
	if err != nil {
		t.Fatal(err)
	}
	v, c := pkcePair()
	code, err := d.CreateOAuthCode(ctx, OAuthAuthorization{UserID: u.ID, FolderID: folder, Client: client, Scope: scope, Resource: testResource, RedirectURI: client.RedirectURIs[0], CodeChallenge: c}, now)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := d.ExchangeOAuthCode(ctx, OAuthExchange{Code: code, ClientID: client.ID, RedirectURI: client.RedirectURIs[0], Verifier: v, Resource: testResource}, now)
	if err != nil {
		t.Fatal(err)
	}
	_, access, err := d.OAuthAccessUser(ctx, tokens.AccessToken, "", now)
	if err != nil || access.FolderID != folder {
		t.Fatal("wrong folder", err)
	}
	return tokens, access
}

func TestProjectGrantLifecycle(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := context.Background()
	root, err := d.CreateFolder(ctx, u.ID, "", "root")
	if err != nil {
		t.Fatal(err)
	}
	child, err := d.CreateFolder(ctx, u.ID, root.ID, "project")
	if err != nil {
		t.Fatal(err)
	}
	tokens, a := projectGrant(t, d, u, child.ID, "read append")
	account, _ := projectGrant(t, d, u, "", "read")
	if _, err := d.RenameFolder(ctx, u.ID, child.ID, "renamed"); err != nil {
		t.Fatal(err)
	}
	refreshed, err := d.RefreshOAuthToken(ctx, tokens.RefreshToken, a.ClientID, "read", testResource, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, got, err := d.OAuthAccessUser(ctx, refreshed.AccessToken, "", time.Now()); err != nil || got.FolderID != child.ID || got.Scope != "read" {
		t.Fatal("refresh lost scope", err)
	}
	grants, err := d.ListOAuthGrants(ctx, u.ID, time.Now())
	if err != nil || len(grants) != 2 || grants[1].FolderID != child.ID {
		t.Fatal("account listing", err)
	}
	if _, _, err := d.TrashFolder(ctx, u.ID, root.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{tokens.AccessToken, refreshed.AccessToken} {
		if _, _, err := d.OAuthAccessUser(ctx, token, "", time.Now()); !errors.Is(err, ErrNotFound) {
			t.Fatal("deleted folder grant survived", err)
		}
	}
	if _, err := d.RefreshOAuthToken(ctx, refreshed.RefreshToken, a.ClientID, "", testResource, time.Now()); !errors.Is(err, ErrOAuthGrant) {
		t.Fatal(err)
	}
	if _, _, err := d.OAuthAccessUser(ctx, account.AccessToken, "", time.Now()); err != nil {
		t.Fatal(err)
	}
}
