package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestIncrementalReaders(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	read := func(cursor string, n int) ContentPage {
		t.Helper()
		page, err := db.ReadIncrement(ctx, u.ID, r.ID, cursor, n)
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	start := read("", 100)
	if start.Text != "answer=42\n" || start.More {
		t.Fatal(start)
	}
	migrateBatch(t, db, "inline", true, 1, 1)
	if p := read(start.Cursor, 4); p.Text != "" || p.Cursor != start.Cursor {
		t.Fatal("migration lost position")
	}
	add := func(s string) {
		if _, err := db.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte(s), 1<<20); err != nil {
			t.Fatal(err)
		}
	}
	add("a📝")
	add("你好")
	p := read(start.Cursor, 4)
	if p.Text != "a" || !p.More {
		t.Fatal(p)
	}
	add("!")
	if second := read(start.Cursor, 100); second.Text != "a📝你好!" || second.More {
		t.Fatal(second)
	}
	for _, want := range []string{"📝", "你", "好!"} {
		p = read(p.Cursor, 4)
		if p.Text != want {
			t.Fatalf("%+v want %q", p, want)
		}
	}
	if p.More {
		t.Fatal("unexpected continuation")
	}
	for _, bad := range []string{"!", "A" + start.Cursor, start.Cursor[:len(start.Cursor)-2], strings.Repeat("x", 300)} {
		if _, err := db.ReadIncrement(ctx, u.ID, r.ID, bad, 4); !errors.Is(err, ErrResync) {
			t.Fatal(err)
		}
	}
	other, err := db.CreateResource(ctx, u.ID, "new", "new.md", []byte("other"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ReadIncrement(ctx, u.ID, other.ID, p.Cursor, 4); !errors.Is(err, ErrResync) {
		t.Fatal("cross resource cursor", err)
	}
	if _, err := db.ReadIncrement(ctx, uuid.NewString(), r.ID, p.Cursor, 4); !errors.Is(err, ErrNotFound) {
		t.Fatal("cross owner", err)
	}
	save(t, db, u, r, "new text")
	if _, err := db.ReadIncrement(ctx, u.ID, r.ID, p.Cursor, 4); !errors.Is(err, ErrResync) {
		t.Fatal("replaced", err)
	}
	now := read("", 100)
	if _, err = db.RestoreVersion(ctx, u.ID, r.ID, p.Version); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{p.Cursor, now.Cursor} {
		if _, err := db.ReadIncrement(ctx, u.ID, r.ID, token, 4); !errors.Is(err, ErrResync) {
			t.Fatal("restore", err)
		}
	}
	if _, err = db.TrashResource(ctx, u.ID, r.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ReadIncrement(ctx, u.ID, r.ID, p.Cursor, 4); !errors.Is(err, ErrNotFound) {
		t.Fatal("trash", err)
	}
}

func TestTailOnlyReadWithoutBucket(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	first, err := db.ReadIncrement(ctx, u.ID, r.ID, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	db.blobs = nil
	if _, err = db.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("tail"), 100); err != nil {
		t.Fatal(err)
	}
	p, err := db.ReadIncrement(ctx, u.ID, r.ID, first.Cursor, 100)
	if err != nil || p.Text != "tail" {
		t.Fatalf("%+v %v", p, err)
	}
}
