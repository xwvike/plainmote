package acceptance

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
	"plainmote/internal/blob"
	"plainmote/internal/store"
	"plainmote/internal/testsupport"
	"plainmote/internal/web"
)

type obj = map[string]any

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	db                                    *store.Store
	user                                  store.User
	base, project, private, session, csrf string
}

func start(t *testing.T) *fixture {
	t.Helper()
	ctx := t.Context()
	// Refuse arbitrary database hosts and connection options.
	const local = "postgres://plainmote:plainmote@127.0.0.1:54329/plainmote?sslmode=disable"
	t.Setenv("PLAINMOTE_TEST_DATABASE_URL", local)
	s3, err := blob.NewS3(blob.S3Config{Endpoint: "http://127.0.0.1:9000", Region: "us-east-1", Bucket: "plainmote", AccessKey: "plainmote", SecretKey: "plainmote-secret"})
	must(t, err)
	key := make([]byte, 32)
	_, err = rand.Read(key)
	must(t, err)
	db, err := store.OpenWithOptions(ctx, testsupport.DatabaseURL(t), key, s3, store.Options{D2: os.Getenv("PLAINMOTE_TEST_D2") == "1", InlineText: os.Getenv("PLAINMOTE_TEST_INLINE_TEXT") == "1"})
	must(t, err)
	t.Cleanup(db.Close)
	u, err := db.UpsertUser(ctx, "100", "alice", "Alice", "")
	must(t, err)
	t.Cleanup(func() {
		if err := db.DeleteAccount(context.Background(), u.ID); err != nil {
			t.Error(err)
		}
	})
	root, err := db.CreateFolder(ctx, u.ID, "", "Workspace")
	must(t, err)
	private, err := db.CreateResource(ctx, u.ID, "Private", "private.txt", []byte("private sentinel"), "")
	must(t, err)
	session, csrf, _, err := db.CreateSession(ctx, u.ID, time.Hour)
	must(t, err)
	srv := httptest.NewUnstartedServer(nil)
	base := "http://" + srv.Listener.Addr().String()
	srv.Config.Handler = web.New(web.Config{PublicURL: base, SessionTTL: time.Hour, MaxContent: 10 << 20, MCPCollaboration: true}, db, nil).Handler()
	srv.Start()
	t.Cleanup(srv.Close)
	return &fixture{db, u, base, root.ID, private.ID, session, csrf}
}

type credentials struct{ Client, Access, Refresh string }

var localHTTP = &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (f *fixture) request(t *testing.T, path, kind, body string, owner bool, status int) ([]byte, *http.Response) {
	t.Helper()
	method := "GET"
	if kind != "" {
		method = "POST"
	}
	req, err := http.NewRequestWithContext(t.Context(), method, f.base+path, strings.NewReader(body))
	must(t, err)
	if kind != "" {
		req.Header.Set("Content-Type", kind)
	}
	if owner {
		req.AddCookie(&http.Cookie{Name: "plainmote_session", Value: f.session})
		req.AddCookie(&http.Cookie{Name: "plainmote_csrf", Value: f.csrf})
	}
	res, err := localHTTP.Do(req)
	must(t, err)
	defer res.Body.Close()
	if res.StatusCode != status {
		t.Fatalf("%s: HTTP %d, want %d", req.URL.Path, res.StatusCode, status)
	}
	data, err := io.ReadAll(res.Body)
	must(t, err)
	return data, res
}

const formType = "application/x-www-form-urlencoded"

func (f *fixture) token(t *testing.T, id, scope string, form url.Values) credentials {
	t.Helper()
	form.Set("client_id", id)
	form.Set("resource", f.base+"/mcp")
	data, _ := f.request(t, "/oauth/token", formType, form.Encode(), false, 200)
	var result struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Scope   string `json:"scope"`
	}
	must(t, json.Unmarshal(data, &result))
	if result.Access == "" || result.Refresh == "" || result.Scope != store.OAuthScopeMCP {
		t.Fatalf("invalid token response or unexpected scope %q", result.Scope)
	}
	return credentials{id, result.Access, result.Refresh}
}

// The harness plays the signed-in owner only on the consent form. Neither
// SDK receives session cookies, a refresh token or database configuration.
func (f *fixture) grant(t *testing.T, name, scope string) credentials {
	t.Helper()
	return f.issueGrant(t, name, scope, "")
}

func (f *fixture) issueGrant(t *testing.T, name, scope, folder string) credentials {
	t.Helper()
	redirect := "http://127.0.0.1:49152/callback"
	registration, err := json.Marshal(obj{"client_name": name, "redirect_uris": []string{redirect}, "token_endpoint_auth_method": "none"})
	must(t, err)
	data, _ := f.request(t, "/oauth/register", "application/json", string(registration), false, 201)
	var client struct {
		ID string `json:"client_id"`
	}
	must(t, json.Unmarshal(data, &client))
	verifier := oauth2.GenerateVerifier()
	digest := sha256.Sum256([]byte(verifier))
	state := oauth2.GenerateVerifier()
	q := url.Values{"client_id": {client.ID}, "redirect_uri": {redirect}, "resource": {f.base + "/mcp"}, "response_type": {"code"}, "scope": {scope}, "state": {state}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(digest[:])}}
	if folder != "" {
		// Model an existing, restricted connection. New consent is account-wide.
		registered, err := f.db.OAuthClient(t.Context(), client.ID)
		must(t, err)
		code, err := f.db.CreateOAuthCode(t.Context(), store.OAuthAuthorization{
			UserID: f.user.ID, Client: registered, Scope: scope, FolderID: folder,
			Resource: f.base + "/mcp", RedirectURI: redirect, CodeChallenge: q.Get("code_challenge"),
		}, time.Now())
		must(t, err)
		return f.token(t, client.ID, scope, url.Values{"grant_type": {"authorization_code"}, "redirect_uri": {redirect}, "code": {code}, "code_verifier": {verifier}})
	}
	page, _ := f.request(t, "/oauth/authorize?"+q.Encode(), "", "", true, 200)
	if bytes.Contains(page, []byte(`name="project"`)) || bytes.Contains(page, []byte(`name="permission"`)) || !bytes.Contains(page, []byte(`value="`+f.csrf+`"`)) {
		t.Fatal("expected account consent with CSRF")
	}
	_, after, ok := strings.Cut(string(page), `name="consent" value="`)
	if !ok {
		t.Fatal("missing consent proof")
	}
	proof, _, _ := strings.Cut(after, `"`)
	q.Set("consent", proof)
	q.Set("decision", "allow_account")
	q.Set("csrf", f.csrf)
	_, res := f.request(t, "/oauth/authorize", formType, q.Encode(), true, 303)
	location, err := res.Location()
	must(t, err)
	values := location.Query()
	if location.Scheme+"://"+location.Host+location.Path != redirect || values.Get("state") != state || values.Get("iss") != f.base || values.Get("code") == "" {
		t.Fatal("incorrect callback")
	}
	return f.token(t, client.ID, scope, url.Values{"grant_type": {"authorization_code"}, "redirect_uri": {redirect}, "code": {values.Get("code")}, "code_verifier": {verifier}})
}

type client func(context.Context, string, obj) (obj, bool, error)

func (f *fixture) developer(t *testing.T, cred credentials) client {
	sdk := mcp.NewClient(&mcp.Implementation{Name: "developer", Version: "1"}, nil)
	httpClient := *localHTTP
	httpClient.Transport = &oauth2.Transport{Base: localHTTP.Transport, Source: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: cred.Access})}
	s, err := sdk.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: f.base + "/mcp", HTTPClient: &httpClient, DisableStandaloneSSE: true}, nil)
	must(t, err)
	t.Cleanup(func() { s.Close() })
	list, err := s.ListTools(t.Context(), nil)
	must(t, err)
	if len(list.Tools) != 22 {
		t.Fatalf("Go discovered %d tools", len(list.Tools))
	}
	return func(ctx context.Context, name string, args obj) (obj, bool, error) {
		r, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			return nil, false, err
		}
		data, _ := r.StructuredContent.(obj)
		return data, r.IsError, nil
	}
}

func (f *fixture) reviewer(t *testing.T, cred credentials) client {
	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, "node", "reviewer.mjs")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	in, err := cmd.StdinPipe()
	must(t, err)
	out, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	t.Cleanup(func() { in.Close(); cancel(); cmd.Wait() })
	encoder, decoder := json.NewEncoder(in), json.NewDecoder(bufio.NewReader(out))
	must(t, encoder.Encode(obj{"endpoint": f.base + "/mcp", "access": cred.Access}))
	var ready struct {
		Tools int
		Error string
	}
	must(t, decoder.Decode(&ready))
	if ready.Tools != 22 {
		t.Fatalf("TS discovery: %d %s", ready.Tools, ready.Error)
	}
	return func(_ context.Context, name string, args obj) (obj, bool, error) {
		if err := encoder.Encode(obj{"name": name, "arguments": args}); err != nil {
			return nil, false, err
		}
		var reply struct {
			Data   obj
			Failed bool
			Error  string
		}
		if err := decoder.Decode(&reply); err != nil {
			return nil, false, err
		}
		if reply.Error != "" {
			return nil, false, errors.New(reply.Error)
		}
		return reply.Data, reply.Failed, nil
	}
}

func (c client) call(t *testing.T, name string, args obj) obj {
	t.Helper()
	data, failed, err := c(t.Context(), name, args)
	must(t, err)
	if failed || data == nil {
		t.Fatalf("%s failed or returned no structured output", name)
	}
	return data
}

func TestClientIdentity(t *testing.T) {
	f := start(t)
	dev := f.developer(t, f.grant(t, "Developer", ""))
	qa := f.reviewer(t, f.grant(t, "Reviewer", "read append"))
	a, b := dev.call(t, "agent_identity", obj{}), qa.call(t, "agent_identity", obj{})
	if a["agent_id"] == nil || a["agent_id"] == b["agent_id"] || a["folder_id"] != "" || b["folder_id"] != "" || a["scope"] != store.OAuthScopeMCP || b["scope"] != store.OAuthScopeMCP {
		t.Fatal("identity or scope mismatch")
	}
}

func TestFolderHierarchy(t *testing.T) {
	f := start(t)
	dev := f.developer(t, f.grant(t, "Developer", ""))
	qa := f.reviewer(t, f.grant(t, "Reviewer", ""))

	specs := dev.call(t, "create_folder", obj{"path": "/work/specs"})
	if specs["path"] != "/work/specs" || specs["created"] != true {
		t.Fatalf("create_folder: %v", specs)
	}
	again := qa.call(t, "create_folder", obj{"path": "/work/specs"})
	if again["id"] != specs["id"] || again["created"] != false {
		t.Fatalf("idempotent create_folder: %v", again)
	}
	doc := dev.call(t, "create_resource", obj{"content": "spec v1\n", "filename": "api.md", "folder": "/work/specs"})
	if doc["folder_path"] != "/work/specs" || doc["folder_id"] != specs["id"] {
		t.Fatalf("create_resource in folder: %v", doc)
	}
	read := qa.call(t, "read_resource", obj{"resource": doc["id"]})
	if read["folder_path"] != "/work/specs" {
		t.Fatalf("read_resource folder_path: %v", read)
	}
	inSpecs := qa.call(t, "list_resources", obj{"folder": "/work/specs"})
	if inSpecs["total"] != float64(1) {
		t.Fatalf("list_resources in folder: %v", inSpecs)
	}
	folders := qa.call(t, "list_folders", obj{"parent": "/work"})
	if len(folders["folders"].([]any)) != 1 {
		t.Fatalf("list_folders under /work: %v", folders)
	}
	renamed := dev.call(t, "update_folder", obj{"folder": "/work/specs", "name": "design"})
	if renamed["path"] != "/work/design" {
		t.Fatalf("update_folder: %v", renamed)
	}
	moved := qa.call(t, "move_resource", obj{"resource": doc["id"], "folder": "/"})
	if moved["folder_id"] != nil || moved["folder_path"] != nil {
		t.Fatalf("move_resource to root: %v", moved)
	}
	deleted := dev.call(t, "delete_folder", obj{"folder": "/work"})
	if deleted["deleted"] != true || deleted["trashed_resources"] != float64(0) {
		t.Fatalf("delete_folder: %v", deleted)
	}
}
