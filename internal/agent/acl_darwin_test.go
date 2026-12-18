package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// An access control entry that lets another user write makes a path no
// longer root's alone; one that denies, or only lets them read, does not.
func TestCheckOwnedByRootReadsACLs(t *testing.T) {
	root := trustedDir(t)
	for _, c := range []struct {
		ace     string
		refused bool
	}{
		{"", false},
		{"everyone allow read", false},
		{"everyone deny write,delete", false},
		{"user:root allow write", false},
		{"everyone allow write", true},
		{"everyone allow delete", true},
		{"everyone allow append", true},
		{"everyone allow writesecurity", true},
		{"everyone allow chown", true},
		{"group:staff allow add_file", true},
		{"group:staff allow add_subdirectory", true},
		{"group:staff allow delete_child", true},
	} {
		dir := filepath.Join(root, strings.NewReplacer(" ", "-", ",", "-", ":", "-").Replace(c.ace)+"x")
		file := filepath.Join(dir, "file")
		if err := os.Mkdir(dir, 0o755); err != nil { //nolint:gosec // as /etc is
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0o644); err != nil { //nolint:gosec // as a file in /etc is
			t.Fatal(err)
		}
		if c.ace != "" {
			if out, err := exec.CommandContext(t.Context(), "/bin/chmod", "+a", c.ace, dir).CombinedOutput(); err != nil { //nolint:gosec // the test's own
				t.Fatalf("chmod +a %s: %v: %s", c.ace, err, out)
			}
		}
		err := checkOwnedByRoot(file, true)
		if (err != nil) != c.refused || err != nil && !strings.Contains(err.Error(), "access control entry") {
			t.Errorf("%q: %v", c.ace, err)
		}
		// The last part, unless whole, is not looked at.
		if err := checkOwnedByRoot(dir, false); err != nil {
			t.Errorf("%q, not whole: %v", c.ace, err)
		}
	}
	// System directories have none that let users write.
	for _, path := range []string{"/usr/local", "/private/var/db", "/private/etc", "/Library/LaunchDaemons"} {
		if err := checkACL(path); err != nil {
			t.Error(err)
		}
	}
}

func TestACLWritesRefusesWhatItCannotRead(t *testing.T) {
	for _, filesec := range [][]byte{nil, make([]byte, 44), append([]byte{0x6d, 0xc1, 0x2c, 0x01}, make([]byte, 32)...)} {
		if aclWrites("x", filesec) == nil {
			t.Errorf("%x: read", filesec)
		}
	}
	// One entry claimed, none there.
	short := append([]byte{0x6d, 0xc1, 0x2c, 0x01}, make([]byte, 40)...)
	short[36] = 1
	if aclWrites("x", short) == nil {
		t.Error("a missing entry was read")
	}
}
