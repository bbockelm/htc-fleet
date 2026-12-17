package secfile

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCheck(t *testing.T) {
	me := process{uid: 1000, gid: 1000, groups: []int{1000, 50}}
	for _, tc := range []struct {
		name     string
		mode     os.FileMode
		uid, gid int
		ok       bool
	}{
		{"own 0600", 0o600, 1000, 1000, true},
		{"own 0400", 0o400, 1000, 1000, true},
		{"root 0600", 0o600, 0, 0, true},
		{"root, our group 0640", 0o640, 0, 50, true},
		{"root, our group 0440", 0o440, 0, 50, true},
		{"root, our primary group 0640", 0o640, 0, 1000, true},
		{"own, group may read", 0o640, 1000, 1000, false},
		{"root, other group", 0o640, 0, 99, false},
		{"root, our group may write", 0o660, 0, 50, false},
		{"own, group may write", 0o060, 1000, 1000, false},
		{"others may read", 0o604, 1000, 1000, false},
		{"others may write", 0o602, 1000, 1000, false},
		{"another owner", 0o600, 1001, 1000, false},
		{"a directory", os.ModeDir | 0o700, 1000, 1000, false},
	} {
		err := check("key", "/k", tc.mode, tc.uid, tc.gid, me)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	// root itself may not lean on a group.
	if err := check("key", "/k", 0o640, 0, 0, process{}); err == nil {
		t.Error("root, 0640")
	}
}

func TestCheckWritten(t *testing.T) {
	me := process{uid: 1000, gid: 1000, groups: []int{1000, 50}}
	for _, tc := range []struct {
		name     string
		mode     os.FileMode
		uid, gid int
		ok       bool
	}{
		{"own 0600", 0o600, 1000, 1000, true},
		{"own, fsGroup 0660", 0o660, 1000, 50, true},
		{"own, primary group 0640", 0o640, 1000, 1000, true},
		{"root, our group 0440", 0o440, 0, 50, true},
		{"root, our group may write", 0o660, 0, 50, false},
		{"own, other group 0660", 0o660, 1000, 99, false},
		{"own, fsGroup, others may read", 0o664, 1000, 50, false},
		{"another owner, our group", 0o660, 1001, 50, false},
		{"own, primary group not listed 0660", 0o660, 1000, 1000, true},
	} {
		p := me
		if tc.name == "own, primary group not listed 0660" {
			p.groups = []int{50}
		}
		err := checkWritten("key", "/k", tc.mode, tc.uid, tc.gid, p)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
		// Check itself is unchanged.
		if tc.name == "own, fsGroup 0660" && check("key", "/k", tc.mode, tc.uid, tc.gid, me) == nil {
			t.Error("Check took a group-writable file of the service's own")
		}
	}
}

func TestCheckFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no modes")
	}
	p := filepath.Join(t.TempDir(), "k")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for mode, ok := range map[os.FileMode]bool{0o600: true, 0o400: true, 0o640: false, 0o660: false, 0o644: false} {
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(p) //nolint:gosec // in the test's directory
		if err != nil {
			t.Fatal(err)
		}
		if err := Check(f, "key"); (err == nil) != ok {
			t.Errorf("%04o: %v", mode, err)
		}
		// The file's group is ours: the directory's, or our own.
		if err := CheckWritten(f, "key"); (err == nil) != (mode&0o004 == 0) {
			t.Errorf("CheckWritten %04o: %v", mode, err)
		}
		_ = f.Close()
	}
}
