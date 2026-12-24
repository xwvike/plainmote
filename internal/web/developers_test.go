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
		if old := crawl(app, base+"api"); old.Code != http.StatusMovedPermanently || old.Header().Get("Location") != base+"curl" {
			t.Fatalf("legacy docs did not redirect for %s", base)
		}
		curl := html.UnescapeString(crawl(app, base+"curl").Body.String())
		if !strings.Contains(curl, translate(locale, "dev_curl_limited")) || !strings.Contains(curl, "Retry-After") {
			t.Errorf("%s missing rate limit guidance", base+"curl")
		}
		for _, want := range []string{`id="link-writes"`, translate(locale, "dev_guide_setup"), translate(locale, "share_append"), translate(locale, "share_edit"), "Idempotency-Key:", "If-Match:"} {
			if !strings.Contains(curl, want) {
				t.Errorf("%s missing %q", base+"curl", want)
			}
		}
		for _, enabled := range []bool{false, true} {
			app.cfg.MCPCollaboration = enabled
			mcp := html.UnescapeString(crawl(app, base+"mcp").Body.String())
			for _, old := range []string{"/developers/api", "/api/v1", "HTTP API", "pmt_"} {
				if strings.Contains(curl, old) || strings.Contains(mcp, old) {
					t.Errorf("%s still advertises %s", base, old)
				}
			}
			for _, want := range []string{`id="access"`, translate(locale, "dev_guide_mcp"), `href="` + base + `curl#link-writes"`} {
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

		}
	}
}

func TestWritableLinkDocsWithoutQuickShares(t *testing.T) {
	app := localizedApp()
	app.cfg.AnonymousEnabled = false
	page := crawl(app, "/zh-cn/developers/curl").Body.String()
	if strings.Contains(page, "/paste") || !strings.Contains(page, `id="link-writes"`) {
		t.Error("writable links should remain documented when quick shares are disabled")
	}
}
