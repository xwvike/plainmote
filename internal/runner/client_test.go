package runner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
)

func TestRotation(t *testing.T) {
	var refresh atomic.Int32
	folder := uuid.NewString()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			refresh.Add(1)
			if r.FormValue("refresh_token") != "old" || r.Header.Get("Authorization") != "" {
				t.Error("refresh")
			}
			json.NewEncoder(w).Encode(object{"access_token": "new", "refresh_token": "rotated", "scope": "read append"})
			return
		}
		if r.Header.Get("Authorization") != "Bearer new" {
			w.WriteHeader(401)
			return
		}
		json.NewEncoder(w).Encode(object{"id": 1, "result": object{"structuredContent": object{"folder_id": folder, "scope": "read append"}}})
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "session")
	c := &Client{path: path, session: Session{server.URL, "client", folder, "expired", "old"}}
	if err := c.verify(t.Context()); err != nil {
		t.Fatal(err)
	}
	loaded, err := Open(path)
	if err != nil || loaded.session.Refresh != "rotated" || refresh.Load() != 1 {
		t.Fatal("rotation", err)
	}
	loaded.session.Folder = uuid.NewString()
	if loaded.verify(t.Context()) != ErrAuth {
		t.Fatal("wrong project")
	}
	if err = os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = Open(path); err == nil {
		t.Fatal("insecure file")
	}
	for _, s := range []string{"http://example.org", "https://user:secret@example.org", "https://example.org/a", "https://example.org?x=y"} {
		if validOrigin(s) {
			t.Fatal(s)
		}
	}
}
