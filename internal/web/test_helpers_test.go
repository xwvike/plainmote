package web

import (
	"bytes"
	"context"
	"os"
	"testing"

	"plainmote/internal/auth"
	"plainmote/internal/store"
	"plainmote/internal/testsupport"
)

type upstreamFunc func(context.Context, string) ([]byte, string, error)

func (f upstreamFunc) Fetch(ctx context.Context, rawURL string) ([]byte, string, error) {
	return f(ctx, rawURL)
}

func testDatabase(t *testing.T) (*store.Store, User, Resource) {
	t.Helper()
	return testDatabaseWithOptions(t, store.Options{D2: os.Getenv("PLAINMOTE_TEST_D2") == "1", InlineText: os.Getenv("PLAINMOTE_TEST_INLINE_TEXT") == "1"})
}

func testDatabaseWithOptions(t *testing.T, opts store.Options) (*store.Store, User, Resource) {
	t.Helper()
	return testDatabaseAt(t, testDatabaseURL(t), opts)
}

func testDatabaseAt(t *testing.T, url string, opts store.Options) (*store.Store, User, Resource) {
	t.Helper()
	ctx := context.Background()
	db, err := store.OpenWithOptions(ctx, url, bytes.Repeat([]byte{7}, 32), newMemoryBlobs(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	user, err := db.UpsertUser(ctx, "100", "alice", "Alice", "")
	if err != nil {
		t.Fatal(err)
	}
	resource, err := db.CreateResource(ctx, user.ID, "Example", "example.conf", []byte("answer=42\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	return db, user, resource
}

func testDatabaseURL(t *testing.T) string { return testsupport.DatabaseURL(t) }

func newTestApp(db *store.Store) *App {
	app := &App{db: db, cfg: Config{
		MaxContent: 4 << 20, PublicURL: "https://cfg.test",
		RegistrationMode: auth.RegistrationClosed, AnonymousEnabled: true,
	}}
	app.templates = app.templateSet()
	app.handler = app.routes()
	return app
}

type memoryBlobs = testsupport.MemoryBlobs

func newMemoryBlobs() *memoryBlobs { return testsupport.NewMemoryBlobs() }
