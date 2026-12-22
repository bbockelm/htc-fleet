package setup

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeHost is a machine below a directory, with the packages and the program
// that a test says.
type fakeHost struct {
	*host
	calls [][]string
}

func newHost(t *testing.T, self string, packaged ...string) *fakeHost {
	t.Helper()
	f := &fakeHost{}
	f.host = &host{
		root:  t.TempDir(),
		self:  func() (string, error) { return self, nil },
		owned: func(_ context.Context, path string) bool { return slices.Contains(packaged, path) },
		systemctl: func(_ context.Context, args ...string) error {
			f.calls = append(f.calls, args)
			return nil
		},
	}
	for _, path := range append(packaged, self) {
		f.put(path, "program or unit")
	}
	return f
}

func (f *fakeHost) put(path, text string) {
	if err := os.MkdirAll(filepath.Dir(f.path(path)), 0o750); err != nil {
		panic(err)
	}
	if err := os.WriteFile(f.path(path), []byte(text), 0o600); err != nil {
		panic(err)
	}
}

// installedLocally makes what the installer leaves, and the agent's state.
func (f *fakeHost) installedLocally(t *testing.T) {
	t.Helper()
	installer := &host{root: f.root, self: func() (string, error) { return localBinary, nil }}
	f.put(localBinary, "local program")
	if err := installer.installLocally(); err != nil {
		t.Fatal(err)
	}
	f.put(filepath.Join(localDir, "previous"), "the version before")
	f.put("/var/lib/htc-zygote/settings.json", "{}")
	f.put("/var/lib/htc-zygote/host.key", "key")
	f.put("/etc/htc-zygote/config.json", "{}")
}

var (
	packagedUnit = filepath.Join(packagedUnits, serviceUnit)
	started      = [][]string{{"daemon-reload"}, {"enable", "--quiet", serviceUnit}, {"reload-or-restart", serviceUnit}}
)

func TestInstallFromThePackage(t *testing.T) {
	f := newHost(t, PackagedBinary, PackagedBinary, packagedUnit)
	p, err := f.plan(t.Context())
	if err != nil || p != planPackaged {
		t.Fatalf("%v %v", p, err)
	}
	if err := f.apply(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(f.calls, started, slices.Equal) {
		t.Errorf("systemctl %v", f.calls)
	}
	if f.exists(localBinary) || f.exists(localCommand) {
		t.Error("the program was installed beside the package's")
	}
}

// The package's program replaces what the installer put there, and keeps the
// machine's state and settings.
func TestInstallFromThePackageReplacesTheInstallers(t *testing.T) {
	f := newHost(t, PackagedBinary, PackagedBinary, packagedUnit)
	f.installedLocally(t)
	for path := range localFiles(false) {
		if !f.exists(path) {
			t.Fatalf("the installer left no %s", path)
		}
	}
	p, err := f.plan(t.Context())
	if err != nil || p != planReplaceLocal {
		t.Fatalf("%v %v", p, err)
	}
	if err := f.apply(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"disable", "--quiet", serviceUnit}, {"daemon-reload"}, {"enable", "--quiet", serviceUnit}, {"restart", serviceUnit}}
	if !slices.EqualFunc(f.calls, want, slices.Equal) {
		t.Errorf("systemctl %v, want %v", f.calls, want)
	}
	gone := []string{localDir, localCommand}
	for path := range localFiles(false) {
		gone = append(gone, path)
	}
	for _, path := range gone {
		if _, err := os.Lstat(f.path(path)); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", path, err)
		}
	}
	for _, path := range []string{PackagedBinary, packagedUnit, "/var/lib/htc-zygote/settings.json", "/var/lib/htc-zygote/host.key", "/etc/htc-zygote/config.json"} {
		if !f.exists(path) {
			t.Errorf("%s is gone", path)
		}
	}
	// Once replaced, the next install has nothing to replace.
	if p, err := f.plan(t.Context()); err != nil || p != planPackaged {
		t.Errorf("again: %v %v", p, err)
	}
}

// A unit that the installer left, as after a replacement that failed part
// way, is still replaced: it would win over the package's.
func TestInstallFromThePackageReplacesALeftUnit(t *testing.T) {
	f := newHost(t, PackagedBinary, PackagedBinary, packagedUnit)
	f.put(filepath.Join(localUnits, serviceUnit), "[Service]\n")
	if p, err := f.plan(t.Context()); err != nil || p != planReplaceLocal {
		t.Fatalf("%v %v", p, err)
	}
}

// The installer's program, run while a package is there too, says which one
// to run, and changes nothing.
func TestInstallFromTheInstallersBesideAPackage(t *testing.T) {
	f := newHost(t, localBinary, PackagedBinary, packagedUnit)
	f.installedLocally(t)
	_, err := f.plan(t.Context())
	if err == nil || !strings.Contains(err.Error(), "sudo /usr/sbin/htc-zygote install") {
		t.Errorf("%v", err)
	}
	if !f.exists(localBinary) || len(f.calls) != 0 {
		t.Errorf("something changed: %v", f.calls)
	}
	// A program that is neither the package's nor the installer's is told
	// to leave it to the package manager.
	f.self = func() (string, error) { return "/tmp/htc-zygote", nil }
	if _, err := f.plan(t.Context()); err == nil || !strings.Contains(err.Error(), "upgrade it with the package manager") {
		t.Errorf("%v", err)
	}
}

func TestInstallWithoutAPackage(t *testing.T) {
	f := newHost(t, "/home/me/htc-zygote")
	f.put("/home/me/htc-zygote", "new program")
	p, err := f.plan(t.Context())
	if err != nil || p != planLocal {
		t.Fatalf("%v %v", p, err)
	}
	if err := f.apply(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(f.path(localBinary)); err != nil || string(data) != "new program" {
		t.Errorf("%q %v", data, err)
	}
	if target, err := os.Readlink(f.path(localCommand)); err != nil || target != localBinary {
		t.Errorf("%q %v", target, err)
	}
	if !f.exists(localReceipt) || !slices.EqualFunc(f.calls, started, slices.Equal) {
		t.Errorf("systemctl %v", f.calls)
	}
}

// The agent starts the process that keeps the isolation, with CAP_NET_ADMIN.
// A stop is for the agent alone, which needs that process until everything has
// stopped; what is left once the agent has ended goes before the next start.
func TestUnitSuitsTheIsolationProcess(t *testing.T) {
	unit := localFiles(false)[filepath.Join(localUnits, serviceUnit)]
	for _, line := range []string{"\nKillMode=mixed\n", "\nCapabilityBoundingSet=CAP_MAC_ADMIN CAP_NET_ADMIN\n"} {
		if !strings.Contains(unit, line) {
			t.Errorf("no %q", strings.TrimSpace(line))
		}
	}
}

// The installer's unit and the package's narrow the agent alike, and only the
// installer's may write where the program is.
func TestUnitNarrowsTheAgent(t *testing.T) {
	narrow := []string{
		"NoNewPrivileges=yes", "CapabilityBoundingSet=CAP_MAC_ADMIN CAP_NET_ADMIN", "ProtectHome=read-only",
		"ProtectSystem=full", "PrivateTmp=yes", "PrivateDevices=yes", "ProtectClock=yes", "ProtectControlGroups=yes",
		"ProtectHostname=yes", "ProtectKernelLogs=yes", "ProtectKernelModules=yes", "ProtectKernelTunables=yes",
		"BindReadOnlyPaths=/sys", "ReadWritePaths=-/sys/kernel/security", "ProtectProc=invisible", "LockPersonality=yes",
		"MemoryDenyWriteExecute=yes", "RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK",
		"RestrictNamespaces=yes", "RestrictRealtime=yes", "RestrictSUIDSGID=yes", "SystemCallArchitectures=native",
		"SystemCallFilter=@system-service", "UMask=0077",
	}
	for name, c := range map[string]struct {
		unit     string
		writable bool
	}{
		"installer": {localFiles(false)[filepath.Join(localUnits, serviceUnit)], true},
		"package":   {units(PackagedBinary, "", "")[serviceUnit], false},
	} {
		t.Run(name, func(t *testing.T) {
			lines := strings.Split(c.unit, "\n")
			for _, want := range narrow {
				if !slices.Contains(lines, want) {
					t.Errorf("no %s", want)
				}
			}
			for _, line := range lines {
				if strings.HasPrefix(line, "User=") || strings.HasPrefix(line, "AmbientCapabilities=") {
					t.Errorf("%s", line)
				}
			}
			if got := slices.Contains(lines, "ReadWritePaths="+localDir); got != c.writable {
				t.Errorf("ReadWritePaths=%s: %v", localDir, got)
			}
		})
	}
}

// After every stop, systemd runs stop-jobs, which counts an end without a
// clean exit; an older program, without the command, does not fail the unit,
// and an update on trial is not run.
func TestUnitStopsJobsAfterACrash(t *testing.T) {
	for unit, want := range map[string]string{
		localFiles(false)[filepath.Join(localUnits, serviceUnit)]: "\nExecStopPost=-/bin/sh -c 'test -e " + localDir + "/update/trial || exec " + localBinary + " stop-jobs'\n",
		units(PackagedBinary, "", "")[serviceUnit]:                "\nExecStopPost=-" + PackagedBinary + " stop-jobs\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("no %q in:\n%s", want, unit)
		}
	}
}

// An installation by the installer gets the files of the version that runs.
func TestRefresh(t *testing.T) {
	f := newHost(t, localBinary)
	f.installedLocally(t)
	unit := filepath.Join(localUnits, serviceUnit)
	if why := f.stale(); why != "" {
		t.Fatalf("stale after installing: %s", why)
	}
	f.put(unit, "an older unit")
	f.put(localGuard, "an older guard")
	if why := f.stale(); !strings.Contains(why, "run the installer again") {
		t.Fatalf("stale = %q", why)
	}
	f.calls = nil
	if err := f.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if why := f.stale(); why != "" {
		t.Errorf("stale after refreshing: %s", why)
	}
	if !slices.EqualFunc(f.calls, [][]string{{"daemon-reload"}}, slices.Equal) {
		t.Errorf("systemctl %v", f.calls)
	}
	if data, err := os.ReadFile(f.path(localBinary)); err != nil || string(data) != "local program" {
		t.Errorf("the program: %q %v", data, err)
	}
}

// What a package or no installer put in place is left alone.
func TestRefreshRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		host   func(t *testing.T) *fakeHost
		reason string
	}{
		"no installer": {func(t *testing.T) *fakeHost { return newHost(t, localBinary) }, "not put in place by the installer"},
		"package": {func(t *testing.T) *fakeHost {
			f := newHost(t, PackagedBinary, PackagedBinary, packagedUnit)
			f.put(localReceipt, "v1")
			return f
		}, "a package looks after"},
		"mac": {func(t *testing.T) *fakeHost {
			f := newHost(t, localBinary)
			f.installedLocally(t)
			f.mac = true
			return f
		}, "on a Mac"},
	} {
		t.Run(name, func(t *testing.T) {
			f := c.host(t)
			before := f.calls
			unit := filepath.Join(localUnits, serviceUnit)
			old, _ := os.ReadFile(f.path(unit))
			if err := f.refresh(t.Context()); err == nil || !strings.Contains(err.Error(), c.reason) {
				t.Errorf("err = %v", err)
			}
			if now, _ := os.ReadFile(f.path(unit)); string(now) != string(old) || len(f.calls) != len(before) {
				t.Errorf("changed the unit or called systemctl: %v", f.calls)
			}
		})
	}
}
