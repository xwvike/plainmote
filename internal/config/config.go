package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/mail"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"plainmote/internal/auth"
)

type Config struct {
	Listen           string
	DatabaseURL      string
	BlobEndpoint     string
	BlobBucket       string
	R2AnalyticsToken string
	BlobRegion       string
	BlobAccessKey    string
	BlobSecretKey    string
	PublicURL        string
	AnonymousEnabled bool
	MCPCollaboration bool
	AppendCompaction bool
	// DevLogin enables a loopback-only local sign-in shortcut for development.
	// Load refuses it unless PublicURL is an http:// loopback origin.
	DevLogin       bool
	TrustedProxies []netip.Prefix
	// VisitorLocation names who tells the service where a caller is; empty
	// means nobody does and access history has no location.
	VisitorLocation string
	SessionTTL      time.Duration
	LogRetention    time.Duration
	MaxContent      int64
	D2              bool
	InlineText      bool
	// A sign-in provider is offered only with both its client ID and secret.
	GitHubID         string
	GitHubSecret     string
	GoogleID         string
	GoogleSecret     string
	RegistrationMode auth.RegistrationMode
	TokenKey         []byte
	Operator         string
	ContactEmail     string
	// SourceURL is where this deployment's source code is published. Under
	// the AGPL, a deployment of modified code must point at its own.
	SourceURL string
	// AdminKeys are the Ed25519 public keys allowed to call the admin
	// interface; none means there is no admin interface. AdminOrigins are the
	// browser origins allowed to call it across sites.
	AdminKeys    []ed25519.PublicKey
	AdminOrigins []string
	// IndexNowKey, when set, is published at /<key>.txt and used to tell
	// search engines about the public pages as the service starts.
	IndexNowKey string
}

// LocationCloudflare reads the visitor location headers Cloudflare adds in
// front of the service.
const LocationCloudflare = "cloudflare"

// DefaultSourceURL is the upstream repository.
const DefaultSourceURL = "https://github.com/xwvike/plainmote"

// Load reads deployment settings from the process environment. The service
// has no configuration file and no writable local state.
func Load() (Config, error) {
	cfg := Config{
		Listen:           env("PLAINMOTE_LISTEN", ":8964"),
		DatabaseURL:      strings.TrimSpace(os.Getenv("DATABASE_URL")),
		BlobEndpoint:     strings.TrimSpace(os.Getenv("PLAINMOTE_BLOB_ENDPOINT")),
		R2AnalyticsToken: strings.TrimSpace(os.Getenv("PLAINMOTE_R2_ANALYTICS_TOKEN")),
		BlobBucket:       strings.TrimSpace(os.Getenv("PLAINMOTE_BLOB_BUCKET")),
		BlobRegion:       env("PLAINMOTE_BLOB_REGION", "auto"),
		BlobAccessKey:    strings.TrimSpace(os.Getenv("PLAINMOTE_BLOB_ACCESS_KEY")),
		BlobSecretKey:    strings.TrimSpace(os.Getenv("PLAINMOTE_BLOB_SECRET_KEY")),
		PublicURL:        strings.TrimRight(strings.TrimSpace(os.Getenv("PLAINMOTE_PUBLIC_URL")), "/"),
		GitHubID:         strings.TrimSpace(os.Getenv("GITHUB_CLIENT_ID")),
		GitHubSecret:     strings.TrimSpace(os.Getenv("GITHUB_CLIENT_SECRET")),
		GoogleID:         strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_ID")),
		GoogleSecret:     strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_SECRET")),
	}

	for _, required := range []struct{ name, value string }{
		{"DATABASE_URL", cfg.DatabaseURL},
		{"PLAINMOTE_PUBLIC_URL", cfg.PublicURL},
		{"PLAINMOTE_BLOB_ENDPOINT", cfg.BlobEndpoint},
		{"PLAINMOTE_BLOB_BUCKET", cfg.BlobBucket},
		{"PLAINMOTE_BLOB_ACCESS_KEY", cfg.BlobAccessKey},
		{"PLAINMOTE_BLOB_SECRET_KEY", cfg.BlobSecretKey},
		{"PLAINMOTE_TOKEN_KEY", strings.TrimSpace(os.Getenv("PLAINMOTE_TOKEN_KEY"))},
	} {
		if required.value == "" {
			return Config{}, fmt.Errorf("%s is required", required.name)
		}
	}
	devLogin, err := parseBool("PLAINMOTE_DEV_LOGIN", false)
	if err != nil {
		return Config{}, err
	}
	cfg.DevLogin = devLogin
	if !cfg.GitHubConfigured() && !cfg.GoogleConfigured() && !cfg.DevLogin {
		return Config{}, errors.New("no sign-in method: set GITHUB_CLIENT_ID and GITHUB_CLIENT_SECRET, or GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET")
	}

	registrationMode, err := auth.ParseRegistrationMode(env("PLAINMOTE_REGISTRATION_MODE", string(auth.RegistrationClosed)))
	if err != nil {
		return Config{}, err
	}
	cfg.RegistrationMode = registrationMode

	parsedPublicURL, err := url.Parse(cfg.PublicURL)
	if err != nil || parsedPublicURL.Scheme == "" || parsedPublicURL.Host == "" ||
		(parsedPublicURL.Scheme != "http" && parsedPublicURL.Scheme != "https") ||
		parsedPublicURL.Path != "" || parsedPublicURL.RawQuery != "" || parsedPublicURL.Fragment != "" {
		return Config{}, errors.New("PLAINMOTE_PUBLIC_URL must be an absolute HTTP(S) origin without a path")
	}
	if cfg.DevLogin && (parsedPublicURL.Scheme != "http" || !isLoopbackHost(parsedPublicURL.Hostname())) {
		return Config{}, errors.New("PLAINMOTE_DEV_LOGIN is only allowed when PLAINMOTE_PUBLIC_URL is an http:// loopback origin")
	}

	// Off unless asked for, like every other switch here that widens what the
	// service accepts. An open write endpoint is a decision, not a default:
	// plenty of deployments of this are an internal tool where nobody outside
	// should be able to put anything in at all.
	cfg.AnonymousEnabled, err = parseBool("PLAINMOTE_ANONYMOUS", false)
	if err != nil {
		return Config{}, err
	}
	cfg.TrustedProxies, err = parseTrustedProxies(os.Getenv("PLAINMOTE_TRUSTED_PROXIES"))
	if err != nil {
		return Config{}, err
	}
	// The location headers are as forgeable as any other: they are believed
	// only from a trusted proxy, so turning this on without one is a mistake
	// worth refusing rather than a switch that silently does nothing.
	switch cfg.VisitorLocation = strings.ToLower(strings.TrimSpace(os.Getenv("PLAINMOTE_VISITOR_LOCATION"))); cfg.VisitorLocation {
	case "":
	case LocationCloudflare:
		if len(cfg.TrustedProxies) == 0 {
			return Config{}, errors.New("PLAINMOTE_VISITOR_LOCATION requires PLAINMOTE_TRUSTED_PROXIES")
		}
	default:
		return Config{}, fmt.Errorf("PLAINMOTE_VISITOR_LOCATION must be empty or %s", LocationCloudflare)
	}
	cfg.SessionTTL, err = parseDuration("PLAINMOTE_SESSION_TTL", 30*24*time.Hour)
	if err != nil {
		return Config{}, err
	}
	cfg.LogRetention, err = parseRetention("PLAINMOTE_LOG_RETENTION", 30*24*time.Hour)
	if err != nil {
		return Config{}, err
	}
	maxContentMiB, err := parsePositiveInt("PLAINMOTE_MAX_CONTENT_MIB", 10)
	if err != nil {
		return Config{}, err
	}
	cfg.MaxContent = int64(maxContentMiB) << 20
	cfg.MCPCollaboration, err = parseBool("PLAINMOTE_MCP_COLLABORATION", false)
	if err != nil {
		return Config{}, err
	}
	cfg.AppendCompaction, err = parseBool("PLAINMOTE_APPEND_COMPACTION", false)
	if err != nil {
		return Config{}, err
	}
	cfg.D2, err = parseBool("PLAINMOTE_D2", false)
	if err != nil {
		return Config{}, err
	}
	cfg.InlineText, err = parseBool("PLAINMOTE_INLINE_TEXT", false)
	if err != nil {
		return Config{}, err
	}
	cfg.TokenKey, err = ParseTokenKey(os.Getenv("PLAINMOTE_TOKEN_KEY"))
	if err != nil {
		return Config{}, err
	}
	// The contact address is what publishes the privacy policy and terms: both
	// tell the reader to write to it, so without one there is nothing to show.
	cfg.Operator = strings.TrimSpace(os.Getenv("PLAINMOTE_OPERATOR"))
	cfg.ContactEmail, err = parseContactEmail(os.Getenv("PLAINMOTE_CONTACT_EMAIL"))
	if err != nil {
		return Config{}, err
	}
	cfg.SourceURL, err = parseSourceURL(env("PLAINMOTE_SOURCE_URL", DefaultSourceURL))
	if err != nil {
		return Config{}, err
	}
	cfg.IndexNowKey, err = parseIndexNowKey(os.Getenv("PLAINMOTE_INDEXNOW_KEY"))
	if err != nil {
		return Config{}, err
	}
	cfg.AdminKeys, err = parseAdminKeys(os.Getenv("PLAINMOTE_ADMIN_KEYS"))
	if err != nil {
		return Config{}, err
	}
	cfg.AdminOrigins, err = parseAdminOrigins(os.Getenv("PLAINMOTE_ADMIN_ORIGINS"))
	if err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

// parseAdminKeys reads Base64 Ed25519 public keys, comma-separated. More than
// one lets a new key be put in place before the old one is taken out.
func parseAdminKeys(value string) ([]ed25519.PublicKey, error) {
	var keys []ed25519.PublicKey
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(part)
		if err != nil {
			raw, err = base64.RawURLEncoding.DecodeString(part)
		}
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return nil, errors.New("PLAINMOTE_ADMIN_KEYS must be Base64 Ed25519 public keys (32 bytes each), comma-separated")
		}
		keys = append(keys, ed25519.PublicKey(raw))
	}
	return keys, nil
}

// parseAdminOrigins reads browser origins - scheme, host and port, nothing
// after - that may call the admin interface from another site.
func parseAdminOrigins(value string) ([]string, error) {
	var origins []string
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		parsed, err := url.Parse(part)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
			(parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
			return nil, fmt.Errorf("PLAINMOTE_ADMIN_ORIGINS: %q is not an origin such as https://admin.example.com", part)
		}
		origins = append(origins, parsed.Scheme+"://"+strings.ToLower(parsed.Host))
	}
	return origins, nil
}

// parseSourceURL takes an absolute http(s) address: it is a link every page
// carries, so anything else would be a broken or unsafe link on all of them.
func parseSourceURL(value string) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return "", fmt.Errorf("PLAINMOTE_SOURCE_URL must be an http(s) address such as %s", DefaultSourceURL)
	}
	return value, nil
}

// parseIndexNowKey takes what the IndexNow protocol allows: 8 to 128
// letters, digits and dashes.
func parseIndexNowKey(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	valid := len(value) >= 8 && len(value) <= 128
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			valid = false
		}
	}
	if !valid {
		return "", errors.New("PLAINMOTE_INDEXNOW_KEY must be 8 to 128 letters, digits or dashes, such as the output of openssl rand -hex 16")
	}
	return value, nil
}

func (c Config) GitHubConfigured() bool { return c.GitHubID != "" && c.GitHubSecret != "" }

func (c Config) GoogleConfigured() bool { return c.GoogleID != "" && c.GoogleSecret != "" }

func env(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func parseBool(name string, fallback bool) (bool, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean: %w", name, err)
	}
	return parsed, nil
}

func parseDuration(name string, fallback time.Duration) (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", name)
	}
	return parsed, nil
}

// parseRetention is parseDuration plus an explicit zero, meaning keep records
// for good. An empty variable already means "use the default".
func parseRetention(name string, fallback time.Duration) (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	if value == "0" {
		return 0, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration, or 0 to keep records for good", name)
	}
	return parsed, nil
}

func parsePositiveInt(name string, fallback int) (int, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return parsed, nil
}

func parseTrustedProxies(value string) ([]netip.Prefix, error) {
	items := strings.Split(value, ",")
	prefixes := make([]netip.Prefix, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(item)
		if err != nil {
			address, addressErr := netip.ParseAddr(item)
			if addressErr != nil {
				return nil, fmt.Errorf("invalid trusted proxy %q: use an IP address or CIDR", item)
			}
			prefix = netip.PrefixFrom(address, address.BitLen())
		}
		prefix = prefix.Masked()
		if key := prefix.String(); !seen[key] {
			seen[key] = true
			prefixes = append(prefixes, prefix)
		}
	}
	return prefixes, nil
}

// ParseTokenKey accepts the same token key encodings for the service and offline backups.
func ParseTokenKey(raw string) ([]byte, error) {
	value := strings.TrimSpace(raw)
	if decoded, err := hex.DecodeString(value); err == nil && len(decoded) == 32 {
		return decoded, nil
	}
	if decoded, err := base64.StdEncoding.DecodeString(value); err == nil && len(decoded) == 32 {
		return decoded, nil
	}
	if len(value) == 32 {
		return []byte(value), nil
	}
	return nil, errors.New("PLAINMOTE_TOKEN_KEY must be 32 bytes, 64 hex characters, or base64")
}

// parseContactEmail takes a bare address only. A display name or angle
// brackets would end up inside a mailto: link and on the page as typed.
func parseContactEmail(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	address, err := mail.ParseAddress(value)
	if err != nil || address.Name != "" || address.Address != value {
		return "", fmt.Errorf("PLAINMOTE_CONTACT_EMAIL must be a bare email address such as ops@example.com")
	}
	return value, nil
}
