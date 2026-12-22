package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
)

// fakeManager stands in for systemd-run and the package manager.
type fakeManager struct {
	mu       sync.Mutex
	err      error    // what systemd-run says
	tries    int      // calls of systemd-run
	versions []string // the version of each package installed
}

func (f *fakeManager) installs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.versions...)
}

// linuxProgram makes the running program that of a Linux machine, of a
// version, that a package of a kind put in place.
func (w *world) linuxProgram(version, mode, format string, f *fakeManager) {
	w.program = &Program{Path: "/usr/sbin/htc-zygote", Sum: sum(version),
		Mode: func(context.Context) string { return mode },
		Installer: NewPackageInstaller(version, filepath.Join(w.cfg.stateDir, "package"), format, func(v, _, _ string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.tries++
			if f.err != nil {
				return f.err
			}
			f.versions = append(f.versions, v)
			return nil
		})}
	w.program.Installer.Arch = "amd64"
}

// finishPackage ends the package manager with a status, as htc-zygote
// upgrade-package writes it.
func (w *world) finishPackage(status, log string) {
	w.t.Helper()
	in := w.program.Installer
	if err := errors.Join(os.WriteFile(in.file("installer.log"), []byte(log), 0o600),
		os.WriteFile(in.file("installer.status"), []byte(status+"\n"), 0o600)); err != nil {
		w.t.Fatal(err)
	}
}

// linuxUpdate is a signed update of a version whose list holds the package of
// a kind for amd64, unless listed is false.
func (w *world) linuxUpdate(version string, epoch int, format string, listed bool) api.Desired {
	w.t.Helper()
	packages := map[string]string{release.MacPackage(version): sum("mac")}
	if listed {
		packages = map[string]string{release.LinuxPackage(format, version, "amd64"): sum("package " + version)}
	}
	f, err := release.SignUpdateFile(&release.Update{Format: release.Format, Version: version, Epoch: epoch,
		Builds: map[string]string{"linux/amd64": sum(version)}}, packages, w.signer)
	if err != nil {
		w.t.Fatal(err)
	}
	return api.Desired{Release: w.signed(sample("1")), Update: &f.Envelope, Packages: f.Packages, AutoUpdate: true}
}

// restartLinux starts the agent again as another version, as the package's
// script does as the package manager installs it.
func (w *world) restartLinux(version, format string, f *fakeManager) {
	w.t.Helper()
	w.leave()
	<-w.gone
	w.stop()
	w.linuxProgram(version, api.SelfUpdatePackage, format, f)
	w.startAgain(0)
}

func TestLinuxPackageUpdate(t *testing.T) {
	for _, format := range []string{release.Deb, release.RPM} {
		t.Run(format, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				f := &fakeManager{}
				w.linuxProgram("v1", api.SelfUpdatePackage, format, f)
				running(w)
				w.until("a report", time.Minute, func() bool {
					st := w.fleet.Status()
					return st.SelfUpdate == api.SelfUpdatePackage && st.PackageUpdates
				})
				d := w.linuxUpdate("v2", 3, format, true)
				d.AutoUpdate = false
				w.fleet.Want(d)
				time.Sleep(time.Hour)
				if got := f.installs(); len(got) != 0 {
					t.Fatalf("installed %q without the owner's leave", got)
				}

				d.AutoUpdate = true
				w.fleet.Want(d)
				w.until("the package manager", 5*time.Minute, func() bool { return len(f.installs()) == 1 })
				if got := f.installs(); got[0] != "2-1" {
					t.Errorf("installed %q", got)
				}
				w.until("a report", time.Minute, func() bool {
					st := w.fleet.Status()
					return st.SelfUpdate == api.SelfUpdatePackageOn && st.UpdateError == ""
				})
				// While it runs, nothing more is begun, even after a restart.
				time.Sleep(5 * time.Minute)
				w.reload()
				time.Sleep(5 * time.Minute)
				if got := f.installs(); len(got) != 1 {
					t.Fatalf("installed again: %d times", len(got))
				}
				// It is done before the package's script has started the new
				// version: that is no failure.
				w.finishPackage("0", "Setting up htc-zygote (2-1) ...")
				time.Sleep(time.Minute)
				if st := w.fleet.Status(); st.UpdateError != "" {
					t.Fatalf("failed before the new version started: %q", st.UpdateError)
				}

				w.restartLinux("v2", format, f)
				w.until("the update reported", time.Minute, func() bool {
					st := w.fleet.Status()
					return st.Updated != nil && st.Updated.Version == "v2" && st.UpdateError == ""
				})
				if s := w.agent.store.get(); s.UpdateEpoch != 3 {
					t.Errorf("epoch %d", s.UpdateEpoch)
				}
				if _, err := os.Stat(w.program.Installer.Dir); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("left %s: %v", w.program.Installer.Dir, err)
				}
				if got := f.installs(); len(got) != 1 {
					t.Errorf("installed %d times", len(got))
				}
			})
		})
	}
}

// A machine whose own settings turn updates on installs the package with the
// switch in the service off.
func TestLinuxPackageUpdateOnTheMachine(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		f := &fakeManager{}
		w.linuxProgram("v1", api.SelfUpdatePackageLocal, release.Deb, f)
		running(w)
		d := w.linuxUpdate("v2", 1, release.Deb, true)
		d.AutoUpdate = false
		w.fleet.Want(d)
		w.until("the package manager", 5*time.Minute, func() bool { return len(f.installs()) == 1 })
		w.until("a report", time.Minute, func() bool {
			st := w.fleet.Status()
			return st.SelfUpdate == api.SelfUpdatePackageLocal && st.UpdateError == "" && st.PackageUpdates
		})
	})
}

// Each refusal is reported, and nothing is installed.
func TestLinuxPackageRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		mode, format, version string
		listed                bool
		reason, reports       string
	}{
		"not listed":     {api.SelfUpdatePackage, release.Deb, "v2", false, "update v2 has no package htc-zygote_2-1_amd64.deb", api.SelfUpdatePackageOn},
		"not listed rpm": {api.SelfUpdatePackage, release.RPM, "v2", false, "update v2 has no package htc-zygote-2-1.x86_64.rpm", api.SelfUpdatePackageOn},
		"odd version":    {api.SelfUpdatePackage, release.Deb, "v2+x", true, "has no package that this machine installs", api.SelfUpdatePackageOn},
		"forbidden here": {api.SelfUpdateOff, release.Deb, "v2", true, "", api.SelfUpdateOff},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				f := &fakeManager{}
				w.linuxProgram("v1", c.mode, c.format, f)
				running(w)
				g := w.fleet.Want(w.linuxUpdate(c.version, 1, c.format, c.listed))
				time.Sleep(time.Hour)
				w.until("a report", 0, func() bool {
					st := w.fleet.Status()
					return st.Generation == g && st.SelfUpdate == c.reports && strings.Contains(st.UpdateError, c.reason) && (st.UpdateError == "") == (c.reason == "")
				})
				f.mu.Lock()
				defer f.mu.Unlock()
				if f.tries != 0 {
					t.Errorf("ran the package manager %d times", f.tries)
				}
			})
		})
	}
}

// A package manager that fails, or does not finish in time, condemns the
// version.
func TestLinuxPackageManagerFails(t *testing.T) {
	for name, c := range map[string]struct {
		status, log string
		reason      string
	}{
		"not in the repository": {"100", "Reading package lists...\nE: Version '2-1' for 'htc-zygote' was not found\n",
			"update v2 did not work: the package manager failed: E: Version '2-1' for 'htc-zygote' was not found"},
		"silent":    {"1", "", "the package manager failed with status 1"},
		"timed out": {"124", "apt-get took more than 15m0s\n", "the package manager failed: apt-get took more than 15m0s"},
		"stays":     {"0", "Setting up htc-zygote (2-1) ...\n", "it was installed, but version v1 still runs"},
		"no status": {"", "", "the package manager did not finish"},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				f := &fakeManager{}
				w.linuxProgram("v1", api.SelfUpdatePackage, release.Deb, f)
				running(w)
				w.fleet.Want(w.linuxUpdate("v2", 1, release.Deb, true))
				w.until("the package manager", 5*time.Minute, func() bool { return len(f.installs()) == 1 })
				if c.status != "" {
					w.finishPackage(c.status, c.log)
				}
				w.until("the reason", 30*time.Minute, func() bool { return strings.Contains(w.fleet.Status().UpdateError, c.reason) })
				// The same version is not tried again.
				time.Sleep(24 * time.Hour)
				if got := f.installs(); len(got) != 1 {
					t.Errorf("installed %d times", len(got))
				}
				if !strings.Contains(w.fleet.Status().UpdateError, c.reason) {
					t.Errorf("the reason went: %q", w.fleet.Status().UpdateError)
				}
			})
		})
	}
}

// When systemd-run fails, the package manager never ran; that is tried again.
func TestLinuxPackageNotStarted(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		f := &fakeManager{err: errors.New("unit htc-zygote-upgrade.service already exists")}
		w.linuxProgram("v1", api.SelfUpdatePackage, release.Deb, f)
		running(w)
		w.fleet.Want(w.linuxUpdate("v2", 1, release.Deb, true))
		w.until("the reason", 5*time.Minute, func() bool {
			return strings.Contains(w.fleet.Status().UpdateError, "could not start the package manager: unit htc-zygote-upgrade.service already exists")
		})
		f.mu.Lock()
		f.err = nil
		f.mu.Unlock()
		w.until("the package manager", 2*time.Hour, func() bool { return len(f.installs()) == 1 })
	})
}

func TestLinuxChoosePackage(t *testing.T) {
	deb := release.LinuxPackage(release.Deb, "v2", "amd64")
	list := &release.PackageList{Packages: map[string]string{deb: sum("pkg"), release.MacPackage("v2"): sum("mac")}}
	in := &Installer{Version: "v1", Format: release.Deb, Arch: "amd64"}
	for name, c := range map[string]struct {
		in      *Installer
		version string
		list    *release.PackageList
		name    string
		refusal string
	}{
		"listed":        {in, "v2", list, deb, ""},
		"running":       {in, "v1", list, "", ""},
		"no list":       {in, "v2", nil, "", "update v2 has no package " + deb},
		"rpm":           {&Installer{Version: "v1", Format: release.RPM, Arch: "amd64"}, "v2", list, "", "update v2 has no package htc-zygote-2-1.x86_64.rpm"},
		"another arch":  {&Installer{Version: "v1", Format: release.Deb, Arch: "riscv64"}, "v2", list, "", "update v2 has no package for this machine"},
		"odd version":   {in, "v2 x", list, "", "has no package that this machine installs"},
		"shell version": {in, "v2$(id)", list, "", "has no package that this machine installs"},
	} {
		t.Run(name, func(t *testing.T) {
			n, s, refusal := c.in.choose(&release.Update{Version: c.version, Epoch: 1}, c.list, 0)
			if n != c.name || !strings.Contains(refusal, c.refusal) || (refusal == "") != (c.refusal == "") || (n != "") != (s == sum("pkg")) {
				t.Errorf("got %q, %q, %q", n, s, refusal)
			}
		})
	}
}
