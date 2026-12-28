package main

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"plainmote/internal/store"
)

type entry struct {
	Key    string
	Size   int64
	SHA256 string
}
type manifest struct {
	Format           int
	Snapshot         time.Time
	Database         entry
	Objects          []entry
	Verified         store.VerificationReport
	SkippedAnonymous int64
}

// Never use object keys as filesystem paths.
type archive string

func (a archive) object(k string) string {
	return filepath.Join(string(a), fmt.Sprintf("%x.blob", sha256.Sum256([]byte(k))))
}

func (a archive) Open(_ context.Context, k string) (io.ReadCloser, int64, error) {
	f, err := os.Open(a.object(k))
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, info.Size(), nil
}

func (a archive) OpenRange(ctx context.Context, k string, start, end int64) (io.ReadCloser, int64, error) {
	r, size, err := a.Open(ctx, k)
	if err != nil {
		return nil, 0, err
	}
	if start < 0 || end < start || end >= size {
		r.Close()
		return nil, 0, errors.New("invalid archive range")
	}
	n := end - start + 1
	return struct {
		io.Reader
		io.Closer
	}{io.NewSectionReader(r.(io.ReaderAt), start, n), r}, n, nil
}

func (archive) Put(context.Context, string, io.Reader, int64) error {
	return errors.New("read-only archive")
}

func (archive) Delete(context.Context, string) error { return errors.New("read-only archive") }

func saveFile(path string, write func(io.Writer) error) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func checksum(r io.Reader) (string, int64, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

func (a archive) file(e entry) string {
	if e.Key == "" {
		return filepath.Join(string(a), "database.dump")
	}
	return a.object(e.Key)
}

func (a archive) inspect(k string) (entry, error) {
	e := entry{Key: k}
	f, err := os.Open(a.file(e))
	if err != nil {
		return e, err
	}
	defer f.Close()
	e.SHA256, e.Size, err = checksum(f)
	return e, err
}

// Authenticate the database before allowing pg_restore to execute its SQL.
// Backups still need a private, encrypted destination. The key stays separate.
func signature(key, body []byte) ([]byte, error) {
	signing, err := hkdf.Key(sha256.New, key, nil, "plainmote/backup/manifest/v1", 32)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, signing)
	mac.Write(body)
	return mac.Sum(nil), nil
}

func (a archive) seal(m manifest, key []byte) error {
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	sig, err := signature(key, body)
	if err != nil {
		return err
	}
	for name, b := range map[string][]byte{"manifest.json": body, "manifest.mac": sig} {
		if err := saveFile(filepath.Join(string(a), name), func(w io.Writer) error { _, err := w.Write(b); return err }); err != nil {
			return err
		}
	}
	return syncDir(string(a))
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (a archive) check(key []byte) (manifest, error) {
	var m manifest
	b, err := os.ReadFile(filepath.Join(string(a), "manifest.json"))
	if err != nil {
		return m, err
	}
	mac, err := os.ReadFile(filepath.Join(string(a), "manifest.mac"))
	if err != nil {
		return m, err
	}
	sig, err := signature(key, b)
	if err != nil || !hmac.Equal(sig, mac) {
		return m, errors.New("manifest authentication failed: check token key and archive")
	}
	if json.Unmarshal(b, &m) != nil || m.Format != 1 || m.Database.Key != "" || m.Database.Size <= 0 || m.Snapshot.IsZero() {
		return m, errors.New("invalid backup manifest")
	}
	if got, err := a.inspect(""); err != nil || got != m.Database {
		return m, errors.New("database archive missing or damaged")
	}
	for i, e := range m.Objects {
		if got, err := a.inspect(e.Key); e.Key == "" || err != nil || got != e {
			return m, fmt.Errorf("object %d missing or damaged", i+1)
		}
	}
	return m, nil
}
