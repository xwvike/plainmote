package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"plainmote/internal/blob"
	"plainmote/internal/store"
	"plainmote/internal/testsupport"
)

func TestMigrationCLIRejectsUnexpectedArgs(t *testing.T) {
	for _, args := range [][]string{{"migrate-storage", "--apply"}, {"migrate-storage", "--to", "inline", "--apply", "extra"}, {"migrate-storage", "--force"}, {"migrate"}} {
		if run(args, io.Discard) == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestMigrationRejectsMissingResourceID(t *testing.T) {
	for _, id := range []string{"", "bogus", "00000000-0000-0000-0000-000000000000"} {
		err := run([]string{"migrate-storage", "--to", "d2", "--resource", id, "--apply"}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "nonzero resource UUID") {
			t.Fatalf("unexpected validation for %q: %v", id, err)
		}
	}
}

func TestLocalMigrationCLI(t *testing.T) {
	if os.Getenv("PLAINMOTE_TEST_RUSTFS") != "1" {
		t.Skip("requires local RustFS")
	}
	url := testsupport.DatabaseURL(t)
	cfg := blob.S3Config{Endpoint: "http://127.0.0.1:9000", Region: "us-east-1", Bucket: "plainmote", AccessKey: "plainmote", SecretKey: "plainmote-secret"}
	key := "0123456789abcdef0123456789abcdef"
	for k, v := range map[string]string{"DATABASE_URL": url, "PLAINMOTE_BLOB_ENDPOINT": cfg.Endpoint, "PLAINMOTE_BLOB_BUCKET": cfg.Bucket, "PLAINMOTE_BLOB_ACCESS_KEY": cfg.AccessKey, "PLAINMOTE_BLOB_SECRET_KEY": cfg.SecretKey, "PLAINMOTE_BLOB_REGION": cfg.Region, "PLAINMOTE_PUBLIC_URL": "https://example.test", "PLAINMOTE_TOKEN_KEY": key, "GITHUB_CLIENT_ID": "test", "GITHUB_CLIENT_SECRET": "test"} {
		t.Setenv(k, v)
	}
	ctx := context.Background()
	objects, err := blob.NewS3(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, url, []byte(key), objects)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	u, err := db.UpsertUser(ctx, "123", "test", "Test", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.DeleteAccount(ctx, u.ID); err != nil {
			t.Error(err)
		}
	}()
	r, err := db.CreateResource(ctx, u.ID, "test", "test.txt", []byte("hello"), "")
	if err != nil {
		t.Fatal(err)
	}
	check := func(destination string, apply bool, want string) {
		t.Helper()
		args := []string{"migrate-storage", "--to", destination, "--limit", "1", "--resource", r.ID}
		if apply {
			args = append(args, "--apply")
		}
		var buf bytes.Buffer
		if err := run(args, &buf); err != nil || !strings.Contains(buf.String(), want) {
			t.Fatalf("%v: %s %v", args, buf.String(), err)
		}
	}
	check("inline", false, "batch_candidates=1 batch_bytes=5 committed=0")
	check("inline", true, "committed=1")
	check("inline", true, "batch_candidates=0")
	check("d2", false, "batch_candidates=1 batch_bytes=5 committed=0")
	check("d2", true, "committed=1")
	check("d2", true, "batch_candidates=0")
	if err := run([]string{"migrate-storage", "--to", "object", "--apply"}, io.Discard); err == nil || !strings.Contains(err.Error(), "permanently") {
		t.Fatal(err)
	}
	current, err := db.ResourceForOwner(ctx, u.ID, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.ContentKey == r.ContentKey || current.Version != r.Version {
		t.Fatal("expected new physical key and original logical version")
	}
	if _, err = db.Prune(ctx, 0, current.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if got, err := db.ReadContent(ctx, current); err != nil || string(got) != "hello" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestVerifyCLI(t *testing.T) {
	ctx := t.Context()
	url := testsupport.DatabaseURL(t)
	key := "0123456789abcdef0123456789abcdef"
	for k, v := range map[string]string{
		"DATABASE_URL":              url,
		"PLAINMOTE_BLOB_ENDPOINT":   "http://127.0.0.1:1",
		"PLAINMOTE_BLOB_BUCKET":     "unused",
		"PLAINMOTE_BLOB_ACCESS_KEY": "unused",
		"PLAINMOTE_BLOB_SECRET_KEY": "unused",
		"PLAINMOTE_PUBLIC_URL":      "https://example.test",
		"PLAINMOTE_TOKEN_KEY":       key,
		"GITHUB_CLIENT_ID":          "test",
		"GITHUB_CLIENT_SECRET":      "test",
		"PLAINMOTE_D2":              "true",
	} {
		t.Setenv(k, v)
	}
	db, err := store.OpenWithOptions(ctx, url, []byte(key), testsupport.NewMemoryBlobs(), store.Options{InlineText: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	u, err := db.UpsertUser(ctx, "123", "test", "Test", "")
	if err != nil {
		t.Fatal(err)
	}
	r, err := db.CreateResource(ctx, u.ID, "test", "test.txt", []byte("hello"), "")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err = run([]string{"verify-storage", "--resource", r.ID}, &out); err != nil || !strings.Contains(out.String(), "resources=1 bodies=1 bytes=5") || !strings.Contains(out.String(), "key=unverified") {
		t.Fatal(out.String(), err)
	}
	_, hash, found := strings.Cut(out.String(), "content_sha256=")
	if !found || len(strings.Fields(hash)) == 0 {
		t.Fatal("missing verification digest")
	}
	expected := strings.Fields(hash)[0]
	if err = run([]string{"verify-storage", "--expect-sha256", expected}, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--expect-sha256", ""},
		{"--expect-sha256", strings.Repeat("0", 64)},
		{"--resource", ""},
		{"--resource", r.ID, "--resource", r.ID},
		{"--resource", r.ID, "--limit", "1"},
		{"--after", ""},
		{"--after", "invalid"},
		{"--limit", "-1"},
		{"--apply"},
		{"--require-key"},
		{"anything"},
	} {
		if err = run(append([]string{"verify-storage"}, args...), io.Discard); err == nil {
			t.Fatal(args)
		}
	}
}
