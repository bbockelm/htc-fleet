package setup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/agent"
)

// On a Mac ZYGOTE_SELF_UPDATE = Auto (unset) leaves it to the owner's choice
// in the service; True and False decide here.
func TestMacSelfUpdate(t *testing.T) {
	yes, no := true, false
	for name, c := range map[string]struct {
		set  *bool
		want string
	}{
		"unset": {nil, api.SelfUpdatePackage},
		"true":  {&yes, api.SelfUpdatePackageLocal},
		"false": {&no, api.SelfUpdateOff},
	} {
		if got := packageSelfUpdate(&agent.Config{SelfUpdate: c.set}); got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

func TestHasPkgID(t *testing.T) {
	owned := "volume: /\npath: /opt/htc-zygote/htc-zygote\n\npkgid: edu.wisc.chtc.htc-mac\npkg-version: 1.2.3\n"
	if !hasPkgID(owned) {
		t.Error("an owned file counts as not owned")
	}
	if hasPkgID("volume: /\npath: /opt/htc-zygote/htc-zygote\n") {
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
	if localBinary != "/opt/htc-zygote/htc-zygote" || MacReleaseKeys != "/opt/htc-zygote/release-keys" {
		t.Errorf("the program is at %s, the keys at %s", localBinary, MacReleaseKeys)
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

// macHost is a fake Mac: launchd has nothing loaded, and only root can change
// a path unless the test says otherwise.
type macHost struct {
	*fakeHost
	writable map[string]bool // paths that somebody else can change
	checked  []string
}

func newMacHost(t *testing.T, self string, packaged ...string) *macHost {
	m := &macHost{fakeHost: newHost(t, self, packaged...), writable: map[string]bool{}}
	m.mac = true
	m.launchctl = func(_ context.Context, args ...string) error {
		m.calls = append(m.calls, args)
		if args[0] == "print" {
			return errors.New("not loaded")
		}
		return nil
	}
	m.rootOnly = func(path string) error {
		m.checked = append(m.checked, strings.TrimPrefix(path, m.root))
		if m.writable[strings.TrimPrefix(path, m.root)] {
			return errors.New("somebody else can change it")
		}
		return nil
	}
	return m
}

var bootstrapped = [][]string{{"print", daemonTarget}, {"enable", daemonTarget}, {"bootstrap", "system", daemonPlist}}

func TestMacInstallLocally(t *testing.T) {
	m := newMacHost(t, "/Users/me/htc-zygote")
	p, err := m.plan(t.Context())
	if err != nil || p != planLocal {
		t.Fatalf("%v %v", p, err)
	}
	if err := m.apply(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(m.calls, bootstrapped, slices.Equal) {
		t.Errorf("launchctl %v", m.calls)
	}
	if !slices.Contains(m.checked, localDir) || !slices.Contains(m.checked, localBinary) {
		t.Errorf("checked %v", m.checked)
	}
	if data, err := os.ReadFile(m.path(daemonPlist)); err != nil || string(data) != daemonFile() {
		t.Errorf("%s: %v", daemonPlist, err)
	}
	if target, err := os.Readlink(m.path(macCommand)); err != nil || target != localBinary {
		t.Errorf("%q %v", target, err)
	}
}

// launchd runs the program as root, so it is not started where somebody else
// can change it, however it was installed.
func TestMacInstallRefusesAProgramOthersCanChange(t *testing.T) {
	for name, m := range map[string]*macHost{
		"local":    newMacHost(t, "/Users/me/htc-zygote"),
		"packaged": newMacHost(t, localBinary, localBinary, daemonPlist),
	} {
		for _, path := range []string{localDir, localBinary} {
			m.calls, m.checked, m.writable = nil, nil, map[string]bool{path: true}
			p, err := m.plan(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if name == "packaged" && p != planPackaged {
				t.Fatalf("%s: plan %v", name, p)
			}
			if name == "packaged" && path == localDir {
				continue // checked as a directory above the program
			}
			if err := m.apply(t.Context(), p); err == nil || !strings.Contains(err.Error(), "somebody else") {
				t.Errorf("%s, %s: %v", name, path, err)
			}
			if slices.ContainsFunc(m.calls, func(c []string) bool { return c[0] == "bootstrap" || c[0] == "kill" }) {
				t.Errorf("%s, %s: launchctl %v", name, path, m.calls)
			}
		}
	}
}

// macmini/package/stage writes the LaunchDaemon with sed, replacing
// @BINARY@ alone.
func TestLaunchDaemonHasOnePlaceholder(t *testing.T) {
	if n := strings.Count(launchDaemon, "@"); n == 0 || n != 2*strings.Count(launchDaemon, "@BINARY@") {
		t.Errorf("the LaunchDaemon has placeholders other than @BINARY@:\n%s", launchDaemon)
	}
}

// remove keeps the package's settings, and nothing else of /etc/htc-zygote.
func TestRemoveAllBut(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "htc-zygote")
	keep := filepath.Join(dir, "config.d", "10-mac.conf")
	for _, f := range []string{"htc-zygote.conf", "config.json", "keys/a.pub", "config.d/00-install.conf", "config.d/10-mac.conf",
		"config.d/50-site.conf", "config.d/sub/x"} {
		path := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // a test's
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeAllBut(dir, keep); err != nil {
		t.Fatal(err)
	}
	var left []string
	err := filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
		left = append(left, strings.TrimPrefix(path, dir))
		return err
	})
	if err != nil || !slices.Equal(left, []string{"", "/config.d", "/config.d/10-mac.conf"}) {
		t.Errorf("left %q %v", left, err)
	}
	if err := os.Remove(keep); err != nil {
		t.Fatal(err)
	}
	if err := removeAllBut(dir, keep); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("without the file to keep, %s is left: %v", dir, err)
	}
}
