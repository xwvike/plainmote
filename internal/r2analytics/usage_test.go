package r2analytics

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (transport roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return transport(r) }

func TestBucketUsage(t *testing.T) {
	c, err := New("https://00000000000000000000000000000000.eu.r2.cloudflarestorage.com", "prod", "test-token")
	if err != nil {
		t.Fatal(err)
	}
	reply := `{"data":{"viewer":{"accounts":[{"storage":[{"dimensions":{"datetime":"2026-11-29T00:00:00Z"},"max":{"objectCount":71,"payloadSize":76056560,"metadataSize":75}}],"operations":[{"dimensions":{"actionType":"GetObject"},"sum":{"requests":200}},{"dimensions":{"actionType":"ListObjects"},"sum":{"requests":76}},{"dimensions":{"actionType":"FutureAPI"},"sum":{"requests":2}}]}]}}}`
	c.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		var body struct{ Variables map[string]string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if r.URL.Host != "api.cloudflare.com" || r.Header.Get("Authorization") != "Bearer test-token" || body.Variables["bucket"] != "eu_prod" {
			t.Fatal("wrong destination or scope")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	now := time.Now().UTC()
	usage, err := c.Usage(context.Background(), now.Add(-24*time.Hour), now)
	if err != nil || usage.Storage == nil || usage.Storage.Objects != 71 || usage.Classes["B"] != 200 || usage.Classes["A"] != 76 || usage.Classes["other"] != 2 || usage.Operations["GetObject"] != 200 {
		t.Fatalf("usage %+v, err %v", usage, err)
	}
	reply = `{"errors":[{"message":"unavailable"}],"data":{"viewer":{"accounts":[]}}}`
	if _, err = c.Usage(context.Background(), now.Add(-time.Hour), now); err == nil {
		t.Fatal("query failure presented as zero")
	}
	reply = `{"data":{"viewer":{"accounts":[{"storage":[],"operations":[]}]}}}`
	usage, err = c.Usage(context.Background(), now.Add(-time.Hour), now)
	if err != nil || usage.Storage != nil || len(usage.Operations) != 0 {
		t.Fatal("wrong empty sample", usage, err)
	}
}
