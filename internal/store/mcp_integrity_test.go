package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestSaveTextAfterConcurrentRename(t *testing.T) {
	d, u, source := testDatabase(t)
	ctx := t.Context()
	newName, newFile := "New name", "changed.txt"
	if err := d.PatchResourceMetadata(ctx, u.ID, source.ID, &newName, &newFile); err != nil {
		t.Fatal(err)
	}
	edit := ResourceEdit{Content: []byte("changed\n"), ContentEncoding: source.ContentEncoding, BaseVersion: 1}
	// Both edits started from the original V1. Reject competing explicit
	// names but merge the edit that leaves those fields alone.
	competing := "competing"
	if _, err := d.SaveTextEdit(ctx, u.ID, source, edit, &competing, nil); !errors.Is(err, ErrVersionConflict) {
		t.Fatal(err)
	}
	got, err := d.SaveTextEdit(ctx, u.ID, source, edit, nil, nil)
	if err != nil || got.Name != newName || got.Filename != newFile || got.Version != 2 {
		t.Fatal(got, err)
	}
	h, text := readCurrent(t, d, u, source.ID)
	if h.Name != newName || h.Filename != newFile || text != "changed\n" {
		t.Fatal(h, text)
	}
}

func TestEnsureFolderPathAtomic(t *testing.T) {
	d, u, _ := testDatabase(t)
	ctx := t.Context()
	if _, _, err := d.EnsureFolderPath(ctx, u.ID, "", []string{"a", strings.Repeat("x", FolderNameMaxRunes+1)}); err == nil {
		t.Fatal("accepted invalid suffix")
	}
	if folders, err := d.ListFoldersWithCounts(ctx, u.ID); err != nil || len(folders) != 0 {
		t.Fatal(folders, err)
	}
	type outcome struct {
		id      string
		created bool
		err     error
	}
	const writers = 8
	results := make(chan outcome, writers)
	for range writers {
		go func() {
			f, created, err := d.EnsureFolderPath(ctx, u.ID, "", []string{"a", "b"})
			results <- outcome{f.ID, created, err}
		}()
	}
	var id string
	created := 0
	for range writers {
		r := <-results
		if r.err != nil || r.id == "" || (id != "" && r.id != id) {
			t.Error(r)
		}
		id = r.id
		if r.created {
			created++
		}
	}
	if created != 1 {
		t.Fatal(created)
	}
	if f, newPath, err := d.EnsureFolderPath(ctx, u.ID, "", []string{"A", "B"}); err != nil || newPath || f.ID != id {
		t.Fatal(f, err)
	}
}

func TestLegacyAgentReceiptUpgrade(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	a := testAgent(t, d, u, "append")
	request := uuid.NewString()
	add := func(id string) (AppendResult, error) {
		return d.AppendAsAgent(ctx, u.ID, id, request, []byte("added"), 1024, a)
	}
	if _, err := add(r.ID); err != nil {
		t.Fatal(err)
	}
	// Direct UUID requests on older releases had only a receipt.
	if _, err := d.db.Exec(ctx, "DELETE FROM agent_append_targets"); err != nil {
		t.Fatal(err)
	}
	if err := d.initializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	other, err := d.CreateResource(ctx, u.ID, "other", "other.txt", []byte("other\n"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := add(other.ID); !errors.Is(err, ErrAppendConflict) {
		t.Fatal(err)
	}
	if got, err := add(r.ID); err != nil || !got.Replayed {
		t.Fatal(got, err)
	}
}
