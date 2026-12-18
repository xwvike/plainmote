package store

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"testing"
)

func TestSharedAppend(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := context.Background()
	l, err := d.CreateShare(ctx, u.ID, r.ID, "", 0, 1)
	if err != nil || l.Permission != "read" {
		t.Fatal(err, l.Permission)
	}
	key := uuid.NewString()
	appendOne := func(body string) (AppendResult, error) {
		return d.AppendShared(ctx, l.Token, key, []byte(body), 1024, RequestMeta{})
	}
	if _, err := appendOne("tail"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := d.UpdateSharePermission(ctx, u.ID, r.ID, l.ID, "", 0, 1, "append"); err != nil {
		t.Fatal(err)
	}
	results := make(chan bool, 8)
	for range 8 {
		go func() {
			a, err := appendOne("tail")
			if err != nil || a.Version != 2 {
				t.Errorf("%+v %v", a, err)
			}
			results <- a.Replayed
		}()
	}
	fresh := 0
	for range 8 {
		if !<-results {
			fresh++
		}
	}
	if fresh != 1 {
		t.Fatal(fresh)
	}
	if _, err := appendOne("changed"); !errors.Is(err, ErrAppendConflict) {
		t.Fatal(err)
	}
	if _, err := d.AppendShared(ctx, l.Token, uuid.NewString(), []byte("again"), 1024, RequestMeta{}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := d.RevokeLink(ctx, u.ID, r.ID, l.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := appendOne("tail"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	current, err := d.ResourceForOwner(ctx, u.ID, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if body, err := d.ReadContent(ctx, current); err != nil || string(body) != "answer=42\ntail" {
		t.Fatal(string(body), err)
	}
}

func TestShareBinaryReadOnly(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := context.Background()
	for _, filename := range []string{"x.png", "x.mp3", "x.mp4", "x.zip", "x.pdf", "x.svg"} {
		r, err := d.CreateResource(ctx, u.ID, filename, filename, []byte("text"), "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.CreateShareWithPermission(ctx, u.ID, r.ID, "", 0, 0, "append"); !errors.Is(err, ErrNotAppendable) {
			t.Fatal(filename, err)
		}
	}
}
