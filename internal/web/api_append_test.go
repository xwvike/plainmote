package web

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"plainmote/internal/store"
)

func TestAppendAndResumeThroughAPI(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	app := newTestApp(db)
	token := issueToken(t, db, u, store.TokenScopeWrite)
	base := apiPrefix + "resources/" + r.ID
	link, err := db.CreateShare(ctx, u.ID, r.ID, "read", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body string, h map[string]string, status int) *httptest.ResponseRecorder {
		t.Helper()
		res := callAPI(t, app, apiCall{method: method, path: base + path, token: token, body: strings.NewReader(body), header: h})
		if res.Code != status {
			t.Fatalf("%s got %d: %s", path, res.Code, res.Body.String())
		}
		return res
	}
	headers := map[string]string{"Idempotency-Key": uuid.NewString()}
	request("POST", "/appends", "x", headers, 404)
	app.cfg.AppendAPI = true
	var p store.ContentPage
	decodeJSON(t, request("GET", "/increments", "", nil, 200), &p)
	if p.Text != "answer=42\n" || p.Cursor == "" {
		t.Fatal(p)
	}
	request("POST", "/appends", "x", nil, 400)
	request("POST", "/appends", strings.Repeat("x", 65537), headers, 413)
	for _, replayed := range []bool{false, true} {
		var result store.AppendResult
		decodeJSON(t, request("POST", "/appends", "你好", headers, 200), &result)
		if result.Version != 2 || result.Replayed != replayed || result.End != 16 {
			t.Fatal(result)
		}
	}
	request("POST", "/appends", "other", headers, 409)
	request("PUT", "/content", "oops", map[string]string{"If-Match": `"v1"`}, 412)
	want := "answer=42\n你好"
	if got := request("GET", "/content", "", nil, 200).Body.String(); got != want {
		t.Fatal(got)
	}
	page := request("GET", "/increments?cursor="+p.Cursor, "", nil, 200)
	decodeJSON(t, page, &p)
	if p.Text != "你好" || p.More {
		t.Fatal(p)
	}
	reader := mcpToken(t, db, u, "read", testMCPResource).AccessToken
	read := toolCall(t, app, reader, "read_resource", map[string]any{"resource": r.ID})
	if read.isError || read.structured["text"] != want {
		t.Fatalf("mcp: %v", read.structured)
	}
	res := httptest.NewRecorder()
	app.handler.ServeHTTP(res, httptest.NewRequest("GET", "https://cfg.test"+shareAddress(link.Token, r.Filename), nil))
	if res.Body.String() != want {
		t.Fatal(res.Body.String())
	}
	request("PUT", "/content", "replacement", map[string]string{"If-Match": `"v2"`}, 200)
	request("GET", "/increments?cursor="+p.Cursor, "", nil, 409)
	if got := request("GET", "/content?version=2", "", nil, 200).Body.String(); got != want {
		t.Fatal(got)
	}
}
