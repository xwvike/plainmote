package store

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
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

func TestSharedWriteReplacementAndRestore(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := context.Background()
	l, err := d.CreateShareWithPermission(ctx, u.ID, r.ID, "", 0, 0, "edit")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AppendShared(ctx, l.Token, uuid.NewString(), []byte("tail"), 1024, RequestMeta{}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.EditShared(ctx, l.Token, nil, []byte("updated"), 1024, RequestMeta{}); err != nil {
		t.Fatal(err)
	}
	v, err := d.VersionForOwner(ctx, u.ID, r.ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := d.ReadVersion(ctx, v); err != nil || string(data) != "answer=42\ntail" {
		t.Fatal(err, string(data))
	}
	if err := d.UpdateResource(ctx, u.ID, r.ID, r.Name, "photo.png", []byte("\x89PNG\r\n\x1a\n..."), ""); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		if _, err := d.AppendShared(ctx, l.Token, uuid.NewString(), []byte("x"), 1024, RequestMeta{}); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
	check()
	if _, err := d.RestoreVersion(ctx, u.ID, r.ID, 2); err != nil {
		t.Fatal(err)
	}
	check()
	current, err := d.ResourceForOwner(ctx, u.ID, r.ID)
	if err != nil || !current.ShareWritable() {
		t.Fatal(err, current.Filename)
	}
	if err := d.UpdateSharePermission(ctx, u.ID, r.ID, l.ID, "", 0, 0, "append"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RestoreVersion(ctx, u.ID, r.ID, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RestoreVersion(ctx, u.ID, r.ID, 2); err != nil {
		t.Fatal(err)
	}
	check()
}

// A replacement racing an append must either precede it or fail its
// precondition. The appended bytes must survive both orderings.
func TestSharedConditionalEditAgainstAppend(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := context.Background()
	l, err := d.CreateShareWithPermission(ctx, u.ID, r.ID, "", 0, 0, "edit")
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		<-start
		_, err := d.EditShared(ctx, l.Token, func(current Resource) bool { return current.Version == r.Version }, []byte("replacement"), 1024, RequestMeta{})
		done <- err
	}()
	close(start)
	_, err = d.AppendShared(ctx, l.Token, uuid.NewString(), []byte("tail"), 1024, RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	want := "replacementtail"
	if err := <-done; errors.Is(err, ErrVersionConflict) {
		want = "answer=42\ntail"
	} else if err != nil {
		t.Fatal(err)
	}
	saved, err := d.ResourceForOwner(ctx, u.ID, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if body, err := d.ReadContent(ctx, saved); err != nil || string(body) != want {
		t.Fatal(err, string(body))
	}
}
