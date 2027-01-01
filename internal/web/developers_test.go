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
		if !strings.Contains(curl, "<title>"+translate(locale, "dev_curl_search_title")+" · PlainMote</title>") {
			t.Errorf("%s missing localized search title", base+"curl")
		}
		if !strings.Contains(curl, `<meta name="robots" content="index, follow, max-image-preview:large">`) {
			t.Errorf("%s missing indexable robots meta tag", base+"curl")
		}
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
			if !strings.Contains(mcp, "<title>"+translate(locale, "dev_mcp_search_title")+" · PlainMote</title>") {
				t.Errorf("%s missing localized search title", base+"mcp")
			}
			if !strings.Contains(mcp, `<meta name="robots" content="index, follow, max-image-preview:large">`) {
				t.Errorf("%s missing indexable robots meta tag", base+"mcp")
			}
			if !strings.Contains(mcp, `<meta name="description" content="`+translate(locale, "dev_mcp_lede")+`">`) {
				t.Errorf("%s missing localized description", base+"mcp")
			}
			glama := `<a href="https://glama.ai/mcp/connectors/io.github.xwvike/plainmote" rel="noopener">Glama</a>`
			if !strings.Contains(mcp, translate(locale, "dev_mcp_lede")+" "+glama) {
				t.Errorf("%s missing Glama in the subtitle", base+"mcp")
			}
			if strings.Contains(curl, "glama.ai") || strings.Contains(curl, ">Glama<") {
				t.Errorf("%s unexpectedly lists Glama", base+"curl")
			}
			for _, old := range []string{"/developers/api", "/api/v1", "HTTP API", "pmt_"} {
				if strings.Contains(curl, old) || strings.Contains(mcp, old) {
					t.Errorf("%s still advertises %s", base, old)
				}
			}
			for _, unwanted := range []string{`id="access"`, `id="agents"`, `class="dev-jumps"`} {
				if strings.Contains(mcp, unwanted) {
					t.Errorf("%s unexpected %q", base+"mcp", unwanted)
				}
			}
			for _, marker := range []string{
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
