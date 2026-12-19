package config

import (
	"strings"
	"testing"

	"plainmote/internal/auth"
)

func setRequiredEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "postgres://plainmote:secret@postgres/plainmote")
	t.Setenv("PLAINMOTE_BLOB_ENDPOINT", "https://example.r2.cloudflarestorage.com")
	t.Setenv("PLAINMOTE_BLOB_BUCKET", "plainmote")
	t.Setenv("PLAINMOTE_BLOB_ACCESS_KEY", "access")
	t.Setenv("PLAINMOTE_BLOB_SECRET_KEY", "secret")
	t.Setenv("PLAINMOTE_PUBLIC_URL", "https://config.example.com")
	t.Setenv("PLAINMOTE_TOKEN_KEY", "0123456789abcdef0123456789abcdef")
	t.Setenv("GITHUB_CLIENT_ID", "client")
	t.Setenv("GITHUB_CLIENT_SECRET", "secret")
	t.Setenv("PLAINMOTE_REGISTRATION_MODE", "")
}

func TestLoadReadsEnvironment(t *testing.T) {
	setRequiredEnvironment(t)
	t.Setenv("PLAINMOTE_TRUSTED_PROXIES", "127.0.0.1, 172.18.0.0/16, 127.0.0.1/32")
	t.Setenv("PLAINMOTE_SESSION_TTL", "24h")
	t.Setenv("PLAINMOTE_MAX_CONTENT_MIB", "8")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabaseURL == "" || cfg.BlobBucket != "plainmote" || cfg.MaxContent != 8<<20 {
		t.Fatalf("environment was not loaded: %+v", cfg)
	}
	if cfg.SessionTTL.Hours() != 24 {
		t.Fatalf("typed values were not parsed: %+v", cfg)
	}
	if len(cfg.TrustedProxies) != 2 {
		t.Fatalf("got %d trusted proxies, want 2", len(cfg.TrustedProxies))
	}
	if cfg.RegistrationMode != auth.RegistrationClosed {
		t.Fatalf("default registration mode = %q, want closed", cfg.RegistrationMode)
	}
}

func TestLoadRegistrationPolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    string
		want    auth.RegistrationMode
		wantErr bool
	}{
		{name: "open", mode: "open", want: auth.RegistrationOpen},
		{name: "closed", mode: "closed", want: auth.RegistrationClosed},
		{name: "allowlist is gone", mode: "allowlist", wantErr: true},
		{name: "invalid mode", mode: "opne", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRequiredEnvironment(t)
			t.Setenv("PLAINMOTE_REGISTRATION_MODE", tc.mode)
			cfg, err := Load()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("invalid registration policy was accepted: %+v", cfg)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.RegistrationMode != tc.want {
				t.Fatalf("mode = %q, want %q", cfg.RegistrationMode, tc.want)
			}
		})
	}
}

func TestLoadFailsFastOnMissingRequiredValue(t *testing.T) {
	setRequiredEnvironment(t)
	t.Setenv("DATABASE_URL", "")
	if _, err := Load(); err == nil {
		t.Fatal("missing DATABASE_URL was accepted")
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	for name, value := range map[string]string{
		"PLAINMOTE_TRUSTED_PROXIES": "docker-network",
		"PLAINMOTE_SESSION_TTL":     "forever",
		"PLAINMOTE_MAX_CONTENT_MIB": "zero",
	} {
		t.Run(name, func(t *testing.T) {
			setRequiredEnvironment(t)
			t.Setenv(name, value)
			if _, err := Load(); err == nil {
				t.Fatalf("invalid %s was accepted", name)
			}
		})
	}
}

func TestLoadVisitorLocation(t *testing.T) {
	for _, tc := range []struct {
		value, proxies string
		want           string
		wantErr        bool
	}{
		{value: "", want: ""},
		{value: " Cloudflare ", proxies: "127.0.0.1", want: LocationCloudflare},
		// Believed only from a trusted proxy, so without one it would never apply.
		{value: "cloudflare", wantErr: true},
		{value: "maxmind", proxies: "127.0.0.1", wantErr: true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			setRequiredEnvironment(t)
			t.Setenv("PLAINMOTE_VISITOR_LOCATION", tc.value)
			t.Setenv("PLAINMOTE_TRUSTED_PROXIES", tc.proxies)
			cfg, err := Load()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("%q was accepted", tc.value)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.VisitorLocation != tc.want {
				t.Fatalf("got %q, want %q", cfg.VisitorLocation, tc.want)
			}
		})
	}
}

func TestLoadContactEmail(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    string
		wantErr bool
	}{
		{value: "", want: ""},
		{value: " ops@example.com ", want: "ops@example.com"},
		{value: "Ops <ops@example.com>", wantErr: true},
		{value: "<ops@example.com>", wantErr: true},
		{value: "not an address", wantErr: true},
	} {
		setRequiredEnvironment(t)
		t.Setenv("PLAINMOTE_CONTACT_EMAIL", tc.value)
		cfg, err := Load()
		if tc.wantErr {
			if err == nil {
				t.Errorf("%q: expected an error", tc.value)
			}
			continue
		}
		if err != nil || cfg.ContactEmail != tc.want {
			t.Errorf("%q: got %q, %v", tc.value, cfg.ContactEmail, err)
		}
	}
}

// Every deployment links to the source it runs: the upstream repository by
// default, or a fork's own address, which has to be a real http(s) link.
func TestLoadSourceURL(t *testing.T) {
	setRequiredEnvironment(t)
	cfg, err := Load()
	if err != nil || cfg.SourceURL != DefaultSourceURL {
		t.Fatalf("default: %q %v", cfg.SourceURL, err)
	}
	t.Setenv("PLAINMOTE_SOURCE_URL", "https://git.example.com/me/plainmote")
	if cfg, err := Load(); err != nil || cfg.SourceURL != "https://git.example.com/me/plainmote" {
		t.Fatalf("fork: %q %v", cfg.SourceURL, err)
	}
	for _, bad := range []string{"javascript:alert(1)", "git.example.com/me", "ftp://example.com/src"} {
		t.Setenv("PLAINMOTE_SOURCE_URL", bad)
		if _, err := Load(); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestAdminKeysAndOrigins(t *testing.T) {
	key := strings.Repeat("A", 43) + "="
	keys, err := parseAdminKeys(" " + key + " , " + key)
	if err != nil || len(keys) != 2 {
		t.Fatalf("two Base64 keys: %v %v", keys, err)
	}
	if keys, err := parseAdminKeys(""); err != nil || keys != nil {
		t.Fatal("no keys is no admin interface, not an error")
	}
	if _, err := parseAdminKeys("dGVzdA=="); err == nil {
		t.Fatal("a key that is not 32 bytes is refused")
	}
	origins, err := parseAdminOrigins("http://localhost:5173, https://Admin.Example.com/")
	if err != nil || len(origins) != 2 || origins[1] != "https://admin.example.com" {
		t.Fatalf("origins: %v %v", origins, err)
	}
	for _, bad := range []string{"localhost:5173", "https://a.example/path", "https://a.example?x=1", "ftp://a.example"} {
		if _, err := parseAdminOrigins(bad); err == nil {
			t.Fatalf("%q is not an origin", bad)
		}
	}
}

func TestLoadDevLoginRequiresLoopbackHTTP(t *testing.T) {
	setRequiredEnvironment(t)
	t.Setenv("PLAINMOTE_DEV_LOGIN", "true")
	// Default PublicURL is https://config.example.com — must be rejected.
	if _, err := Load(); err == nil {
		t.Fatal("PLAINMOTE_DEV_LOGIN on https public domain must be refused")
	}

	t.Setenv("PLAINMOTE_PUBLIC_URL", "https://localhost:8964")
	if _, err := Load(); err == nil {
		t.Fatal("PLAINMOTE_DEV_LOGIN on https://localhost must be refused")
	}

	t.Setenv("PLAINMOTE_PUBLIC_URL", "http://example.com:8964")
	if _, err := Load(); err == nil {
		t.Fatal("PLAINMOTE_DEV_LOGIN on non-loopback http host must be refused")
	}

	for _, okURL := range []string{"http://localhost:8964", "http://127.0.0.1:8964"} {
		t.Setenv("PLAINMOTE_PUBLIC_URL", okURL)
		t.Setenv("GITHUB_CLIENT_ID", "")
		t.Setenv("GITHUB_CLIENT_SECRET", "")
		cfg, err := Load()
		if err != nil || !cfg.DevLogin {
			t.Fatalf("%s: got (%v, %v), want DevLogin=true", okURL, cfg.DevLogin, err)
		}
	}
}

func TestInlineTextRequiresOptIn(t *testing.T) {
	setRequiredEnvironment(t)
	for _, s := range []string{"", "false", "true", "bad"} {
		t.Setenv("PLAINMOTE_INLINE_TEXT", s)
		cfg, err := Load()
		if (err != nil) != (s == "bad") || cfg.InlineText != (s == "true") {
			t.Errorf("flag %q: enabled=%v err=%v", s, cfg.InlineText, err)
		}
	}
}

func TestAppendAPIOptIn(t *testing.T) {
	setRequiredEnvironment(t)
	for _, s := range []string{"", "false", "true", "bad"} {
		t.Setenv("PLAINMOTE_APPEND_API", s)
		cfg, err := Load()
		if (err != nil) != (s == "bad") || cfg.AppendAPI != (s == "true") {
			t.Fatalf("flag %q: enabled=%v err=%v", s, cfg.AppendAPI, err)
		}
	}
}

func TestAppendCompactionOptIn(t *testing.T) {
	setRequiredEnvironment(t)
	for _, s := range []string{"", "false", "true", "bad"} {
		t.Setenv("PLAINMOTE_APPEND_COMPACTION", s)
		cfg, err := Load()
		if (err != nil) != (s == "bad") || cfg.AppendCompaction != (s == "true") {
			t.Fatalf("flag %q: enabled=%v err=%v", s, cfg.AppendCompaction, err)
		}
	}
}

func TestMCPCollaborationOptIn(t *testing.T) {
	setRequiredEnvironment(t)
	t.Setenv("PLAINMOTE_APPEND_API", "false")
	for _, s := range []string{"", "true", "false", "bad"} {
		t.Setenv("PLAINMOTE_MCP_COLLABORATION", s)
		cfg, err := Load()
		if (err != nil) != (s == "bad") || cfg.MCPCollaboration != (s == "true") || cfg.AppendAPI {
			t.Fatal(s, err)
		}
	}
}
