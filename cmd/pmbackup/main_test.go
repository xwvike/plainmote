package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"plainmote/internal/blob"
	"plainmote/internal/store"
)

func TestArchiveAuthentication(t *testing.T) {
	a := archive(t.TempDir())
	key := bytes.Repeat([]byte{9}, 32)
	const k = "../../not-a-path"
	if filepath.Dir(a.object(k)) != string(a) {
		t.Fatal("escaped directory")
	}
	for _, path := range []string{a.file(entry{}), a.object(k)} {
		if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := a.inspect("")
	if err != nil {
		t.Fatal(err)
	}
	obj, err := a.inspect(k)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.seal(manifest{Format: 1, Snapshot: time.Now(), Database: db, Objects: []entry{obj}}, key); err != nil {
		t.Fatal(err)
	}
	if _, err := a.check(key); err != nil {
		t.Fatal(err)
	}
	if _, err := a.check(bytes.Repeat([]byte{1}, 32)); err == nil {
		t.Fatal("accepted wrong key")
	}
	for _, path := range []string{a.object(k), a.file(entry{}), filepath.Join(string(a), "manifest.json"), filepath.Join(string(a), "manifest.mac")} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		data[0] ^= 1
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := a.check(key); err == nil {
			t.Fatal("accepted corruption", path)
		}
		data[0] ^= 1
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(a.object(k)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.check(key); err == nil {
		t.Fatal("accepted missing object")
	}
}

// Only run inside the disposable Docker network created by tools/backup-drill.sh.
func TestPairedRestore(t *testing.T) {
	if os.Getenv("PLAINMOTE_BACKUP_LAB") != "1" {
		t.Skip("run tools/backup-drill.sh")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(ok bool) {
		t.Helper()
		if !ok {
			t.Fatal("unexpected backup result")
		}
	}
	key := strings.Repeat("k", 32)
	t.Setenv("PLAINMOTE_TOKEN_KEY", key)
	setup := func(name, prefix string) *blob.S3 {
		c := blob.S3Config{Bucket: name, Endpoint: "http://s3:9000", AccessKey: "plainmote", SecretKey: "plainmote-secret", Region: "us-east-1"}
		for k, v := range map[string]string{"BUCKET": c.Bucket, "ENDPOINT": c.Endpoint, "ACCESS_KEY": c.AccessKey, "SECRET_KEY": c.SecretKey, "REGION": c.Region} {
			t.Setenv(prefix+k, v)
		}
		b, e := blob.NewS3(c)
		must(e)
		return b
	}
	src, dst := setup("pair-source", "PLAINMOTE_BLOB_"), setup("pair-target", "RESTORE_BLOB_")
	base := "postgres://pm:" + os.Getenv("POSTGRES_PASSWORD") + "@pg:5432/"
	source, target := base+"pair_source?sslmode=disable", base+"pair_target?sslmode=disable"
	t.Setenv("DATABASE_URL", source)
	t.Setenv("RESTORE_DATABASE_URL", target)
	conn, err := pgx.Connect(ctx, source)
	must(err)
	defer conn.Close(ctx)
	exec := func(q string, args ...any) { t.Helper(); _, e := conn.Exec(ctx, q, args...); must(e) }
	d, err := store.OpenWithOptions(ctx, source, []byte(key), src, store.Options{InlineText: true})
	must(err)
	u, err := d.UpsertUser(ctx, "123", "test", "Test", "")
	must(err)
	old, err := d.CreateResource(ctx, u.ID, "old", "old.txt", []byte("legacy"), "")
	must(err)
	_, err = d.AppendResource(ctx, u.ID, old.ID, uuid.NewString(), []byte(" tail"), 10<<20)
	must(err)
	linked, err := d.CreateShare(ctx, u.ID, old.ID, "expired", time.Hour, 0)
	must(err)
	exec("UPDATE links SET expires_at=now()-interval '1 hour' WHERE id=$1", linked.ID)
	d.Close()
	d, err = store.OpenWithOptions(ctx, source, []byte(key), src, store.Options{D2: true})
	must(err)
	defer d.Close()
	current, err := d.CreateResource(ctx, u.ID, "doc", "doc.txt", bytes.Repeat([]byte("z"), 100000), "")
	must(err)
	_, err = d.AppendResource(ctx, u.ID, current.ID, uuid.NewString(), []byte("tail"), 10<<20)
	must(err)
	exec("UPDATE d2_segments SET created_at=now()-interval '2 days'")
	n, err := d.MaintainD2(ctx)
	must(err)
	check(n > 0)
	_, err = d.AppendResource(ctx, u.ID, current.ID, uuid.NewString(), []byte("hot"), 10<<20)
	must(err)
	paste := func(name string) (store.Resource, store.Link) {
		r, l, e := d.CreateAnonymousPaste(ctx, name, []byte(name), time.Hour, time.Now())
		must(e)
		return r, l
	}
	expired, _ := paste("expired")
	revoked, _ := paste("revoked")
	live, activeLink := paste("live")
	later, _ := paste("later")
	exec("UPDATE links SET expires_at=now()-interval '1 hour' WHERE resource_id=$1", expired.ID)
	exec("UPDATE links SET revoked_at=now() WHERE resource_id=$1", revoked.ID)
	must(src.Delete(ctx, expired.ContentKey))
	dir := filepath.Join(t.TempDir(), "pair")
	// A missing or same-size corrupt live object must never produce a completed set.
	must(src.Delete(ctx, live.ContentKey))
	for _, data := range []string{"", "fake"} {
		if data != "" {
			must(src.Put(ctx, live.ContentKey, strings.NewReader(data), 4))
		}
		check(run(ctx, []string{"create", dir}, io.Discard) != nil)
		_, err = os.Stat(dir)
		check(os.IsNotExist(err))
	}
	must(src.Put(ctx, live.ContentKey, strings.NewReader("live"), 4))
	exec("UPDATE links SET expires_at=clock_timestamp()+interval '4 seconds' WHERE resource_id=$1", later.ID)
	// Hold pg_dump after it has imported the snapshot. A new committed
	// version must appear in neither the dump nor the archived content scan.
	lock, err := conn.Begin(ctx)
	must(err)
	defer lock.Rollback(ctx)
	_, err = lock.Exec(ctx, "LOCK TABLE admin_audit IN ACCESS EXCLUSIVE MODE")
	must(err)
	result := make(chan error, 1)
	go func() { result <- run(ctx, []string{"create", dir}, io.Discard) }()
	deadline := time.Now().Add(7 * time.Second)
	for {
		var waiting bool
		must(lock.QueryRow(ctx, "SELECT EXISTS(SELECT FROM pg_locks WHERE relation='admin_audit'::regclass AND NOT granted)").Scan(&waiting))
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pg_dump did not reach snapshot barrier")
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, err = d.AppendResource(ctx, u.ID, current.ID, uuid.NewString(), []byte("concurrent"), 10<<20)
	must(err)
	must(lock.Commit(ctx))
	must(<-result)
	check(run(ctx, []string{"create", dir}, io.Discard) != nil)
	must(run(ctx, []string{"check", dir}, io.Discard))
	m, err := archive(dir).check([]byte(key))
	must(err)
	check(m.Verified.Packs == 1 && m.SkippedAnonymous == 2 && m.Verified.Resources == 4 && len(m.Objects) == 3)
	for _, k := range []string{expired.ContentKey, revoked.ContentKey} {
		_, err = os.Stat(archive(dir).object(k))
		check(os.IsNotExist(err))
	}
	// The restore must not depend on the original bucket or later writes.
	for _, obj := range m.Objects {
		must(src.Delete(ctx, obj.Key))
	}
	_, err = d.AppendResource(ctx, u.ID, current.ID, uuid.NewString(), []byte("after"), 10<<20)
	must(err)
	must(dst.PutNew(ctx, "occupied", strings.NewReader("a"), 1))
	check(dst.PutNew(ctx, "occupied", strings.NewReader("b"), 1) != nil)
	check(run(ctx, []string{"restore", dir}, io.Discard) != nil)
	must(dst.Delete(ctx, "occupied"))
	preflight, err := pgx.Connect(ctx, target)
	must(err)
	_, err = preflight.Exec(ctx, "CREATE SCHEMA occupied")
	must(err)
	check(run(ctx, []string{"restore", dir}, io.Discard) != nil)
	_, err = preflight.Exec(ctx, "DROP SCHEMA occupied")
	must(err)
	must(preflight.Close(ctx))
	exec("SELECT pg_sleep(greatest(0,extract(epoch from (expires_at-clock_timestamp()))::double precision)) FROM links WHERE resource_id=$1", later.ID)
	var out bytes.Buffer
	must(run(ctx, []string{"restore", dir}, &out))
	check(strings.Contains(out.String(), "expired_anonymous_removed=3"))
	check(run(ctx, []string{"restore", dir}, io.Discard) != nil)
	copyDB, err := store.Open(ctx, target, []byte(key), dst)
	must(err)
	defer copyDB.Close()
	for _, r := range []store.Resource{expired, revoked, later} {
		if rc, _, err := dst.Open(ctx, r.ContentKey); err == nil {
			rc.Close()
			t.Fatal("restored ended paste")
		}
	}
	_, link, err := copyDB.AnonymousPasteResult(ctx, live.ID, time.Now())
	must(err)
	_, stored, err := d.AnonymousPasteResult(ctx, live.ID, time.Now())
	must(err)
	check(link.Token == activeLink.Token)
	check(link.ExpiresAt.Equal(*stored.ExpiresAt))
	check(link.ExpiresAt.UnixMicro() == activeLink.ExpiresAt.UnixMicro())
	for id, want := range map[string]string{old.ID: "legacy tail", current.ID: strings.Repeat("z", 100000) + "tailhot"} {
		r, e := copyDB.ResourceForOwner(ctx, u.ID, id)
		must(e)
		got, e := copyDB.ReadContent(ctx, r)
		must(e)
		check(string(got) == want)
	}
	_, err = copyDB.RestoreVersion(ctx, u.ID, current.ID, 1)
	must(err)
	_, err = copyDB.AppendResource(ctx, u.ID, current.ID, uuid.NewString(), []byte("-new"), 10<<20)
	must(err)
	t.Log(out.String())
}
