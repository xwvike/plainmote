package web

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

type adminClient struct {
	t       *testing.T
	app     *App
	private ed25519.PrivateKey
}

func newAdminClient(t *testing.T, db *store.Store) *adminClient {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	app := newTestApp(db)
	app.cfg.AdminKeys = []ed25519.PublicKey{public}
	app.cfg.AdminOrigins = []string{"http://localhost:5173"}
	app.cfg.Version, app.cfg.Revision = "abc123", "abc123def"
	app.admin = newAdminGate(app.cfg.AdminKeys, app.cfg.AdminOrigins)
	app.handler = app.routes()
	return &adminClient{t: t, app: app, private: private}
}

// signed builds a request the way docs/admin.md describes.
func (c *adminClient) signed(method, target string, body []byte, at time.Time, nonce string) *http.Request {
	request := httptest.NewRequest(method, "https://cfg.test"+target, bytes.NewReader(body))
	timestamp := strconv.FormatInt(at.Unix(), 10)
	if nonce == "" {
		raw := make([]byte, 18)
		_, _ = rand.Read(raw)
		nonce = base64.RawURLEncoding.EncodeToString(raw)
	}
	signature := ed25519.Sign(c.private, []byte(AdminSigningString(method, request.URL.RequestURI(), timestamp, nonce, body)))
	request.Header.Set("X-PlainMote-Key", AdminKeyID(c.private.Public().(ed25519.PublicKey)))
	request.Header.Set("X-PlainMote-Timestamp", timestamp)
	request.Header.Set("X-PlainMote-Nonce", nonce)
	request.Header.Set("X-PlainMote-Signature", base64.RawURLEncoding.EncodeToString(signature))
	return request
}

func (c *adminClient) serve(request *http.Request) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	c.app.handler.ServeHTTP(response, request)
	return response
}

func (c *adminClient) call(method, target string, body any) (int, map[string]any, string) {
	c.t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	response := c.serve(c.signed(method, target, raw, time.Now(), ""))
	var decoded map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &decoded)
	return response.Code, decoded, response.Body.String()
}

func TestAdminInterfaceIsAbsentWithoutKeys(t *testing.T) {
	db, _, _ := testDatabase(t)
	app := newTestApp(db)
	response := httptest.NewRecorder()
	app.handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "https://cfg.test/_admin/v1/overview", nil))
	if response.Code != http.StatusNotFound || strings.Contains(response.Body.String(), "{") {
		t.Fatalf("with no key configured the admin interface does not exist: %d %q", response.Code, response.Body.String())
	}
}

// TestAdminRefusalsLookLikeNothing: every way of failing to authenticate is
// answered as a path that does not exist, and a captured request cannot be
// replayed.
func TestAdminRefusalsLookLikeNothing(t *testing.T) {
	db, _, _ := testDatabase(t)
	client := newAdminClient(t, db)
	now := time.Now()

	if response := client.serve(httptest.NewRequest(http.MethodGet, "https://cfg.test/_admin/v1/overview", nil)); response.Code != http.StatusNotFound {
		t.Fatalf("unsigned: %d", response.Code)
	}
	// Answered the same with the interface on as with it off: the mux's
	// redirect from the bare prefix would say it exists.
	off := newTestApp(db)
	for _, path := range []string{"/_admin/v1", "/_admin/v1/", "/_admin/v1/overview"} {
		on, absent := client.serve(httptest.NewRequest(http.MethodGet, "https://cfg.test"+path, nil)), httptest.NewRecorder()
		off.handler.ServeHTTP(absent, httptest.NewRequest(http.MethodGet, "https://cfg.test"+path, nil))
		if on.Code != absent.Code || on.Body.String() != absent.Body.String() || on.Header().Get("Location") != "" {
			t.Fatalf("%s answers %d %q with the interface on, %d %q with it off", path, on.Code, on.Body.String(), absent.Code, absent.Body.String())
		}
	}
	stale := client.signed(http.MethodGet, "/_admin/v1/overview", nil, now.Add(-10*time.Minute), "")
	if response := client.serve(stale); response.Code != http.StatusNotFound {
		t.Fatalf("stale timestamp: %d", response.Code)
	}
	tampered := client.signed(http.MethodGet, "/_admin/v1/overview", nil, now, "")
	tampered.URL.RawQuery = "extra=1"
	if response := client.serve(tampered); response.Code != http.StatusNotFound {
		t.Fatalf("a request changed after signing: %d", response.Code)
	}
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	stranger := &adminClient{t: t, app: client.app, private: other}
	if response := client.serve(stranger.signed(http.MethodGet, "/_admin/v1/overview", nil, now, "")); response.Code != http.StatusNotFound {
		t.Fatalf("unknown key: %d", response.Code)
	}

	nonce := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 18))
	if response := client.serve(client.signed(http.MethodGet, "/_admin/v1/overview", nil, now, nonce)); response.Code != http.StatusOK {
		t.Fatalf("a good request: %d %s", response.Code, response.Body.String())
	}
	if response := client.serve(client.signed(http.MethodGet, "/_admin/v1/overview", nil, now, nonce)); response.Code != http.StatusNotFound {
		t.Fatalf("a replayed nonce: %d", response.Code)
	}
}

func TestAdminAnswersItsOwnOriginsOnly(t *testing.T) {
	db, _, _ := testDatabase(t)
	client := newAdminClient(t, db)
	preflight := httptest.NewRequest(http.MethodOptions, "https://cfg.test/_admin/v1/overview", nil)
	preflight.Header.Set("Origin", "http://localhost:5173")
	preflight.Header.Set("Access-Control-Request-Method", "GET")
	response := client.serve(preflight)
	if response.Code != http.StatusNoContent || response.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" ||
		!strings.Contains(response.Header().Get("Access-Control-Allow-Headers"), "X-PlainMote-Signature") {
		t.Fatalf("an allowed origin gets its preflight: %d %v", response.Code, response.Header())
	}
	preflight.Header.Set("Origin", "https://evil.example")
	if response := client.serve(preflight); response.Code != http.StatusNotFound || response.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("any other origin gets nothing: %d", response.Code)
	}
}

func TestAdminOverviewCarriesNoContent(t *testing.T) {
	db, user, resource := testDatabase(t)
	ctx := context.Background()
	client := newAdminClient(t, db)
	link, err := db.CreateShare(ctx, user.ID, resource.ID, "web-01", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	status, overview, body := client.call(http.MethodGet, "/_admin/v1/overview", nil)
	if status != http.StatusOK || overview["version"] != "abc123" {
		t.Fatalf("overview: %d %s", status, body)
	}
	d2, ok := overview["d2"].(map[string]any)
	if !ok || d2["database_bytes"] == nil || d2["gc_pending"] != float64(0) || d2["enabled"] != strings.HasPrefix(resource.ContentKey, "d2:") {
		t.Fatalf("D2 counters: %v", d2)
	}
	users := overview["users"].(map[string]any)
	resources := overview["resources"].(map[string]any)
	if users["total"].(float64) != 1 || resources["total"].(float64) != 1 || resources["current_bytes"].(float64) != 10 {
		t.Fatalf("overview counts: %s", body)
	}
	for _, target := range []string{"/_admin/v1/overview", "/_admin/v1/users", "/_admin/v1/users/" + user.ID, "/_admin/v1/resources", "/_admin/v1/resources/" + resource.ID} {
		_, _, body := client.call(http.MethodGet, target, nil)
		if strings.Contains(body, "answer=42") || strings.Contains(body, link.Token) {
			t.Fatalf("%s leaked content or a token: %s", target, body)
		}
	}
}

func TestAdminSuspension(t *testing.T) {
	db, user, resource := testDatabase(t)
	ctx := context.Background()
	client := newAdminClient(t, db)
	link, err := db.CreateShare(ctx, user.ID, resource.ID, "web-01", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	session, _, _, err := db.CreateSession(ctx, user.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	if status, _, _ := client.call(http.MethodPost, "/_admin/v1/users/"+user.ID+"/suspend", map[string]string{}); status != http.StatusBadRequest {
		t.Fatalf("a change without a reason is refused: %d", status)
	}
	status, detail, body := client.call(http.MethodPost, "/_admin/v1/users/"+user.ID+"/suspend", map[string]string{"reason": "spam"})
	if status != http.StatusOK || detail["status"] != "suspended" || detail["suspended_reason"] != "spam" {
		t.Fatalf("suspend: %d %s", status, body)
	}
	if _, _, err := db.SessionUser(ctx, session); err == nil {
		t.Fatal("a suspended account's sessions end")
	}
	if _, _, _, err := db.CreateSession(ctx, user.ID, time.Hour); !errors.Is(err, store.ErrSuspended) {
		t.Fatalf("a suspended account cannot sign in: %v", err)
	}
	fetch := httptest.NewRecorder()
	client.app.handler.ServeHTTP(fetch, httptest.NewRequest(http.MethodGet, "https://cfg.test/d/"+link.Token+"/example.conf", nil))
	if fetch.Code != http.StatusUnauthorized {
		t.Fatalf("a suspended account's links deliver nothing: %d", fetch.Code)
	}
	logs, _ := db.ListAccess(ctx, user.ID, resource.ID, "", 5)
	if len(logs) != 1 || logs[0].Outcome != store.OutcomeSuspended {
		t.Fatalf("the refusal is recorded as suspended: %+v", logs)
	}

	signIn := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "https://cfg.test/auth/github/callback", nil)
	request.Header.Set("Accept-Language", "en")
	client.app.renderSuspended(signIn, request, store.ProviderGitHub, user.GitHubID)
	if signIn.Code != http.StatusForbidden || !strings.Contains(signIn.Body.String(), "This account has been suspended. Reason: spam") {
		t.Fatalf("the sign-in page says why: %d", signIn.Code)
	}

	if status, _, _ := client.call(http.MethodPost, "/_admin/v1/users/"+user.ID+"/suspend", map[string]string{"reason": "again"}); status != http.StatusConflict {
		t.Fatalf("suspending twice conflicts: %d", status)
	}
	if status, detail, _ := client.call(http.MethodPost, "/_admin/v1/users/"+user.ID+"/unsuspend", map[string]string{"reason": "appeal"}); status != http.StatusOK || detail["status"] != "active" {
		t.Fatalf("unsuspend: %d", status)
	}
	again := httptest.NewRecorder()
	client.app.handler.ServeHTTP(again, httptest.NewRequest(http.MethodGet, "https://cfg.test/d/"+link.Token+"/example.conf", nil))
	if again.Code != http.StatusOK {
		t.Fatalf("links work again: %d", again.Code)
	}
	_, audit, body := client.call(http.MethodGet, "/_admin/v1/audit?target="+user.ID, nil)
	if audit["total"].(float64) != 2 || !strings.Contains(body, `"user.suspend"`) || !strings.Contains(body, `"reason":"spam"`) {
		t.Fatalf("both changes are in the audit: %s", body)
	}
}

func TestAdminTakedownAndLookup(t *testing.T) {
	db, user, resource := testDatabase(t)
	ctx := context.Background()
	client := newAdminClient(t, db)
	link, err := db.CreateShare(ctx, user.ID, resource.ID, "web-01", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}

	status, found, body := client.call(http.MethodPost, "/_admin/v1/lookup", map[string]string{"link": "https://plainmote.link/d/" + link.Token + "/example.conf"})
	if status != http.StatusOK || found["resource"].(map[string]any)["id"] != resource.ID || strings.Contains(body, link.Token) {
		t.Fatalf("a reported address finds its resource, and the token is not echoed: %d %s", status, body)
	}

	status, links, body := client.call(http.MethodGet, "/_admin/v1/resources/"+resource.ID+"/links", nil)
	if status != http.StatusOK || links["total"].(float64) != 1 || strings.Contains(body, link.Token) {
		t.Fatalf("a resource's links are listed without their tokens: %d %s", status, body)
	}
	if item := links["items"].([]any)[0].(map[string]any); item["id"] != link.ID || item["name"] != "web-01" || item["live"] != true {
		t.Fatalf("each link carries its id, name and state: %v", item)
	}
	if status, _, _ := client.call(http.MethodGet, "/_admin/v1/resources/00000000-0000-0000-0000-00000000abcd/links", nil); status != http.StatusNotFound {
		t.Fatalf("links of a missing resource: %d", status)
	}

	status, detail, _ := client.call(http.MethodPost, "/_admin/v1/resources/"+resource.ID+"/takedown", map[string]string{"reason": "malware"})
	if status != http.StatusOK || detail["status"] != "taken_down" {
		t.Fatalf("takedown: %d", status)
	}
	fetch := httptest.NewRecorder()
	client.app.handler.ServeHTTP(fetch, httptest.NewRequest(http.MethodGet, "https://cfg.test/d/"+link.Token+"/example.conf", nil))
	if fetch.Code != http.StatusUnauthorized {
		t.Fatalf("a taken-down resource delivers nothing: %d", fetch.Code)
	}
	logs, _ := db.ListAccess(ctx, user.ID, resource.ID, "", 5)
	if len(logs) != 1 || logs[0].Outcome != store.OutcomeTakenDown {
		t.Fatalf("the refusal is recorded as taken down: %+v", logs)
	}
	if _, err := db.CreateShare(ctx, user.ID, resource.ID, "new", time.Hour, 0); !errors.Is(err, store.ErrTakenDown) {
		t.Fatalf("no new links for a taken-down resource: %v", err)
	}
	if _, err := db.SaveResource(ctx, user.ID, resource.ID, store.ResourceEdit{Name: "Example", Filename: "example.conf", Content: []byte("answer=0\n")}); err != nil {
		t.Fatalf("the owner may still edit what was taken down: %v", err)
	}
	if _, err := db.CopyVersion(ctx, user.ID, resource.ID, 1, "escape"); !errors.Is(err, store.ErrCopyTakenDown) {
		t.Fatalf("a taken-down resource cannot be copied out from under the takedown: %v", err)
	}
	owner := newVersionClient(t, db, user)
	page := owner.page("/resources/" + resource.ID)
	if !strings.Contains(page, "taken down by the operator") || !strings.Contains(page, "malware") || strings.Contains(page, "data-share-create") {
		t.Fatal("the owner sees the takedown and its reason, and no way to make a link")
	}

	if status, detail, _ := client.call(http.MethodPost, "/_admin/v1/resources/"+resource.ID+"/restore", map[string]string{"reason": "cleared"}); status != http.StatusOK || detail["status"] != "active" {
		t.Fatalf("restore: %d", status)
	}
	if status, _, _ := client.call(http.MethodPost, "/_admin/v1/links/"+link.ID+"/revoke", map[string]string{"reason": "leaked"}); status != http.StatusOK {
		t.Fatalf("revoke link: %d", status)
	}
	if status, _, _ := client.call(http.MethodDelete, "/_admin/v1/resources/"+resource.ID, map[string]string{"reason": "gone"}); status != http.StatusOK {
		t.Fatalf("delete: %d", status)
	}
	if _, err := db.ResourceForOwner(ctx, user.ID, resource.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("the resource is deleted")
	}
	_, audit, _ := client.call(http.MethodGet, "/_admin/v1/audit", nil)
	if audit["total"].(float64) != 4 {
		t.Fatalf("takedown, restore, revoke and delete are all recorded: %v", audit)
	}
	// Newest first: the deletion still names what it deleted, and the
	// revocation names the link and the resource it belonged to.
	entries := audit["items"].([]any)
	deletion, revocation := entries[0].(map[string]any), entries[1].(map[string]any)
	if deletion["action"] != "resource.delete" || deletion["target_label"] != "Example" || deletion["detail"] != nil {
		t.Fatalf("a deletion keeps the name it had: %v", deletion)
	}
	if revocation["target_label"] != "web-01" || revocation["detail"].(map[string]any)["resource_id"] != resource.ID {
		t.Fatalf("a revocation names its link and resource: %v", revocation)
	}
}

func TestAdminTakedownOfAQuickShareDeletesIt(t *testing.T) {
	db, _, _ := testDatabase(t)
	ctx := context.Background()
	client := newAdminClient(t, db)
	paste, _, err := db.CreateAnonymousPaste(ctx, "note.txt", []byte("hello\n"), time.Hour, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	status, result, body := client.call(http.MethodPost, "/_admin/v1/resources/"+paste.ID+"/takedown", map[string]string{"reason": "abuse"})
	if status != http.StatusOK || result["deleted"] != true {
		t.Fatalf("a quick share has no owner to notify, so it is deleted: %d %s", status, body)
	}
	if status, _, _ := client.call(http.MethodGet, "/_admin/v1/resources/"+paste.ID, nil); status != http.StatusNotFound {
		t.Fatalf("it is gone: %d", status)
	}
}

func TestAdminPlans(t *testing.T) {
	db, user, _ := testDatabase(t)
	client := newAdminClient(t, db)
	status, plan, body := client.call(http.MethodPost, "/_admin/v1/plans", map[string]any{"name": "friends", "max_resources": 100, "max_storage": 1 << 30, "reason": "for friends"})
	if status != http.StatusCreated {
		t.Fatalf("create plan: %d %s", status, body)
	}
	planID := plan["id"].(string)
	status, detail, body := client.call(http.MethodPost, "/_admin/v1/users/"+user.ID+"/plans", map[string]any{"plan_id": planID, "reason": "friend"})
	if status != http.StatusOK || detail["storage"].(map[string]any)["limit_bytes"].(float64) != float64(100<<20+1<<30) ||
		detail["resources_limit"].(float64) != 1100 {
		t.Fatalf("a granted plan adds to both limits: %d %s", status, body)
	}
	_, audit, _ := client.call(http.MethodGet, "/_admin/v1/audit?target="+user.ID, nil)
	grant := audit["items"].([]any)[0].(map[string]any)
	if grant["reason"] != "friend" || grant["target_label"] != "alice" || grant["detail"].(map[string]any)["plan_id"] != planID ||
		grant["detail"].(map[string]any)["plan_name"] != "friends" {
		t.Fatalf("the reason stays as written and the plan goes in the detail: %v", grant)
	}
	_, plans, _ := client.call(http.MethodGet, "/_admin/v1/plans", nil)
	var defaultID string
	for _, item := range plans["items"].([]any) {
		if entry := item.(map[string]any); entry["default"] == true {
			defaultID = entry["id"].(string)
		}
		if strings.Contains(item.(map[string]any)["name"].(string), "anonymous") {
			t.Fatal("the anonymous fuse is not a plan to grant")
		}
	}
	if status, _, _ := client.call(http.MethodDelete, "/_admin/v1/users/"+user.ID+"/plans/"+defaultID, map[string]string{"reason": "no"}); status != http.StatusConflict {
		t.Fatalf("the default plan cannot be taken back: %d", status)
	}
	if status, failure, _ := client.call(http.MethodPost, "/_admin/v1/users/"+user.ID+"/plans", map[string]any{"plan_id": defaultID, "expires_at": "2026-01-01T00:00:00Z", "reason": "no"}); status != http.StatusConflict || failure["error"] != "plan_protected" {
		t.Fatalf("granting the default plan again could only set an expiry on it: %d %v", status, failure)
	}
	if status, failure, _ := client.call(http.MethodPost, "/_admin/v1/plans", map[string]any{"name": strings.Repeat("x", 101), "reason": "long"}); status != http.StatusConflict || failure["error"] != "invalid_plan" {
		t.Fatalf("a plan name is held to 100 characters: %d %v", status, failure)
	}
	if status, failure, _ := client.call(http.MethodDelete, "/_admin/v1/plans/"+planID, map[string]string{"reason": "unused"}); status != http.StatusConflict || failure["error"] != "plan_in_use" {
		t.Fatalf("a plan someone holds cannot be deleted: %d %v", status, failure)
	}
	if status, _, _ := client.call(http.MethodDelete, "/_admin/v1/users/"+user.ID+"/plans/"+planID, map[string]string{"reason": "ended"}); status != http.StatusOK {
		t.Fatalf("a granted plan can: %d", status)
	}
	if status, failure, _ := client.call(http.MethodDelete, "/_admin/v1/plans/"+defaultID, map[string]string{"reason": "no"}); status != http.StatusConflict || failure["error"] != "plan_protected" {
		t.Fatalf("the default plan cannot be deleted: %d %v", status, failure)
	}
	if status, _, _ := client.call(http.MethodDelete, "/_admin/v1/plans/00000000-0000-0000-0000-000000000002", map[string]string{"reason": "no"}); status != http.StatusNotFound {
		t.Fatalf("the anonymous fuse is not a plan: %d", status)
	}
	status, deleted, _ := client.call(http.MethodDelete, "/_admin/v1/plans/"+planID, map[string]string{"reason": "unused"})
	if status != http.StatusOK || deleted["deleted"] != true {
		t.Fatalf("a plan nobody holds is deleted: %d %v", status, deleted)
	}
	_, planAudit, _ := client.call(http.MethodGet, "/_admin/v1/audit?target="+planID, nil)
	removal := planAudit["items"].([]any)[0].(map[string]any)
	if removal["action"] != "plan.delete" || removal["target_label"] != "friends" || removal["detail"].(map[string]any)["max_storage"].(float64) != float64(1<<30) {
		t.Fatalf("the deletion is recorded with what was deleted: %v", removal)
	}
}

// Encrypted resources and quick shares, as the operator sees them: marked
// as what they are, counted, filtered - and still nothing that opens them.
// A link looked up with its key never has the key used, and an account
// says whether it has a master password and nothing of its keys.
func TestAdminSeesEncryptionWithoutKeys(t *testing.T) {
	db, user, resource := testDatabase(t)
	ctx := context.Background()
	client := newAdminClient(t, db)
	now := time.Now().UTC()

	if status, detail, _ := client.call(http.MethodGet, "/_admin/v1/users/"+user.ID, nil); status != http.StatusOK || detail["master_password"] != false || detail["master_password_at"] != nil {
		t.Fatalf("an account without a master password: %v", detail)
	}
	giveKeyring(t, db, user.ID)
	salt := b64(bytes.Repeat([]byte{1}, 16))
	status, detail, body := client.call(http.MethodGet, "/_admin/v1/users/"+user.ID, nil)
	if status != http.StatusOK || detail["master_password"] != true || detail["master_password_at"] == nil ||
		strings.Contains(body, salt) || strings.Contains(body, b64(bytes.Repeat([]byte{2}, 60))) {
		t.Fatalf("an account with a master password, and none of its keys: %s", body)
	}

	sealed, sealedLink, err := db.CreateSealedQuickShare(ctx, user.ID, uuid.NewString(), uuid.NewString(), store.SealedPart{
		Content: fakeSealed("PMr1", 1, 64), Meta: fakeSealed("PMm1", 1, 40),
	}, bytes.Repeat([]byte{4}, 60), bytes.Repeat([]byte{5}, 60), bytes.Repeat([]byte{6}, 60), time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	legacy, _, err := db.CreateEncryptedPaste(ctx, user.ID, sampleEnvelope(), time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}

	_, item, body := client.call(http.MethodGet, "/_admin/v1/resources/"+sealed.ID, nil)
	if item["encrypted"] != store.AdminEncryptedMasterPassword || item["expires_at"] == nil || item["name"] != "" ||
		strings.Contains(body, b64(fakeSealed("PMm1", 1, 40))) || strings.Contains(body, b64(bytes.Repeat([]byte{4}, 60))) {
		t.Fatalf("an encrypted quick share: %s", body)
	}
	if _, item, _ := client.call(http.MethodGet, "/_admin/v1/resources/"+legacy.ID, nil); item["encrypted"] != store.AdminEncryptedLinkKey {
		t.Fatalf("a quick share encrypted the earlier way: %v", item)
	}
	if _, item, _ := client.call(http.MethodGet, "/_admin/v1/resources/"+resource.ID, nil); item["encrypted"] != "" || item["expires_at"] != nil {
		t.Fatalf("a plain resource: %v", item)
	}

	ids := func(target string) []string {
		status, list, body := client.call(http.MethodGet, target, nil)
		if status != http.StatusOK {
			t.Fatalf("%s: %d %s", target, status, body)
		}
		var out []string
		for _, entry := range list["items"].([]any) {
			out = append(out, entry.(map[string]any)["id"].(string))
		}
		return out
	}
	if got := ids("/_admin/v1/resources?kind=quick_share"); len(got) != 2 {
		t.Fatalf("quick shares: %v", got)
	}
	if got := ids("/_admin/v1/resources?kind=resource"); len(got) != 1 || got[0] != resource.ID {
		t.Fatalf("kept resources: %v", got)
	}
	if got := ids("/_admin/v1/resources?encrypted=1&kind=quick_share"); len(got) != 2 {
		t.Fatalf("encrypted quick shares: %v", got)
	}
	if status, _, _ := client.call(http.MethodGet, "/_admin/v1/resources?kind=secret", nil); status != http.StatusBadRequest {
		t.Fatalf("an unknown kind: %d", status)
	}

	_, overview, _ := client.call(http.MethodGet, "/_admin/v1/overview", nil)
	counts := overview["resources"].(map[string]any)
	if counts["quick_shares"].(float64) != 2 || counts["encrypted"].(float64) != 2 || overview["users"].(map[string]any)["master_password"].(float64) != 1 {
		t.Fatalf("overview: %v", overview)
	}

	// A reported link pasted whole, key and all: found by its token.
	status, found, body := client.call(http.MethodPost, "/_admin/v1/lookup", map[string]string{
		"link": "https://plainmote.link/d/" + sealedLink.Token + "/file#k=" + b64(bytes.Repeat([]byte{9}, 32)),
	})
	if status != http.StatusOK || found["resource"].(map[string]any)["id"] != sealed.ID || strings.Contains(body, sealedLink.Token) {
		t.Fatalf("lookup with a key after #: %d %s", status, body)
	}
}

func TestAdminStorageEndpoints(t *testing.T) {
	t.Run("object", func(t *testing.T) { checkStorageEndpoints(t, store.Options{}, 1) })
	t.Run("inline", func(t *testing.T) { checkStorageEndpoints(t, store.Options{InlineText: true}, 0) })
}

func checkStorageEndpoints(t *testing.T, opts store.Options, wantObjects float64) {
	db, _, resource := testDatabaseWithOptions(t, opts)
	client := newAdminClient(t, db)
	for _, path := range []string{"/_admin/v1/storage/r2", "/_admin/v1/storage/reconcile"} {
		if response := client.serve(httptest.NewRequest(http.MethodGet, "https://cfg.test"+path, nil)); response.Code != http.StatusNotFound {
			t.Fatalf("unsigned %s returned %d", path, response.Code)
		}
	}
	status, usage, _ := client.call(http.MethodGet, "/_admin/v1/storage/r2", nil)
	if status != http.StatusServiceUnavailable || usage["error"] != "analytics_unconfigured" {
		t.Fatalf("disabled: %d %+v", status, usage)
	}
	status, scan, body := client.call(http.MethodGet, "/_admin/v1/storage/reconcile", nil)
	if status != http.StatusOK || scan["bucket"].(map[string]any)["objects"] != wantObjects || scan["missing_published"].(map[string]any)["objects"] != float64(0) || strings.Contains(body, resource.ContentKey) {
		t.Fatalf("scan: %d %s", status, body)
	}
}

func TestAdminStorageDiagnostics(t *testing.T) {
	db, user, r := testDatabaseWithOptions(t, store.Options{D2: true})
	client := newAdminClient(t, db)
	guard := client.app.limits.stageGuard
	now := time.Now()
	guard.maxPerUser = 1
	for i := 0; i < guard.repeatLimit+2; i++ {
		guard.allow(user.ID, r.ID, "seal", "private-batch", 1, 1, now)
	}
	guard.allow(user.ID, "another", "seal", "private-batch", 1, 1, now)
	guard.byteRetry(user.ID, guard.byteLimit+1, now)
	_, err := db.Prune(t.Context(), time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	status, overview, body := client.call(http.MethodGet, "/_admin/v1/overview", nil)
	if status != 200 || strings.Contains(body, user.ID) || strings.Contains(body, r.ID) || strings.Contains(body, "private-batch") || strings.Contains(body, r.ContentKey) {
		t.Fatalf("unexpected overview %d %s", status, body)
	}
	denied := overview["stage_denials"].(map[string]any)
	if denied["slots"] != float64(1) || denied["bytes"] != float64(1) || denied["repeat"] != float64(1) || denied["concurrency"] != float64(0) || overview["cleanup"] == nil || overview["prune"].(map[string]any)["trashed"] != float64(0) {
		t.Fatal(body)
	}
	status, detail, _ := client.call(http.MethodGet, "/_admin/v1/users/"+user.ID, nil)
	s := detail["storage"].(map[string]any)
	if status != 200 || s["quota_bytes"] != float64(10) || s["reserved_bytes"] != float64(0) {
		t.Fatal(detail)
	}
}
