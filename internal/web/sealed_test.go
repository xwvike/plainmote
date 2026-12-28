package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

func fakeSealed(magic string, mark byte, n int) []byte {
	return append([]byte(magic), bytes.Repeat([]byte{mark}, n)...)
}

// sealedPost sends a multipart form the way sealed.js does: text fields and
// file parts, with the session and its CSRF token.
func (c *versionClient) sealedPost(target string, fields map[string]string, files map[string][]byte, header ...string) *httptest.ResponseRecorder {
	c.t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	_ = writer.WriteField("csrf", c.csrf)
	for k, v := range fields {
		_ = writer.WriteField(k, v)
	}
	for k, v := range files {
		part, _ := writer.CreateFormFile(k, "blob")
		_, _ = part.Write(v)
	}
	_ = writer.Close()
	request := httptest.NewRequest(http.MethodPost, "https://cfg.test"+target, &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Accept-Language", "en")
	for i := 0; i+1 < len(header); i += 2 {
		request.Header.Set(header[i], header[i+1])
	}
	request.AddCookie(&http.Cookie{Name: sessionCookie, Value: c.session})
	request.AddCookie(&http.Cookie{Name: csrfCookie, Value: c.csrf})
	response := httptest.NewRecorder()
	c.app.handler.ServeHTTP(response, request)
	return response
}

var b64 = base64.RawURLEncoding.EncodeToString

// The sealed endpoints, end to end: create, save, link, deliver, and what a
// stranger, another site or a missing token gets.
func TestSealedResourceThroughThePage(t *testing.T) {
	db, user, _ := testDatabase(t)
	client := newVersionClient(t, db, user)
	ctx := context.Background()
	id := uuid.NewString()
	content, meta := fakeSealed("PMr1", 1, 64), fakeSealed("PMm1", 1, 40)

	fields := map[string]string{"id": id, "meta": b64(meta), "sealed_key": b64(bytes.Repeat([]byte{2}, 60))}
	if got := client.sealedPost("/resources/sealed", fields, map[string][]byte{"content": content}, "Origin", "https://evil.test"); got.Code != http.StatusForbidden {
		t.Fatalf("from another site: %d", got.Code)
	}
	created := client.sealedPost("/resources/sealed", fields, map[string][]byte{"content": content})
	if created.Code != http.StatusCreated || !strings.Contains(created.Body.String(), `"/resources/`+id+`?created=1"`) {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	if again := client.sealedPost("/resources/sealed", fields, map[string][]byte{"content": content}); again.Code != http.StatusBadRequest {
		t.Fatalf("the same id again: %d", again.Code)
	}

	// The page shows it locked, with nothing of its content or name.
	page := client.do(http.MethodGet, "/resources/"+id, nil).Body.String()
	if !strings.Contains(page, "data-sealed") || strings.Contains(page, `name="content"`) {
		t.Fatal("an encrypted resource's page")
	}

	saved := client.sealedPost("/resources/"+id+"/sealed", map[string]string{"action": "save", "base_version": "1", "meta": b64(fakeSealed("PMm1", 3, 40))},
		map[string][]byte{"content": fakeSealed("PMr1", 3, 64)})
	if saved.Code != http.StatusOK || !strings.Contains(saved.Body.String(), "saved=2") {
		t.Fatalf("save: %d %s", saved.Code, saved.Body.String())
	}
	stale := client.sealedPost("/resources/"+id+"/sealed", map[string]string{"action": "save", "base_version": "1", "meta": b64(meta)},
		map[string][]byte{"content": content})
	if stale.Code != http.StatusConflict || !strings.Contains(stale.Body.String(), `"current_version":2`) {
		t.Fatalf("a stale save: %d %s", stale.Code, stale.Body.String())
	}

	// Its history pages hold only ciphertext and what opens it in the
	// browser - never a name.
	for _, path := range []string{"/resources/" + id + "/versions", "/resources/" + id + "/versions/1", "/resources/" + id + "/versions/compare?from=1&to=2"} {
		got := client.do(http.MethodGet, path, nil)
		body := got.Body.String()
		if got.Code != http.StatusOK || !strings.Contains(body, "data-sealed-page") || !strings.Contains(body, assetPath("sealed-view.js")) {
			t.Fatalf("%s: %d", path, got.Code)
		}
	}
	if compare := client.do(http.MethodGet, "/resources/"+id+"/versions/compare?from=1&to=2", nil).Body.String(); !strings.Contains(compare, "data-sealed-compare") {
		t.Fatal("the comparison is not left to the browser")
	}

	// A plain link is refused; a link with keys is made under its own id.
	plain := client.do(http.MethodPost, "/resources/"+id+"/share", map[string][]string{"action": {"create"}})
	if plain.Code != http.StatusSeeOther || !strings.Contains(plain.Header().Get("Location"), "error=") {
		t.Fatalf("a plain link: %d %q", plain.Code, plain.Header().Get("Location"))
	}
	linkID := uuid.NewString()
	sealedLink := client.do(http.MethodPost, "/resources/"+id+"/share", map[string][]string{
		"action": {"create"}, "link_id": {linkID}, "sealed_key": {b64(bytes.Repeat([]byte{7}, 60))}, "owner_key": {b64(bytes.Repeat([]byte{8}, 60))},
	})
	if sealedLink.Code != http.StatusSeeOther || strings.Contains(sealedLink.Header().Get("Location"), "error=") {
		t.Fatalf("a sealed link: %d %q", sealedLink.Code, sealedLink.Header().Get("Location"))
	}
	links, _ := db.ListShares(ctx, user.ID, id, time.Now().UTC())
	if len(links) != 1 || links[0].ID != linkID {
		t.Fatalf("links: %+v", links)
	}
	// Its row offers a code in place of the key; there is no separate kind
	// of link for it.
	if page := client.do(http.MethodGet, "/resources/"+id, nil).Body.String(); !strings.Contains(page, `data-sealed-code-toggle="`+linkID+`"`) || strings.Contains(page, `data-sealed-share="code"`) {
		t.Fatal("the link's row has no code switch")
	}
	// Switched to a code: new keys, the same address - and only by its owner.
	third, _ := db.UpsertUser(ctx, "201", "carol", "Carol", "")
	carol := newVersionClient(t, db, third)
	rekey := map[string][]string{"action": {"rekey"}, "share_id": {linkID}, "sealed_key": {b64(bytes.Repeat([]byte{7}, 76))}, "owner_key": {b64(bytes.Repeat([]byte{8}, 32))}}
	if got := carol.do(http.MethodPost, "/resources/"+id+"/share", rekey); got.Code == http.StatusSeeOther && !strings.Contains(got.Header().Get("Location"), "error=") {
		t.Fatal("another account rekeyed the link")
	}
	if got := client.do(http.MethodPost, "/resources/"+id+"/share", rekey); got.Code != http.StatusSeeOther || strings.Contains(got.Header().Get("Location"), "error=") {
		t.Fatalf("rekey: %d %q", got.Code, got.Header().Get("Location"))
	}
	if page := client.do(http.MethodGet, "/resources/"+id, nil).Body.String(); !strings.Contains(page, `data-code-chip="`+linkID+`"`) || !strings.Contains(page, `data-sealed-recode="`+linkID+`"`) {
		t.Fatal("the rekeyed link does not show its code")
	}
	rekey["sealed_key"], rekey["owner_key"] = []string{b64(bytes.Repeat([]byte{7}, 60))}, []string{b64(bytes.Repeat([]byte{8}, 60))}
	if got := client.do(http.MethodPost, "/resources/"+id+"/share", rekey); strings.Contains(got.Header().Get("Location"), "error=") {
		t.Fatalf("back to a key: %q", got.Header().Get("Location"))
	}
	links, _ = db.ListShares(ctx, user.ID, id, time.Now().UTC())
	if len(links) != 1 || links[0].Token == "" || links[0].CodeLink() || !bytes.Equal(links[0].SealedKey, bytes.Repeat([]byte{7}, 60)) {
		t.Fatalf("after rekeying: %+v", links)
	}
	address := "https://cfg.test" + shareAddress(links[0].Token, "file")

	// A browser gets the decryption page and spends nothing; anything else
	// gets the bundle, which is ciphertext.
	browser := httptest.NewRequest(http.MethodGet, address, nil)
	browser.Header.Set("Accept", "text/html,application/xhtml+xml")
	shell := httptest.NewRecorder()
	client.app.handler.ServeHTTP(shell, browser)
	if shell.Code != http.StatusOK || !strings.Contains(shell.Body.String(), "data-decrypt") {
		t.Fatalf("the browser's page: %d", shell.Code)
	}
	raw := httptest.NewRecorder()
	client.app.handler.ServeHTTP(raw, httptest.NewRequest(http.MethodGet, address, nil))
	got, _ := io.ReadAll(raw.Body)
	want, _ := store.SealedBundle(id, bytes.Repeat([]byte{7}, 60), fakeSealed("PMm1", 3, 40))
	want = append(want, fakeSealed("PMr1", 3, 64)...)
	if raw.Code != http.StatusOK || !bytes.Equal(got, want) || raw.Header().Get("Content-Length") != itoa(len(want)) {
		t.Fatalf("the bundle: %d %q", raw.Code, got)
	}
	if after, _ := db.ListShares(ctx, user.ID, id, time.Now().UTC()); after[0].UsedCount != 1 {
		t.Fatalf("uses: %d", after[0].UsedCount)
	}

	// The index names it - encrypted - to its owner and to nobody else.
	index := client.do(http.MethodGet, "/resources/sealed", nil)
	var listed struct {
		Resources []struct{ ID, SealedMeta string } `json:"resources"`
	}
	if err := json.Unmarshal(index.Body.Bytes(), &listed); err != nil || len(listed.Resources) != 1 || listed.Resources[0].ID != id {
		t.Fatalf("index: %s", index.Body.String())
	}
	other, _ := db.UpsertUser(ctx, "200", "bob", "Bob", "")
	stranger := newVersionClient(t, db, other)
	if theirs := stranger.do(http.MethodGet, "/resources/sealed", nil); strings.Contains(theirs.Body.String(), id) {
		t.Fatal("another account's index lists it")
	}
	if got := stranger.sealedPost("/resources/"+id+"/sealed", map[string]string{"action": "save", "base_version": "2", "meta": b64(meta)},
		map[string][]byte{"content": content}); got.Code != http.StatusNotFound {
		t.Fatalf("another account's save: %d", got.Code)
	}
}

// Turning encryption on and off through the page carries every version.
func TestSealAndUnsealThroughThePage(t *testing.T) {
	db, user, resource := testDatabase(t)
	client := newVersionClient(t, db, user)
	ctx := context.Background()
	if _, err := db.SaveResource(ctx, user.ID, resource.ID, store.ResourceEdit{Name: "Example", Filename: "example.conf", Content: []byte("answer=43\n")}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateShare(ctx, user.ID, resource.ID, "", time.Hour, 0); err != nil {
		t.Fatal(err)
	}
	seal := client.sealedPost("/resources/"+resource.ID+"/sealed", map[string]string{
		"action": "seal", "base_version": "2", "meta": b64(fakeSealed("PMm1", 1, 40)), "sealed_key": b64(bytes.Repeat([]byte{2}, 60)),
		"version_1_meta": b64(fakeSealed("PMm1", 2, 40)),
	}, map[string][]byte{"content": fakeSealed("PMr1", 1, 64), "version_1_content": fakeSealed("PMr1", 2, 64)})
	if seal.Code != http.StatusOK || !strings.Contains(seal.Body.String(), `"revoked":1`) {
		t.Fatalf("seal: %d %s", seal.Code, seal.Body.String())
	}
	if sealed, _ := db.ResourceForOwner(ctx, user.ID, resource.ID); !sealed.Sealed() || sealed.Name != "" {
		t.Fatalf("sealed: %+v", sealed)
	}
	unseal := client.sealedPost("/resources/"+resource.ID+"/sealed", map[string]string{
		"action": "unseal", "base_version": "2", "name": "Example", "filename": "example.conf", "version_1_filename": "example.conf",
	}, map[string][]byte{"content": []byte("answer=43\n"), "version_1_content": []byte("answer=42\n")})
	if unseal.Code != http.StatusOK {
		t.Fatalf("unseal: %d %s", unseal.Code, unseal.Body.String())
	}
	plain, _ := db.ResourceForOwner(ctx, user.ID, resource.ID)
	body, _ := db.ReadContent(ctx, plain)
	if plain.Sealed() || plain.Name != "Example" || string(body) != "answer=43\n" {
		t.Fatalf("unsealed: %+v %q", plain, body)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestSealedSaveRejectsOversizePartInsteadOfIgnoring(t *testing.T) {
	db, user, _ := testDatabase(t)
	client := newVersionClient(t, db, user)
	client.app.cfg.MaxContent = 1024
	id := uuid.NewString()
	initial := fakeSealed("PMr1", 1, 64)
	meta := fakeSealed("PMm1", 1, 40)
	created := client.sealedPost("/resources/sealed", map[string]string{
		"id": id, "meta": b64(meta), "sealed_key": b64(bytes.Repeat([]byte{2}, 60)),
	}, map[string][]byte{"content": initial})
	if created.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	// Exceeds per-part limit (MaxContent + 64 KiB) while staying inside
	// sealedRequestLimit, so part() must return errPartTooLarge instead of nil.
	oversize := fakeSealed("PMr1", 9, int(client.app.cfg.MaxContent)+(64<<10)+16)
	res := client.sealedPost("/resources/"+id+"/sealed", map[string]string{
		"action": "save", "base_version": "1", "meta": b64(fakeSealed("PMm1", 9, 40)),
	}, map[string][]byte{"content": oversize})
	if res.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize sealed save: got %d (%s), want 413", res.Code, res.Body.String())
	}
	stored, err := db.ResourceForOwner(context.Background(), user.ID, id)
	if err != nil || stored.Version != 1 || !bytes.Equal(stored.SealedMeta, meta) {
		t.Fatalf("resource modified despite oversize part: v%d err=%v", stored.Version, err)
	}
}

func TestSealMetadataIsPagedAndPrivate(t *testing.T) {
	db, user, r := testDatabase(t)
	ctx := t.Context()
	for i := 1; i <= 51; i++ {
		if _, err := db.SaveResource(ctx, user.ID, r.ID, store.ResourceEdit{Name: r.Name, Filename: r.Filename, Content: []byte(strconv.Itoa(i))}); err != nil {
			t.Fatal(err)
		}
	}
	client := newVersionClient(t, db, user)
	url := "/resources/" + r.ID + "/versions/metadata?before="
	for _, p := range []struct{ before, count, next int }{{52, 50, 2}, {2, 1, 0}} {
		response := client.do(http.MethodGet, url+strconv.Itoa(p.before), nil)
		var body struct {
			Current, Next int
			Versions      []struct{ N int }
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil || body.Current != 52 || body.Next != p.next || len(body.Versions) != p.count || body.Versions[0].N != p.before-1 || !strings.Contains(response.Header().Get("Cache-Control"), "no-store") {
			t.Fatal(response.Code, response.Body.String())
		}
	}
	other, err := db.UpsertUser(ctx, "321", "bob", "Bob", "")
	if err != nil {
		t.Fatal(err)
	}
	if code := newVersionClient(t, db, other).do(http.MethodGet, url+"52", nil).Code; code != http.StatusNotFound {
		t.Fatal(code)
	}
}

func TestStagedHistoryConversion(t *testing.T) {
	db, u, r := testDatabaseWithOptions(t, store.Options{D2: true})

	ctx := t.Context()
	const last = 15
	path := "/resources/" + r.ID + "/sealed"
	for i := 2; i <= last; i++ {
		if _, err := db.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("!"), 1024); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.CreateShare(ctx, u.ID, r.ID, "", time.Hour, 0); err != nil {
		t.Fatal(err)
	}
	plain := func(i int) []byte { return []byte("answer=42\n" + strings.Repeat("!", i-1)) }
	for _, sealing := range []bool{true, false} {
		client := newVersionClient(t, db, u) // previous iteration prunes expired sessions
		batch := uuid.NewString()
		send := func(i int, token string) *httptest.ResponseRecorder {
			fields := map[string]string{"base_version": itoa(last), "batch": token, "action": "unseal", "filename": "example.conf", "name": "Example"}
			body := plain(i)
			if sealing {
				fields["action"] = "seal"
				fields["sealed_key"] = b64(bytes.Repeat([]byte{2}, 60))
				fields["meta"] = b64(fakeSealed("PMm1", byte(i), 40))
				body = fakeSealed("PMr1", byte(i), 28+len(body))
			}
			if i != last {
				fields["action"] = "stage_" + fields["action"]
				fields["number"] = itoa(i)
			}
			return client.sealedPost(path, fields, map[string][]byte{"content": body})
		}
		for i := 1; i < last; i++ {
			if res := send(i, batch); res.Code != 200 {
				t.Fatalf("part %d: %d %s", i, res.Code, res.Body.String())
			}
			if i == 1 {
				if res := send(last, batch); res.Code == 200 {
					t.Fatal("committed incomplete history")
				}
				h, err := db.ResourceForOwner(ctx, u.ID, r.ID)
				if err != nil || h.Sealed() == sealing {
					t.Fatal("partial publication", err)
				}
			}
		}
		if res := send(last, uuid.NewString()); res.Code == 200 {
			t.Fatal("accepted different batch")
		}
		if res := send(last, batch); res.Code != 200 || (sealing && !strings.Contains(res.Body.String(), `"revoked":1`)) {
			t.Fatal(res.Code, res.Body.String())
		}
		if _, err := db.Prune(ctx, 0, time.Now().Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		for i := 1; i < last; i++ {
			v, err := db.VersionForOwner(ctx, u.ID, r.ID, i)
			if err != nil {
				t.Fatal(err)
			}
			want := plain(i)
			if sealing {
				want = fakeSealed("PMr1", byte(i), 28+len(want))
			}
			got, err := db.ReadVersion(ctx, v)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatal("invalid history", i, err)
			}
		}
	}
}
