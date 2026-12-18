package store

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestTailSnapshot(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	first := bytes.Repeat([]byte("a"), 65535)
	for _, b := range [][]byte{first, []byte("世界")} {
		if _, err := db.db.Exec(ctx, "INSERT INTO content_appends(content_key,start_byte,revision,body) VALUES ($1,$2,$3,$4)", r.ContentKey, r.ContentSize, r.Version+1, b); err != nil {
			t.Fatal(err)
		}
		r.ContentSize += int64(len(b))
		r.AppendBytes += int64(len(b))
		r.Version++
	}
	if _, err := db.db.Exec(ctx, "UPDATE resources SET content_size=$1,append_bytes=$2,version=$3,content_sha256='' WHERE id=$4", r.ContentSize, r.AppendBytes, r.Version, r.ID); err != nil {
		t.Fatal(err)
	}
	want := append([]byte("answer=42\n"), first...)
	want = append(want, []byte("世界")...)
	if got, err := db.ReadContent(ctx, r); err != nil || !bytes.Equal(want, got) {
		t.Fatalf("snapshot %d %v", len(got), err)
	}
	for _, bounds := range [][2]int64{{0, 4}, {8, 13}, {10, 10}, {11, 65548}, {65545, 65550}} {
		rc, n, err := db.OpenContentRange(ctx, r, bounds[0], bounds[1])
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil || n != int64(len(got)) || !bytes.Equal(got, want[bounds[0]:bounds[1]+1]) {
			t.Fatalf("range %v %v", bounds, err)
		}
	}
	save(t, db, u, r, "new")
	v, err := db.VersionForOwner(ctx, u.ID, r.ID, r.Version)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := db.ReadVersion(ctx, v); err != nil || !bytes.Equal(got, want) {
		t.Errorf("history: %v", err)
	}
	if err := db.DeleteVersion(ctx, u.ID, r.ID, r.Version); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.db.QueryRow(ctx, "SELECT count(*) FROM content_appends").Scan(&n); err != nil || n != 0 {
		t.Fatalf("orphan records %d %v", n, err)
	}
}

func TestTailReaderDuringCompaction(t *testing.T) {
	db, u, r := testDatabase(t)
	ctx := context.Background()
	migrateBatch(t, db, "inline", true, 1, 1)
	part := bytes.Repeat([]byte("x"), MaxAppendBytes)
	for range 2 {
		if _, err := db.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), part, 1<<20); err != nil {
			t.Fatal(err)
		}
	}
	head, want := readCurrent(t, db, u, r.ID)
	rc, _, err := db.OpenContent(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	buf := make([]byte, 100)
	if _, err := io.ReadFull(rc, buf); err != nil {
		t.Fatal(err)
	}
	migrateBatch(t, db, "object", true, 1, 1)
	if _, err := db.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("new"), 1<<20); err != nil {
		t.Fatal(err)
	}
	migrateBatch(t, db, "object", true, 1, 1)
	rest, err := io.ReadAll(rc)
	if err != nil || string(buf)+string(rest) != want {
		t.Fatal("in-flight read changed", err)
	}
	if got, err := db.ReadContent(ctx, head); err != nil || string(got) != want {
		t.Fatal("snapshot changed", err)
	}
	if _, err := db.Prune(ctx, 0, time.Now().Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ReadContent(ctx, head); err == nil {
		t.Fatal("stale mapping retained")
	}
}
