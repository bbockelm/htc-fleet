package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMakesThenReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.key")
	first, err := run(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 43 {
		t.Errorf("thumbprint %q is not 43 characters", first)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode %o, want 600", info.Mode().Perm())
	}
	again, err := run(path)
	if err != nil {
		t.Fatal(err)
	}
	if again != first {
		t.Errorf("second run gave %q, want %q", again, first)
	}
}

func TestRefusesOtherFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(path, []byte("not a key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := run(path); err == nil {
		t.Error("read a file that is not a key")
	}
}
