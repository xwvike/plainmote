package store

import (
	"context"
	"errors"
	"slices"
	"sync"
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
	if _, got, err := d.OAuthAccessUser(ctx, refreshed.AccessToken, "", time.Now()); err != nil || got.FolderID != child.ID || got.Scope != OAuthScopeMCP {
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

func TestProjectWrites(t *testing.T) {
	d, u, out := testDatabase(t)
	ctx := context.Background()
	root, err := d.CreateFolder(ctx, u.ID, "", "project")
	if err != nil {
		t.Fatal(err)
	}
	_, access := projectGrant(t, d, u, root.ID, "write share")
	scoped := access.ProjectContext(ctx)
	in, err := d.CreateResource(scoped, u.ID, "inside", "log.txt", []byte("data"), "")
	if err != nil || in.FolderID != root.ID {
		t.Fatal("destination", err)
	}
	if _, err := d.SetResourceTags(ctx, u.ID, out.ID, []string{"SecretCase"}); err != nil {
		t.Fatal(err)
	}
	if tags, err := d.SetResourceTags(scoped, u.ID, in.ID, []string{"secretcase"}); err != nil || tags[0] != "secretcase" {
		t.Fatal("leaked tag", tags, err)
	}
	ownerLink, err := d.CreateShare(ctx, u.ID, in.ID, "owner", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	link, err := d.CreateAppShare(scoped, u.ID, in.ID, "agent", time.Hour, 0, "Project")
	if err != nil {
		t.Fatal(err)
	}
	if links, err := d.ListShares(scoped, u.ID, in.ID, time.Now()); err != nil || len(links) != 2 {
		t.Fatal(err)
	}
	child, err := d.CreateFolder(ctx, u.ID, root.ID, "sub")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.MoveResource(ctx, u.ID, in.ID, child.ID); err != nil {
		t.Fatal(err)
	}
	check := func(l Link, want bool) {
		got, err := d.ConsumeToken(ctx, l.Token, RequestMeta{Method: "GET"}, time.Now())
		if err != nil || got.Allowed != want {
			t.Fatal("delivery", want, err)
		}
	}
	check(link, true)
	if err := d.MoveFolder(ctx, u.ID, child.ID, ""); err != nil {
		t.Fatal(err)
	}
	check(link, false)
	check(ownerLink, true)
	denied := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrNotFound) {
			t.Fatal("expected denial", err)
		}
	}
	_, err = d.CreateAppShare(scoped, u.ID, in.ID, "agent", time.Hour, 0, "Project")
	denied(err)
	denied(d.RevokeLink(scoped, u.ID, in.ID, ownerLink.ID))
	denied(d.RevokeShares(scoped, u.ID, in.ID))
	_, err = d.TrashPlainResource(scoped, u.ID, in.ID, time.Now())
	denied(err)
	_, err = d.SetResourceTags(scoped, u.ID, in.ID, nil)
	denied(err)
	_, err = d.saveResource(scoped, u.ID, in.ID, in, ResourceEdit{Name: in.Name, Filename: in.Filename, Content: []byte("stale"), BaseVersion: 1}, false)
	denied(err)
	check(ownerLink, true)
	if err := d.MoveResource(ctx, u.ID, in.ID, root.ID); err != nil {
		t.Fatal(err)
	}
	check(link, false)
	if err := d.RevokeLink(scoped, u.ID, in.ID, ownerLink.ID); err != nil {
		t.Fatal(err)
	}
	check(ownerLink, false)
	if _, err := d.TrashPlainResource(scoped, u.ID, in.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestProjectMoveDuringSave(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := context.Background()
	folder, err := d.CreateFolder(ctx, u.ID, "", "project")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.MoveResource(ctx, u.ID, r.ID, folder.ID); err != nil {
		t.Fatal(err)
	}
	_, access := projectGrant(t, d, u, folder.ID, "write")
	scoped := access.ProjectContext(ctx)
	// Stop the save after its upload and before acquisition of the account lock.
	ready, release := make(chan struct{}), make(chan struct{})
	d.blobs = expireUpload{Store: d.blobs, expire: func() { close(ready); <-release }}
	result := make(chan error, 1)
	go func() {
		_, err := d.SaveResource(scoped, u.ID, r.ID, ResourceEdit{Name: r.Name, Filename: r.Filename, Content: []byte("stale"), BaseVersion: 1})
		result <- err
	}()
	select {
	case <-ready:
	case err := <-result:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("save stalled")
	}
	err = d.MoveResource(ctx, u.ID, r.ID, "")
	close(release)
	if got := <-result; err != nil || !errors.Is(got, ErrNotFound) {
		t.Fatal(err, got)
	}
	if _, got := readCurrent(t, d, u, r.ID); got != "answer=42\n" {
		t.Fatal("write escaped folder")
	}
}

func TestProjectParallelAcknowledgementsAndQuota(t *testing.T) {
	d, u, out := testDatabase(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	root, err := d.CreateFolder(ctx, u.ID, "", "project")
	if err != nil {
		t.Fatal(err)
	}
	_, access := projectGrant(t, d, u, root.ID, "write append")
	scoped := access.ProjectContext(ctx)
	r, err := d.CreateResource(scoped, u.ID, "log", "log.txt", []byte("log"), "")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := access.Agent("")
	p, err := d.ReadAgentPage(ctx, u.ID, r.ID, a, 64, false)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if n, err := d.AckAgentPage(ctx, u.ID, r.ID, a, p.Ack); err != nil || n != 3 {
				t.Error(n, err)
			}
		})
	}
	wg.Wait()
	save(t, d, u, out, "current")
	setPlanLimits(t, d, 10, 10)
	if _, err := d.CreateResource(scoped, u.ID, "extra", "more.txt", []byte("x"), ""); !IsRefusal(err) {
		t.Fatal("create", err)
	}
	if _, err := d.SaveResource(scoped, u.ID, r.ID, ResourceEdit{Name: r.Name, Filename: r.Filename, Content: []byte("new!"), BaseVersion: 1}); !IsRefusal(err) {
		t.Fatal("save", err)
	}
	if _, err := d.AppendAsAgent(ctx, u.ID, r.ID, uuid.NewString(), []byte("x"), 1024, a); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatal("append", err)
	}
	if v, err := d.VersionForOwner(ctx, u.ID, out.ID, 1); err != nil || v.ContentSize != 10 {
		t.Fatal("private history evicted", err)
	}
	if h, got := readCurrent(t, d, u, r.ID); got != "log" || h.Version != 1 {
		t.Fatal("partial write")
	}
}

func TestProjectCredentialsFailClosedOnOlderReaders(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := context.Background()
	folder, err := d.CreateFolder(ctx, u.ID, "", "project")
	if err != nil {
		t.Fatal(err)
	}
	tokens, a := projectGrant(t, d, u, folder.ID, "read")
	var hidden bool
	if err := d.db.QueryRow(ctx, `SELECT code_hash LIKE 'project:%' AND NOT EXISTS(
 SELECT FROM oauth_tokens WHERE token_hash IN ($2,$3)) FROM oauth_grants WHERE id=$1`, a.GrantID, hashToken(tokens.AccessToken), hashToken(tokens.RefreshToken)).Scan(&hidden); err != nil || !hidden {
		t.Fatal("legacy lookup matched", err)
	}
	if err := d.RevokeOAuthToken(ctx, tokens.RefreshToken, a.ClientID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.OAuthAccessUser(ctx, tokens.AccessToken, "", time.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestProjectUpdateCursorWithTiedTimestamps(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := t.Context()
	root, err := d.CreateFolder(ctx, u.ID, "", "project")
	if err != nil {
		t.Fatal(err)
	}
	_, access := projectGrant(t, d, u, root.ID, "read write")
	scoped := access.ProjectContext(ctx)
	var ids []string
	for _, name := range []string{"one.txt", "two.txt", "three.txt"} {
		r, err := d.CreateResource(scoped, u.ID, name, name, []byte("text"), "")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
	}
	// Include a file outside the grant in the same time bucket.
	if _, err := d.db.Exec(ctx, "UPDATE resources SET updated_at=now() WHERE owner_id=$1", u.ID); err != nil {
		t.Fatal(err)
	}
	slices.Sort(ids)
	var cursor *ResourceCursor
	for i := len(ids) - 1; i >= 0; i-- {
		batch, err := d.ListRecentlyUpdated(scoped, u.ID, ResourceFilter{}, 1, cursor)
		if err != nil || batch.Total != len(ids) || len(batch.Resources) != 1 || batch.Resources[0].ID != ids[i] {
			t.Fatalf("page %d: total=%d, rows=%d, err=%v", i, batch.Total, len(batch.Resources), err)
		}
		cursor = batch.NextCursor
		if (cursor == nil) != (i == 0) {
			t.Fatalf("page %d: wrong continuation", i)
		}
	}
}

func TestProjectBoundaryAndGrantExpiryHardening(t *testing.T) {
	d, u, out := testDatabase(t)
	ctx := t.Context()
	root, err := d.CreateFolder(ctx, u.ID, "", "project")
	if err != nil {
		t.Fatal(err)
	}
	binOut, err := d.CreateResource(ctx, u.ID, "photo", "photo.png", []byte("\x89PNG\r\n\x1a\n\x00\x00\x00"), "")
	if err != nil {
		t.Fatal(err)
	}
	tokens, access := projectGrant(t, d, u, root.ID, "read append")
	scoped := access.ProjectContext(ctx)

	// Out-of-project ListShares must fail with ErrNotFound, not empty slice.
	if _, err := d.ListShares(scoped, u.ID, out.ID, time.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("out-of-project ListShares: got %v want ErrNotFound", err)
	}

	// Out-of-project AppendAsAgent on a non-appendable resource must return
	// ErrNotFound rather than revealing ErrNotAppendable.
	agent := Agent{access: access, Instance: uuid.NewString()}
	if _, err := d.AppendAsAgent(ctx, u.ID, binOut.ID, uuid.NewString(), []byte("hi"), 1024, agent); !errors.Is(err, ErrNotFound) {
		t.Fatalf("out-of-project AppendAsAgent on binary: got %v want ErrNotFound", err)
	}

	// RefreshOAuthToken must respect oauth_grants.expires_at even when the
	// refresh token row itself has not expired.
	if _, err := d.db.Exec(ctx, "UPDATE oauth_grants SET expires_at = now() - interval '1 minute' WHERE id = $1", access.GrantID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RefreshOAuthToken(ctx, tokens.RefreshToken, access.ClientID, "", testResource, time.Now()); !errors.Is(err, ErrOAuthGrant) {
		t.Fatalf("expired grant refresh: got %v want ErrOAuthGrant", err)
	}
}
