package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"plainmote/internal/store"
)

// Search text is bounded before it reaches LIKE, without splitting a
// character as a plain byte slice would do to a Chinese term.
func TestSearchTextIsTrimmedOnCharacterBoundaries(t *testing.T) {
	for _, input := range []string{
		strings.Repeat("a", 200),
		strings.Repeat("配置文件", 40),
		strings.Repeat("clash 订阅 ", 30),
		"短的",
		"",
	} {
		got := truncateBytes(input, maxQueryLength)
		if len(got) > maxQueryLength {
			t.Errorf("%q trimmed to %d bytes, over the %d budget", input[:10], len(got), maxQueryLength)
		}
		if !utf8.ValidString(got) {
			t.Errorf("trimming produced invalid UTF-8 for %q", input[:10])
		}
		if len(input) <= maxQueryLength && got != input {
			t.Errorf("a short term should pass through untouched, got %q", got)
		}
		if !strings.HasPrefix(input, got) {
			t.Errorf("trimming should keep a prefix, got %q", got)
		}
	}
}

func TestDashboardURLKeepsSelectedTagsAndCursor(t *testing.T) {
	tags := resourceTags([]string{"  OPS ", "ops", "", "配置 & 日志"})
	if want := []string{"OPS", "配置 & 日志"}; !slices.Equal(tags, want) {
		t.Fatalf("selected tags = %q, want %q", tags, want)
	}
	cursor := encodeResourceCursor(&store.ResourceCursor{
		At: time.Date(2026, 11, 27, 12, 0, 0, 123456000, time.UTC),
		ID: "11111111-2222-3333-4444-555555555555",
	})
	address, err := url.Parse(dashboardURL(store.ResourceFilter{
		Query: "nginx", Kind: store.KindResource, Tags: tags,
	}, cursor, viewList))
	if err != nil {
		t.Fatal(err)
	}
	query := address.Query()
	if !slices.Equal(query["tag"], tags) || query.Get("q") != "nginx" ||
		query.Get("kind") != store.KindResource || query.Get("cursor") != cursor || query.Get("view") != viewList {
		t.Fatalf("filters and cursor did not round-trip: %v", query)
	}
	if query.Has("size") || query.Has("page") {
		t.Fatalf("dashboardURL must not emit legacy size/page params: %v", query)
	}

	decoded := decodeResourceCursor(cursor)
	if decoded == nil || decoded.ID != "11111111-2222-3333-4444-555555555555" ||
		decoded.At.UnixMicro() != time.Date(2026, 11, 27, 12, 0, 0, 123456000, time.UTC).UnixMicro() {
		t.Fatalf("decoded cursor mismatch: %+v", decoded)
	}
	for _, bad := range []string{"", "not-base64!!!", "MTIzLm5vdC1hLXV1aWQ"} {
		if got := decodeResourceCursor(bad); got != nil {
			t.Fatalf("decodeResourceCursor(%q) = %+v, want nil", bad, got)
		}
	}
}

func TestDashboardTagSidebarLocalization(t *testing.T) {
	app := localizedApp()
	for _, tc := range []struct {
		locale, tags, search, empty, clear, refresh string
	}{
		{"en", "Tags", "Find tags", "No matching tags", "Clear", "Refresh"},
		{"zh-CN", "标签", "搜索标签", "没有匹配的标签", "清除", "刷新"},
		{"zh-TW", "標籤", "搜尋標籤", "沒有符合的標籤", "清除", "重新整理"},
		{"ja", "タグ", "タグを検索", "一致するタグはありません", "クリア", "最新の情報に更新"},
		{"fr", "Étiquettes", "Filtrer les étiquettes", "Aucune étiquette correspondante", "Effacer", "Actualiser"},
		{"de", "Tags", "Tags suchen", "Keine passenden Tags", "Leeren", "Aktualisieren"},
	} {
		t.Run(tc.locale, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "https://cfg.test/resources/?tag=ops", nil)
			request.Header.Set("Accept-Language", tc.locale)
			response := httptest.NewRecorder()
			app.renderTemplate(response, request, http.StatusOK, "dashboard.html", pageData{
				Tags:  []tagChip{{Name: "ops", Count: 1, On: true}},
				Pager: pager{Tags: []string{"ops"}, ClearTagsURL: "/resources/"},
			})
			body := response.Body.String()
			for _, want := range []string{
				`<html lang="` + tc.locale + `"`,
				`class="tag-sidebar" aria-label="` + tc.tags + `"`,
				`placeholder="` + tc.search + `" aria-label="` + tc.search + `"`,
				`data-tag-empty hidden>` + tc.empty + `</p>`,
				`class="txt tag-clear" id="tag-clear" href="/resources/">` + tc.clear + `</a>`,
				`name="tag" value="ops" checked`,
				`data-fb-new="refresh"`,
				`<span>` + tc.refresh + `</span>`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q", want)
				}
			}
		})
	}
}

func TestDashboardFragmentKeepsPageShellOutOfResponse(t *testing.T) {
	app := localizedApp()
	request := httptest.NewRequest(http.MethodGet, "https://cfg.test/resources/?tag=ops", nil)
	request.Header.Set(partsHeader, "1")
	response := httptest.NewRecorder()
	app.renderTemplate(response, request, http.StatusOK, "dashboard.html", pageData{
		Tags:  []tagChip{{Name: "ops", On: true}},
		Pager: pager{Tags: []string{"ops"}, ClearTagsURL: "/resources/"},
	})
	body := response.Body.String()
	for _, want := range []string{
		`id="resource-count"`, `id="resource-results"`, `id="resource-filters"`,
		`id="tag-clear"`, `<template id="resource-selected-tags"><input type="checkbox" name="tag" value="ops" checked>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("fragment missing %q", want)
		}
	}
	if strings.Contains(body, "<!doctype html>") || strings.Contains(body, "data-tag-sidebar") {
		t.Error("fragment includes the page shell or tag sidebar")
	}
}

func TestDashboardDropsOnlyUnusedTags(t *testing.T) {
	db, user, file := testDatabase(t)
	ctx := t.Context()
	c := newVersionClient(t, db, user)
	const gone = "bbbbbbbbbbbbbbbbbbbbbbbb"
	other, err := db.CreateResource(ctx, user.ID, "Other", "other.txt", []byte("other"), "")
	if err != nil {
		t.Fatal(err)
	}
	set := func(id string, tags ...string) {
		t.Helper()
		if _, err := db.SetResourceTags(ctx, user.ID, id, tags); err != nil {
			t.Fatal(err)
		}
	}
	set(file.ID, gone, "Ops")
	set(other.ID, "Ops", "keep")
	if body := c.page("/resources/?tag=" + gone); !strings.Contains(body, `name="tag" value="`+gone+`" checked`) {
		t.Fatal("missing original tag")
	}
	if _, err := db.TrashResource(ctx, user.ID, file.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ path, want string }{
		{"/resources/?tag=" + gone, "/resources/"},
		{"/resources/?tag=" + gone + "&tag=ops&kind=resource&q=Other&view=list&cursor=stale", "/resources/?kind=resource&q=Other&tag=ops&view=list"},
	} {
		for _, rec := range []*httptest.ResponseRecorder{c.do(http.MethodGet, tc.path, nil), c.parts(http.MethodGet, tc.path, nil)} {
			if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != tc.want {
				t.Fatalf("%s: got %d %q, want redirect to %q", tc.path, rec.Code, rec.Header().Get("Location"), tc.want)
			}
		}
	}
	if body := c.page("/resources/"); strings.Contains(body, gone) || !strings.Contains(body, "<span>Ops</span><small>1</small>") {
		t.Fatal("stale sidebar or suggestions")
	}
	if _, err := db.RestoreResource(ctx, user.ID, file.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if body := c.page("/resources/?tag=" + gone); !strings.Contains(body, "<span>"+gone+"</span><small>1</small>") {
		t.Fatal("trash restore lost tag")
	}
	for _, path := range []string{"/resources/?tag=ops&q=absent", "/resources/?tag=OPS&kind=quick", "/resources/?tag=keep&tag=" + gone} {
		for _, body := range []string{c.page(path), c.partsPage(path)} {
			if !strings.Contains(body, `data-total-count="0"`) || !strings.Contains(body, `name="tag"`) {
				t.Fatalf("lost a valid empty filter: %s", path)
			}
		}
	}
	set(file.ID)
	set(other.ID)
	if rec := c.parts(http.MethodGet, "/resources/?tag=Ops", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/resources/" {
		t.Fatal("last untag left an active filter")
	}
	if body := c.page("/resources/"); strings.Contains(body, "data-tag-sidebar") || strings.Contains(body, "data-tag-pick=") {
		t.Fatal("empty tag sidebar still visible")
	}
}

func TestDashboardConditionalRefresh(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := t.Context()
	c := signedIn(t, db, u)
	cookies := []*http.Cookie{{Name: sessionCookie, Value: c.session}, {Name: csrfCookie, Value: c.csrf}}
	var rev string
	check := func(changed bool) {
		t.Helper()
		reply := httptestRequest(c.app, http.MethodGet, dashboardPath, nil, cookies, revisionHeader, rev)
		if reply.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("private response may be cached")
		}
		if !changed {
			if reply.Code != http.StatusNoContent || reply.Body.Len() != 0 {
				t.Fatalf("unchanged dashboard sent %d (%d bytes)", reply.Code, reply.Body.Len())
			}
			return
		}
		_, value, ok := strings.Cut(reply.Body.String(), `data-dashboard-revision="`)
		next, _, _ := strings.Cut(value, `"`)
		if reply.Code != http.StatusOK || !ok || next == "" || next == rev {
			t.Fatalf("missing new revision, status %d", reply.Code)
		}
		rev = next
	}
	check(true)
	check(false)
	if res := httptestRequest(c.app, http.MethodGet, dashboardPath, nil, nil, revisionHeader, rev); res.Code == http.StatusNoContent || res.Code == http.StatusOK {
		t.Fatal("revision bypassed authentication")
	}
	if _, err := db.SetResourceTags(ctx, u.ID, r.ID, []string{"new"}); err != nil {
		t.Fatal(err)
	}
	check(true)
	check(false)
	if _, err := db.CreateFolder(ctx, u.ID, "", "docs"); err != nil {
		t.Fatal(err)
	}
	check(true)
	if _, err := db.CreateShare(ctx, u.ID, r.ID, "test", time.Hour, 0); err != nil {
		t.Fatal(err)
	}
	check(true)
	if _, err := db.AppendResource(ctx, u.ID, r.ID, "c695b2a6-69c8-4b90-8a83-10293d5531bf", []byte("append"), 1024); err != nil {
		t.Fatal(err)
	}
	check(true)
	if _, err := db.TrashResource(ctx, u.ID, r.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	check(true)
	check(false)
	if _, err := db.RestoreResource(ctx, u.ID, r.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	check(true)
}
