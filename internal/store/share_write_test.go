package store

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func checkSharedEntry(t *testing.T, body []byte, prefix, addition string) {
	t.Helper()
	entry := regexp.MustCompile(`^\n\n---\n\n> [0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}:[0-9]{2} UTC · link #[a-f0-9]{8}( · curl)?\n\n`)
	rest, ok := strings.CutPrefix(string(body), prefix)
	header := entry.FindString(rest)
	if !ok || header == "" || rest[len(header):] != addition {
		t.Fatalf("unexpected entry %.160q", body)
	}
}

func TestSharedAppend(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := context.Background()
	l, err := d.CreateShare(ctx, u.ID, r.ID, "", 0, 1)
	if err != nil || l.Permission != "read" {
		t.Fatal(err, l.Permission)
	}
	key := uuid.NewString()
	appendOne := func(body string) (AppendResult, error) {
		return d.AppendShared(ctx, l.Token, key, "", []byte(body), 1024, RequestMeta{})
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
	if _, err := d.AppendShared(ctx, l.Token, uuid.NewString(), "", []byte("again"), 1024, RequestMeta{}); !errors.Is(err, ErrNotFound) {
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
	body, err := d.ReadContent(ctx, current)
	if err != nil {
		t.Fatal(err)
	}
	checkSharedEntry(t, body, "answer=42\n", "tail")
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
	if _, err := d.AppendShared(ctx, l.Token, uuid.NewString(), "", []byte("tail"), 1024, RequestMeta{}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.EditShared(ctx, l.Token, nil, []byte("updated"), 1024, RequestMeta{}); err != nil {
		t.Fatal(err)
	}
	v, err := d.VersionForOwner(ctx, u.ID, r.ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	data, err := d.ReadVersion(ctx, v)
	if err != nil {
		t.Fatal(err)
	}
	checkSharedEntry(t, data, "answer=42\n", "tail")
	if err := d.UpdateResource(ctx, u.ID, r.ID, r.Name, "photo.png", []byte("\x89PNG\r\n\x1a\n..."), ""); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		if _, err := d.AppendShared(ctx, l.Token, uuid.NewString(), "", []byte("x"), 1024, RequestMeta{}); !errors.Is(err, ErrNotFound) {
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
	_, err = d.AppendShared(ctx, l.Token, uuid.NewString(), "", []byte("tail"), 1024, RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	want := "replacement"
	if err := <-done; errors.Is(err, ErrVersionConflict) {
		want = "answer=42\n"
	} else if err != nil {
		t.Fatal(err)
	}
	saved, err := d.ResourceForOwner(ctx, u.ID, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	body, err := d.ReadContent(ctx, saved)
	if err != nil {
		t.Fatal(err)
	}
	checkSharedEntry(t, body, want, "tail")
}

func TestSharedEntryLimitsAndPrivacy(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := context.Background()
	l, err := d.CreateShareWithPermission(ctx, u.ID, r.ID, "private-name", 0, 0, "append")
	if err != nil {
		t.Fatal(err)
	}
	meta := RequestMeta{RemoteIP: "192.0.2.1", UserAgent: "curl/8 secret-device"}
	key := uuid.NewString()
	data := strings.Repeat("界", MaxAppendBytes/3) + "!"
	if _, err := d.AppendShared(ctx, l.Token, key, "", []byte(data), r.ContentSize+MaxAppendBytes, meta); !errors.Is(err, ErrAppendLimit) {
		t.Fatal(err)
	}
	a, err := d.AppendShared(ctx, l.Token, key, "", []byte(data), maxAppendDocument, meta)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := d.AppendShared(ctx, l.Token, key, "", []byte(data), maxAppendDocument, RequestMeta{})
	if err != nil || !replay.Replayed || replay.End != a.End {
		t.Fatal(err, replay)
	}
	current, err := d.ResourceForOwner(ctx, u.ID, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	body, err := d.ReadContent(ctx, current)
	if err != nil || int64(len(body)) != a.End || !strings.Contains(string(body), " · curl\n") {
		t.Fatal(err, a)
	}
	checkSharedEntry(t, body, "answer=42\n", data)
	var n, size int64
	if err := d.db.QueryRow(ctx, "SELECT entries,bytes FROM append_usage WHERE scope=$1", u.ID).Scan(&n, &size); err != nil || n != 2 || size != a.End-r.ContentSize {
		t.Fatal(err, n, size)
	}
}

func TestSharedPutDuringCompaction(t *testing.T) {
	for _, body := range []string{"answer=42\ntail", "replacement"} {
		t.Run(body, func(t *testing.T) {
			d, u, r := testDatabase(t)
			ctx := context.Background()
			if _, err := d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("tail"), 1024); err != nil {
				t.Fatal(err)
			}
			l, err := d.CreateShareWithPermission(ctx, u.ID, r.ID, "", 0, 1, "edit")
			if err != nil {
				t.Fatal(err)
			}
			ageTail(t, d, r, "25 hours")
			before, original := readCurrent(t, d, u, r.ID)
			moved := false
			match := func(v Resource) bool {
				if !moved {
					moved = true
					sweep(t, d, int64(len("tail")))
				}
				return v.UpdatedAt.Equal(before.UpdatedAt) && v.Version == before.Version
			}
			got, err := d.EditShared(ctx, l.Token, match, []byte(body), 1024, RequestMeta{})
			if err != nil {
				t.Fatal(err)
			}
			head, content := readCurrent(t, d, u, r.ID)
			want := before.Version
			if body != original {
				want++
			}
			if !moved || head.ContentKey == before.ContentKey || got.Version != want || head.Version != want || content != body {
				t.Fatalf("got %+v version %d content %q", got, head.Version, content)
			}
		})
	}
}

func TestSharedWritesWithMCPReader(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	reader := testAgent(t, d, u, "read")
	link, err := d.CreateShareWithPermission(ctx, u.ID, r.ID, "", 0, 2, "edit")
	if err != nil {
		t.Fatal(err)
	}
	// An unconfirmed read must not block a write through an existing link.
	page, err := d.ReadAgentPage(ctx, u.ID, r.ID, reader, 1024, false)
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.NewString()
	for _, retry := range []bool{false, true} {
		got, err := d.AppendShared(ctx, link.Token, key, "", []byte("tail"), 1024, RequestMeta{})
		if err != nil || got.Replayed != retry || got.Version != r.Version+1 {
			t.Fatalf("append retry=%v: %+v %v", retry, got, err)
		}
	}
	if _, err := d.AckAgentPage(ctx, u.ID, r.ID, reader, page.Ack); err != nil {
		t.Fatal(err)
	}
	tail, err := d.ReadAgentPage(ctx, u.ID, r.ID, reader, 1024, false)
	if err != nil {
		t.Fatal(err)
	}
	checkSharedEntry(t, []byte(tail.Text), "", "tail")
	// The replay left one use for the edit. A full replacement invalidates the old read position.
	got, err := d.EditShared(ctx, link.Token, nil, []byte("new text"), 1024, RequestMeta{})
	if err != nil || got.Version != r.Version+2 {
		t.Fatalf("edit: %+v %v", got, err)
	}
	if _, err := d.AckAgentPage(ctx, u.ID, r.ID, reader, tail.Ack); !errors.Is(err, ErrResync) {
		t.Fatalf("old acknowledgment after edit: %v", err)
	}
}
