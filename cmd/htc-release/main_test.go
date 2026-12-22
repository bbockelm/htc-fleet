package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Mac package of the version is listed beside the Linux packages; others
// are left out.
func TestPackageSums(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"htc-zygote_1.2.3-1_amd64.deb", "htc-zygote-1.2.3-1.x86_64.rpm", "htc-mac-v1.2.3.pkg",
		"htc-mac-v1.2.2.pkg", "htc-mac-v1.2.3-arm64-unsigned.pkg", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sums, err := packageSums(dir, "v1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if len(sums) != 3 || sums["htc-mac-v1.2.3.pkg"] == "" {
		t.Errorf("got %v", sums)
	}

	// The Mac package alone is not enough.
	mac := t.TempDir()
	if err := os.WriteFile(filepath.Join(mac, "htc-mac-v1.2.3.pkg"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := packageSums(mac, "v1.2.3"); err == nil || !strings.Contains(err.Error(), "no package of htc-zygote") {
		t.Errorf("got %v", err)
	}
}
