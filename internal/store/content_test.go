package store

import (
	"context"
	"io"
	"testing"
)

func TestBodyRangeFollowsSnapshotThroughRestore(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	if err := db.UpdateResource(ctx, u.ID, r.ID, r.Name, r.Filename, []byte("answer=55\n"), ""); err != nil {
		t.Fatal(err)
	}
	v, err := db.VersionForOwner(ctx, u.ID, r.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	current, err := db.ResourceForOwner(ctx, u.ID, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.RestoreVersion(ctx, u.ID, r.ID, 1); err != nil {
		t.Fatal(err)
	}
	check := func(want string) func(io.ReadCloser, int64, error) {
		return func(rc io.ReadCloser, n int64, err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()
			data, err := io.ReadAll(rc)
			if err != nil || n != 2 || string(data) != want {
				t.Fatalf("got %q (%d) want %q: %v", data, n, want, err)
			}
		}
	}
	check("42")(db.OpenVersionRange(ctx, v, 7, 8))
	check("55")(db.OpenContentRange(ctx, current, 7, 8))
}
