//go:build linux || darwin

package main

import (
	"path/filepath"
	"testing"
)

func TestExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent")
	f, err := lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = lock(path); err == nil {
		t.Fatal("concurrent session")
	}
	f.Close()
	f, err = lock(path)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}
