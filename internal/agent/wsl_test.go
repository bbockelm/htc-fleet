package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
	"github.com/bbockelm/htc-fleet/windows/wsl"
)

// inWindows makes the world a Windows PC's distribution, and returns a
// function that adds to the log of its service.
func (w *world) inWindows(m wsl.Machine) (logs func(lines ...string)) {
	w.t.Helper()
	w.cfg.wslDir = filepath.Join(filepath.Dir(w.cfg.runDir), "htc-wsl")
	if err := os.MkdirAll(w.cfg.wslDir, 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.cfg.wslDir, "machine"), []byte(m.Report().Text()), 0o600); err != nil {
		w.t.Fatal(err)
	}
	return func(lines ...string) { appendLines(w.t, filepath.Join(w.cfg.wslDir, "log"), lines...) }
}

func appendLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // a test's file
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		if _, err := f.WriteString(l + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// The machine is reported as the Windows PC, and the log of its service comes
// with the others, each line once, also over a restart of this program and a
// change of files.
func TestWindowsPC(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		m := wsl.Machine{Manufacturer: "Acme", Model: "Desk 1", Serial: "S1", Hostname: "PC-1", WindowsBuild: "26100.1", ReportingKey: "ml-dsa-87:AAAA"}
		logs := w.inWindows(m)
		logs("one", "two")
		w.start(0)
		has := func(want ...string) func() bool {
			return func() bool { return slices.Equal(w.sentLogs(windowsSource), want) }
		}
		w.until("the first lines", time.Minute, has("one", "two"))
		got := w.fleet.Status().Machine
		want := api.Machine{Hostname: "PC-1", Product: "Acme Desk 1", Serial: "S1", Host: release.HostWSL, WindowsBuild: "26100.1", ReportingKey: "ml-dsa-87:AAAA",
			Platform: got.Platform, Arch: got.Arch, OS: got.OS, CPUs: got.CPUs, MemoryMB: got.MemoryMB, GPU: got.GPU, GPUs: got.GPUs, Zygote: got.Zygote}
		if got != want {
			t.Errorf("reported %+v", got)
		}

		w.kill()
		path := filepath.Join(w.cfg.wslDir, "log")
		logs("three")
		if err := os.Rename(path, path+".old"); err != nil {
			t.Fatal(err)
		}
		logs("four")
		w.start(0)
		w.until("the next lines", time.Minute, has("one", "two", "three", "four"))

		// What Windows says later goes with the next report.
		m.WindowsBuild = "26100.2"
		w.inWindows(m)
		w.until("the new build", 6*time.Minute, func() bool { return w.fleet.Status().Machine.WindowsBuild == "26100.2" })
	})
}

// Only releases for Windows PCs run on one, and they run nowhere else.
func TestWindowsReleases(t *testing.T) {
	for _, c := range []struct {
		host, kind, want string
	}{
		{"", "", ""},
		{release.HostWSL, release.HostWSL, ""},
		{release.HostWSL, "", "is for Windows PCs"},
		{"", release.HostWSL, "is not for Windows PCs"},
	} {
		r := sample("1")
		r.Host = c.host
		err := checkPlatform(r, "linux/amd64", c.kind)
		if got := err == nil; got != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("a release for %q on %q: %v", c.host, c.kind, err)
		}
	}
	inWorld(t, func(_ *testing.T, w *world) {
		w.inWindows(wsl.Machine{Hostname: "PC-1"})
		w.start(0)
		w.want(sample("1"))
		w.until("a refusal", time.Minute, func() bool {
			st := w.fleet.Status()
			return st != nil && strings.Contains(st.Refused, "is not for Windows PCs")
		})
		r := sample("2")
		r.Host = release.HostWSL
		w.want(r)
		w.until("version 2", 5*time.Minute, func() bool { return w.runs("ep", "2") })
	})
}

func TestWindowsLog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log")
	var got []string
	w := &windowsLog{path: path, saved: filepath.Join(dir, "position")}
	look := func(want ...string) {
		t.Helper()
		got = nil
		if err := w.read(t.Context(), func(l string) { got = append(got, l) }); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("read %q, want %q", got, want)
		}
	}
	look()
	// One that was replaced before anybody looked is read first.
	appendLines(t, path+".old", "1")
	appendLines(t, path, "2", "3")
	look("1", "2", "3")
	look()
	// A line that is not whole waits for the rest.
	if err := os.WriteFile(path, []byte("2\n3\nha"), 0o600); err != nil {
		t.Fatal(err)
	}
	look()
	appendLines(t, path, "lf", "4")
	look("half", "4")
	// The distribution started again, and the log with it.
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	appendLines(t, path, "5")
	look("5")
	// While it is being replaced there is no log.
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	look()
	appendLines(t, path, "6")
	look("6")
}
