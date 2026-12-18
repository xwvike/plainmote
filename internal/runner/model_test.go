package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestModelBoundary(t *testing.T) {
	if _, err := Model("sh"); err == nil {
		t.Fatal("unexpected executable")
	}
	path := t.TempDir()
	t.Setenv("PATH", path)
	t.Setenv("PLAINMOTE_SECRET", "secret")
	stub := `#!/bin/sh
test -z "$PLAINMOTE_SECRET" || exit 1
test . -ef "$TMPDIR" || exit 1
case "$*" in *untrusted*) exit 1;; esac
/bin/cat
`
	if err := os.WriteFile(filepath.Join(path, "claude"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	h, err := Model("claude")
	if err != nil {
		t.Fatal(err)
	}
	got, err := h(t.Context(), "untrusted $(echo example)")
	if err != nil || !strings.Contains(got, "untrusted $(echo example)") {
		t.Fatal("unsafe model invocation", err)
	}
	if _, err = h(t.Context(), strings.Repeat("a", 65536)); err == nil {
		t.Fatal("oversize output")
	}
}
