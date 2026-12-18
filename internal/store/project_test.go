package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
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

func TestProjectReadsAndMoves(t *testing.T) {
	d, u, out := testDatabase(t)
	ctx := context.Background()
	root, err := d.CreateFolder(ctx, u.ID, "", "project")
	if err != nil {
		t.Fatal(err)
	}
	_, access := projectGrant(t, d, u, root.ID, "read append")
	scoped := access.ProjectContext(ctx)
	agent, _ := access.Agent("")
	child, err := d.CreateFolder(ctx, u.ID, root.ID, "sub")
	if err != nil {
		t.Fatal(err)
	}
	in, err := d.CreateResourceWithFallbackUploadInFolder(ctx, u.ID, child.ID, "", out.Name, out.Filename, []byte("inside"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []Resource{out, in} {
		save(t, d, u, r, "second")
		if _, err := d.SetResourceTags(ctx, u.ID, r.ID, []string{"common", r.ID[:8]}); err != nil {
			t.Fatal(err)
		}
	}
	link, err := d.CreateShare(ctx, u.ID, out.ID, "private", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.ShareLinkResource(scoped, u.ID, link.Token); !errors.Is(err, ErrNotFound) {
		t.Fatal("link", err)
	}
	if _, err := d.VersionForOwner(scoped, u.ID, out.ID, 1); !errors.Is(err, ErrNotFound) {
		t.Fatal("version", err)
	}
	if v, err := d.ListVersions(scoped, u.ID, out.ID); err != nil || len(v) != 0 {
		t.Fatal("history", err)
	}
	if items, total, err := d.ListResourcesBy(scoped, u.ID, ResourceFilter{Tags: []string{"common"}}, 1, 0); err != nil || total != 1 || len(items) != 1 || items[0].ID != in.ID {
		t.Fatal("list", total, err)
	}
	if items, err := d.ResolveResources(scoped, u.ID, out.Filename); err != nil || len(items) != 1 || items[0].ID != in.ID {
		t.Fatal("names", err)
	}
	if tags, err := d.AccountTags(scoped, u.ID); err != nil || len(tags) != 2 || tags[0].Count != 1 || tags[1].Count != 1 {
		t.Fatal(tags, err)
	}
	p, err := d.ReadAgentPage(ctx, u.ID, in.ID, agent, 64, false)
	if err != nil || p.Text != "second" {
		t.Fatal(err)
	}
	if err := d.MoveFolder(ctx, u.ID, child.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AckAgentPage(ctx, u.ID, in.ID, agent, p.Ack); !errors.Is(err, ErrNotFound) {
		t.Fatal("ack", err)
	}
	if _, err := d.ReadAgentPage(ctx, u.ID, in.ID, agent, 64, false); !errors.Is(err, ErrNotFound) {
		t.Fatal("read", err)
	}
	if _, err := d.AppendAsAgent(ctx, u.ID, in.ID, uuid.NewString(), []byte("x"), 1024, agent); !errors.Is(err, ErrNotFound) {
		t.Fatal("append", err)
	}
	if _, err := d.ResourceForOwner(scoped, u.ID, in.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("lookup", err)
	}
	if err := d.MoveResource(ctx, u.ID, in.ID, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AppendAsAgent(ctx, u.ID, in.ID, uuid.NewString(), []byte("x"), 1024, agent); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AckAgentPage(ctx, u.ID, in.ID, agent, p.Ack); err != nil {
		t.Fatal(err)
	}
}
