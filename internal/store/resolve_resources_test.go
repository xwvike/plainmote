package store

import (
	"context"
	"strings"
	"testing"
)

func TestResolveResources(t *testing.T) {
	db, user, resource := testDatabase(t)
	ctx := context.Background()
	other, err := db.CreateResource(ctx, user.ID, "nginx", "nginx.conf", []byte("listen 80;\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	twin, err := db.CreateResource(ctx, user.ID, "example.conf", "twin.conf", []byte("x\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := db.UpsertUser(ctx, "999", "stranger", "", "")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := db.CreateResource(ctx, stranger.ID, "nginx", "nginx.conf", []byte("theirs\n"), "")
	if err != nil {
		t.Fatal(err)
	}

	ids := func(ref string) []string {
		t.Helper()
		found, err := db.ResolveResources(ctx, user.ID, ref)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range found {
			out = append(out, r.ID)
		}
		return out
	}
	if got := ids(other.ID); len(got) != 1 || got[0] != other.ID {
		t.Fatalf("by id: %v", got)
	}
	if got := ids(strings.ToUpper(other.ID[:8])); len(got) != 1 || got[0] != other.ID {
		t.Fatalf("by prefix: %v", got)
	}
	if got := ids(other.ID[:5]); len(got) != 0 {
		t.Fatalf("a prefix under six characters matches nothing: %v", got)
	}
	if got := ids("nginx.conf"); len(got) != 1 || got[0] != other.ID {
		t.Fatalf("by filename, own resources only: %v", got)
	}
	if got := ids("example.conf"); len(got) != 2 {
		t.Fatalf("a name and a filename alike are both reported: %v (%s %s)", got, resource.ID, twin.ID)
	}
	if got := ids(foreign.ID); len(got) != 0 {
		t.Fatal("another account's resource resolved")
	}
	if got := ids("%"); len(got) != 0 {
		t.Fatalf("a wildcard is not a reference: %v", got)
	}
	listed, _, err := db.ListResources(ctx, user.ID, "nginx", 10, 0)
	if err != nil || len(listed) != 1 || listed[0].ContentSize == 0 || listed[0].Version != 1 {
		t.Fatalf("the listing carries size and version: %+v %v", listed, err)
	}
}
