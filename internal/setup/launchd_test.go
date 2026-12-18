package setup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestHasPkgID(t *testing.T) {
	owned := "volume: /\npath: /usr/local/lib/htc-zygote/htc-zygote\n\npkgid: edu.wisc.chtc.htc-mac\npkg-version: 1.2.3\n"
	if !hasPkgID(owned) {
		t.Error("an owned file counts as not owned")
	}
	if hasPkgID("volume: /\npath: /usr/local/lib/htc-zygote/htc-zygote\n") {
		t.Error("a file of no package counts as owned")
	}
}

// The package's files are those that a local installation writes, apart from
// the receipt.
func TestPackageFiles(t *testing.T) {
	root := t.TempDir()
	if err := PackageFiles(root); err != nil {
		t.Fatal(err)
	}
	var got []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			got = append(got, strings.TrimPrefix(path, root))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !onMac {
		if len(got) != 2 {
			t.Errorf("got %v", got)
		}
		return
	}
	if len(got) != 1 || got[0] != daemonPlist {
		t.Fatalf("got %v", got)
	}
	plist := filepath.Join(root, daemonPlist)
	data, err := os.ReadFile(plist) //nolint:gosec // written by this test
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != localFiles(true)[daemonPlist] || !strings.Contains(string(data), "<string>"+localBinary+"</string>") {
		t.Errorf("got\n%s", data)
	}
	if out, err := exec.CommandContext(t.Context(), "/usr/bin/plutil", "-lint", plist).CombinedOutput(); err != nil { //nolint:gosec // fixed program
		t.Errorf("plutil: %v: %s", err, out)
	}
	extract := func(key string) string {
		out, err := exec.CommandContext(t.Context(), "/usr/bin/plutil", "-extract", key, "raw", "-o", "-", plist).Output() //nolint:gosec // fixed program
		if err != nil {
			t.Errorf("%s: %v", key, err)
		}
		return strings.TrimSpace(string(out))
	}
	for key, want := range map[string]string{"Label": daemonLabel, "ProgramArguments.0": localBinary, "ProgramArguments.1": "run",
		"KeepAlive": "true", "RunAtLoad": "true", "StandardErrorPath": DaemonLog} {
		if got := extract(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}
