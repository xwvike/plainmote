package web

import (
	"html"
	"net/http"
	"strings"
	"testing"
)

func TestDeveloperGuides(t *testing.T) {
	app := localizedApp()
	for _, locale := range []string{"en", "zh-CN", "zh-TW", "ja", "fr", "de"} {
		prefix := localePrefix(locale)
		base := prefix + "/developers/"
		if entry := crawl(app, base); entry.Code != http.StatusFound || entry.Header().Get("Location") != base+"mcp" {
			t.Fatalf("unexpected entry page for %s", base)
		}
		if page := crawl(app, prefix+"/features"); page.Code != http.StatusNotFound {
			t.Errorf("unexpected separate feature page for %s", locale)
		}
		curl := html.UnescapeString(crawl(app, base+"curl").Body.String())
		if !strings.Contains(curl, translate(locale, "dev_curl_limited")) || !strings.Contains(curl, "Retry-After") {
			t.Errorf("%s missing rate limit guidance", base+"curl")
		}
		for _, enabled := range []bool{false, true} {
			app.cfg.MCPCollaboration = enabled
			app.cfg.AppendAPI = !enabled
			mcp := html.UnescapeString(crawl(app, base+"mcp").Body.String())
			for _, want := range []string{`id="access"`, translate(locale, "dev_guide_mcp"), `href="` + base + `api#link-writes"`} {
				if !strings.Contains(mcp, want) {
					t.Errorf("%s missing %q", base+"mcp", want)
				}
			}
			for _, marker := range []string{
				`href="#agents"`, `id="agents"`, translate(locale, "dev_guide_agents"),
				translate(locale, "dev_guide_handoff"), translate(locale, "dev_guide_grants"),
				translate(locale, "dev_ack_increments"), "agent_identity", "append_resource", "read_increments", "ack_increments",
			} {
				if strings.Contains(mcp, marker) != enabled {
					t.Errorf("%s inconsistent %q with collaboration=%v", base+"mcp", marker, enabled)
				}
			}
			api := html.UnescapeString(crawl(app, base+"api").Body.String())
			for _, marker := range []string{"POST /api/v1/resources/{id}/appends", "GET /api/v1/resources/{id}/increments", translate(locale, "dev_api_append"), translate(locale, "dev_api_increments")} {
				if strings.Contains(api, marker) != app.cfg.AppendAPI {
					t.Errorf("%s inconsistent %q with append API=%v", base+"api", marker, app.cfg.AppendAPI)
				}
			}
			for _, want := range []string{`id="link-writes"`, translate(locale, "dev_guide_setup"), translate(locale, "share_append"), translate(locale, "share_edit"), "Idempotency-Key:", "If-Match:"} {
				if !strings.Contains(api, want) {
					t.Errorf("%s missing %q", base+"api", want)
				}
			}
		}
	}
}

func TestWritableLinkDocsWithoutQuickShares(t *testing.T) {
	app := localizedApp()
	app.cfg.AnonymousEnabled = false
	if !strings.Contains(crawl(app, "/zh-cn/developers/api").Body.String(), `id="link-writes"`) {
		t.Error("writable links should remain documented when quick shares are disabled")
	}
}
