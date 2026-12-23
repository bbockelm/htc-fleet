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

// fakeInstaller stands in for pkgutil and installer.
type fakeInstaller struct {
	mu      sync.Mutex
	bad     error    // what the signature check says
	started []string // the content of each package installed
	alive   bool     // the installer still runs
}

func (f *fakeInstaller) installs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.started...)
}

// macProgram makes the running program that of a Mac, of a version, that a
// package put in place.
func (w *world) macProgram(version, mode string, f *fakeInstaller) {
	w.program = &Program{Path: filepath.Join(w.cfg.stateDir, "htc-zygote"), Sum: sum(version),
		Mode: func(context.Context) string { return mode },
		Installer: &Installer{Version: version, Dir: filepath.Join(w.cfg.stateDir, "package"),
			Check: func(context.Context, string) error {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.bad
			},
			Start: func(pkg, _, _ string) (int, error) {
				data, err := os.ReadFile(pkg) //nolint:gosec // the test's own file
				f.mu.Lock()
				defer f.mu.Unlock()
				f.started = append(f.started, string(data))
				f.alive = true
				return 4242, err
			},
			Alive: func(int) bool {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.alive
			},
		}}
}

// endInstallation writes what the installer or package manager leaves: its
// output, then its status, which it puts in place whole by a rename, as
// installerScript and htc-zygote upgrade-package do. The agent checks on the
// installation at the same moments as the test runs, and would take a status
// file that is there but not yet written for one that cannot be read.
func (w *world) endInstallation(status, log string) {
	w.t.Helper()
	in := w.program.Installer
	if err := errors.Join(os.WriteFile(in.file("installer.log"), []byte(log), 0o600),
		os.WriteFile(in.file("installer.status.new"), []byte(status+"\n"), 0o600),
		os.Rename(in.file("installer.status.new"), in.file("installer.status"))); err != nil {
		w.t.Fatal(err)
	}
}

// finish ends the installer with a status, as it writes it.
func (w *world) finish(f *fakeInstaller, status, log string) {
	w.t.Helper()
	w.endInstallation(status, log)
	f.mu.Lock()
	f.alive = false
	f.mu.Unlock()
}

// macUpdate is a signed update of a version whose list holds a Mac package
// with that content, unless pkg is empty.
func (w *world) macUpdate(version string, epoch int, pkg string) api.Desired {
	w.t.Helper()
	var packages map[string]string
	if pkg != "" {
		packages = map[string]string{release.MacPackage(version): sum(pkg)}
	} else {
		packages = map[string]string{"htc-zygote-1.0.0-1.x86_64.rpm": sum("rpm")}
	}
	f, err := release.SignUpdateFile(&release.Update{Format: release.Format, Version: version, Epoch: epoch,
		Builds: map[string]string{"linux/amd64": sum(version)}}, packages, w.signer)
	if err != nil {
		w.t.Fatal(err)
	}
	return api.Desired{Release: w.signed(sample("1")), Update: &f.Envelope, Packages: f.Packages, AutoUpdate: true}
}

func (w *world) offerMac(version, pkg string) {
	w.fleet.Offer(strings.TrimPrefix(api.PackagesPath, api.DownloadPath)+release.MacPackage(version), []byte(pkg))
}

// restartAs starts the agent again as another version, as the package's
// script does once the installer has put it in place.
func (w *world) restartAs(version string, f *fakeInstaller) {
	w.t.Helper()
	w.leave()
	<-w.gone
	w.stop()
	w.macProgram(version, api.SelfUpdatePackage, f)
	w.startAgain(0)
}

// A Mac whose own settings turn updates on installs the package with the
// switch in the service off.
func TestMacUpdateOnTheMac(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		f := &fakeInstaller{}
		w.macProgram("v1", api.SelfUpdatePackageLocal, f)
		running(w)
		w.offerMac("v2", "package v2")
		d := w.macUpdate("v2", 3, "package v2")
		d.AutoUpdate = false
		w.fleet.Want(d)
		w.until("the installer", 5*time.Minute, func() bool { return len(f.installs()) == 1 })
		w.until("a report", time.Minute, func() bool {
			st := w.fleet.Status()
			return st.SelfUpdate == api.SelfUpdatePackageLocal && st.UpdateError == ""
		})
	})
}

func TestMacUpdate(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		f := &fakeInstaller{}
		w.macProgram("v1", api.SelfUpdatePackage, f)
		running(w)
		w.until("a report", time.Minute, func() bool { return w.fleet.Status().SelfUpdate == api.SelfUpdatePackage })
		w.offerMac("v2", "package v2")
		d := w.macUpdate("v2", 3, "package v2")
		d.AutoUpdate = false
		w.fleet.Want(d)
		time.Sleep(time.Hour)
		if got := f.installs(); len(got) != 0 {
			t.Fatalf("installed %q without the owner's leave", got)
		}

		d.AutoUpdate = true
		w.fleet.Want(d)
		w.until("the installer", 5*time.Minute, func() bool { return len(f.installs()) == 1 })
		if got := f.installs(); got[0] != "package v2" {
			t.Errorf("installed %q", got)
		}
		w.until("a report", time.Minute, func() bool {
			st := w.fleet.Status()
			return st.SelfUpdate == api.SelfUpdatePackageOn && st.UpdateError == ""
		})
		// While the installer runs, nothing more is begun, even after a restart.
		time.Sleep(10 * time.Minute)
		w.reload()
		time.Sleep(10 * time.Minute)
		if got := f.installs(); len(got) != 1 {
			t.Fatalf("installed again: %d times", len(got))
		}

		w.restartAs("v2", f)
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

		// An update of a lower epoch was withdrawn.
		w.offerMac("v1", "package v1")
		w.fleet.Want(w.macUpdate("v1", 2, "package v1"))
		w.until("a refusal", time.Minute, func() bool { return strings.Contains(w.fleet.Status().UpdateError, "withdrawn") })
		if got := f.installs(); len(got) != 1 {
			t.Errorf("installed the withdrawn update")
		}
	})
}

// Each refusal is reported, and nothing is installed.
func TestMacUpdateRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		mode    string
		offer   string // what the service sends for the package
		listed  string // what the update lists; "" for no Mac package
		bad     error
		reason  string
		reports string
	}{
		"bad sum":         {api.SelfUpdatePackage, "package v2, changed", "package v2", nil, "the download is not what was signed", api.SelfUpdatePackageOn},
		"bad signature":   {api.SelfUpdatePackage, "package v2", "package v2", errors.New("the package is not signed with a Developer ID"), "did not work: the package is not signed with a Developer ID", api.SelfUpdatePackageOn},
		"no Mac package":  {api.SelfUpdatePackage, "package v2", "", nil, "has no Mac package", api.SelfUpdatePackageOn},
		"forbidden here":  {api.SelfUpdateOff, "package v2", "package v2", nil, "", api.SelfUpdateOff},
		"not downloaded":  {api.SelfUpdatePackage, "", "package v2", nil, "could not download", api.SelfUpdatePackageOn},
		"forbidden, list": {api.SelfUpdateOff, "package v2", "", nil, "", api.SelfUpdateOff},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				f := &fakeInstaller{bad: c.bad}
				w.macProgram("v1", c.mode, f)
				running(w)
				if c.offer != "" {
					w.offerMac("v2", c.offer)
				}
				g := w.fleet.Want(w.macUpdate("v2", 1, c.listed))
				time.Sleep(time.Hour)
				w.until("a report", 0, func() bool {
					st := w.fleet.Status()
					return st.Generation == g && st.SelfUpdate == c.reports && strings.Contains(st.UpdateError, c.reason) && (st.UpdateError == "") == (c.reason == "")
				})
				if got := f.installs(); len(got) != 0 {
					t.Errorf("installed %q", got)
				}
			})
		})
	}
}

// An installer that fails, or never ends, condemns the package.
func TestMacInstallerFails(t *testing.T) {
	for name, c := range map[string]struct {
		status, log string
		reason      string
	}{
		"fails":      {"1", "installer: Error - the package could not be installed.", "the installer failed: installer: Error - the package could not be installed."},
		"silent":     {"1", "", "the installer failed with status 1"},
		"stays":      {"0", "installer: The upgrade was successful.", "it was installed, but version v1 still runs"},
		"never ends": {"", "", "the installer did not finish"},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				f := &fakeInstaller{}
				w.macProgram("v1", api.SelfUpdatePackage, f)
				running(w)
				w.offerMac("v2", "package v2")
				d := w.macUpdate("v2", 1, "package v2")
				w.fleet.Want(d)
				w.until("the installer", 5*time.Minute, func() bool { return len(f.installs()) == 1 })
				if c.status != "" {
					w.finish(f, c.status, c.log)
				} else {
					f.mu.Lock()
					f.alive = false
					f.mu.Unlock()
				}
				w.until("the reason", time.Minute, func() bool { return strings.Contains(w.fleet.Status().UpdateError, c.reason) })
				// The same package is not tried again.
				time.Sleep(24 * time.Hour)
				if got := f.installs(); len(got) != 1 {
					t.Errorf("installed %d times", len(got))
				}
			})
		})
	}
}

func TestChoosePackage(t *testing.T) {
	list := &release.PackageList{Packages: map[string]string{release.MacPackage("v2"): sum("pkg"), "htc-zygote-2.0.0-1.x86_64.rpm": sum("rpm")}}
	for name, c := range map[string]struct {
		version string
		epoch   int
		list    *release.PackageList
		had     int
		name    string
		refusal string
	}{
		"newer":           {"v2", 3, list, 2, release.MacPackage("v2"), ""},
		"same epoch":      {"v2", 2, list, 2, release.MacPackage("v2"), ""},
		"running":         {"v1", 1, list, 2, "", ""},
		"withdrawn epoch": {"v2", 1, list, 2, "", "update v2 was withdrawn: its epoch is 1, and this machine has had epoch 2"},
		"no list":         {"v2", 3, nil, 2, "", "update v2 has no Mac package"},
		"not listed":      {"v3", 3, list, 2, "", "update v3 has no Mac package"},
	} {
		t.Run(name, func(t *testing.T) {
			u := &release.Update{Version: c.version, Epoch: c.epoch}
			n, s, refusal := (&Installer{Version: "v1"}).choose(u, c.list, c.had)
			if n != c.name || refusal != c.refusal || (n != "") != (s == sum("pkg")) {
				t.Errorf("got %q, %q, %q", n, s, refusal)
			}
		})
	}
}

// What the owner chooses in the service counts only where this machine lets
// it.
func TestMacSelfUpdatePrecedence(t *testing.T) {
	in, linux := &Installer{}, &Installer{Format: release.Deb}
	for name, c := range map[string]struct {
		mode      string // what this machine's settings allow
		installer *Installer
		desired   *api.Desired
		want      string
	}{
		"default":                {api.SelfUpdatePackage, in, &api.Desired{}, api.SelfUpdatePackage},
		"nothing desired":        {api.SelfUpdatePackage, in, nil, api.SelfUpdatePackage},
		"on in the service":      {api.SelfUpdatePackage, in, &api.Desired{AutoUpdate: true}, api.SelfUpdatePackageOn},
		"forbidden here":         {api.SelfUpdateOff, in, &api.Desired{AutoUpdate: true}, api.SelfUpdateOff},
		"on here":                {api.SelfUpdatePackageLocal, in, &api.Desired{}, api.SelfUpdatePackageLocal},
		"on here and there":      {api.SelfUpdatePackageLocal, in, &api.Desired{AutoUpdate: true}, api.SelfUpdatePackageLocal},
		"on here, no installer":  {api.SelfUpdatePackageLocal, nil, &api.Desired{}, api.SelfUpdatePackage},
		"forbidden, off":         {api.SelfUpdateOff, in, &api.Desired{}, api.SelfUpdateOff},
		"Linux package":          {api.SelfUpdatePackage, nil, &api.Desired{AutoUpdate: true}, api.SelfUpdatePackage},
		"Linux package, on":      {api.SelfUpdatePackage, linux, &api.Desired{AutoUpdate: true}, api.SelfUpdatePackageOn},
		"Linux package, off":     {api.SelfUpdatePackage, linux, &api.Desired{}, api.SelfUpdatePackage},
		"Linux package, on here": {api.SelfUpdatePackageLocal, linux, &api.Desired{}, api.SelfUpdatePackageLocal},
		"Linux package, False":   {api.SelfUpdateOff, linux, &api.Desired{AutoUpdate: true}, api.SelfUpdateOff},
		"Linux, updates itself":  {api.SelfUpdateOn, nil, &api.Desired{AutoUpdate: true}, api.SelfUpdateOn},
		"Linux, off by the user": {api.SelfUpdateOff, nil, &api.Desired{AutoUpdate: true}, api.SelfUpdateOff},
	} {
		t.Run(name, func(t *testing.T) {
			e := &engine{program: &Program{mode: c.mode, Installer: c.installer}}
			if got := e.selfUpdate(&State{Desired: c.desired}); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// What pkgutil said of the signed package of v0.1.0-rc.18.
const signedPackage = `Package "htc-mac-v0.1.0-rc.18.pkg":
   Status: signed by a developer certificate issued by Apple for distribution
   Notarization: trusted by the Apple notary service
   Signed with a trusted timestamp on: 2026-12-21 16:15:37 +0000
   Certificate Chain:
    1. Developer ID Installer: BRIAN PAUL BOCKELMAN (GLD345D9J8)
       Expires: 2028-01-19 17:58:10 +0000
       SHA256 Fingerprint:
           7B 27 40 A0 4D 3D E4 34 3F 06 80 31 3B E0 AB CE D0 CC 7F D4 18 78
           62 4E 04 7E A7 BE 60 10 FA C1
       ------------------------------------------------------------------------
    2. Developer ID Certification Authority
       Expires: 2031-09-17 00:00:00 +0000
       SHA256 Fingerprint:
           F1 6C D3 C5 4C 7F 83 CE A4 BF 1A 3E 6A 08 19 C8 AA A8 E4 A1 52 8F
           D1 44 71 5F 35 06 43 D2 DF 3A
       ------------------------------------------------------------------------
    3. Apple Root CA
       Expires: 2035-02-09 21:40:36 +0000
       SHA256 Fingerprint:
           B0 B1 73 0E CB C7 FF 45 05 14 2C 49 F1 29 5E 6E DA 6B CA ED 7E 2C
           68 C5 BE 91 B5 A1 10 01 F0 24
`

func TestPkgutilSigned(t *testing.T) {
	if err := pkgutilSigned(signedPackage, MacTeamID); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		out, team, want string
	}{
		"another team":   {signedPackage, "ABCDE12345", "not by the Developer ID Installer of team ABCDE12345"},
		"no team":        {signedPackage, "", "does not say whose packages"},
		"a team's start": {signedPackage, "GLD345D9J", "not by the Developer ID Installer"},
		"unsigned":       {"Package \"x.pkg\":\n   Status: no signature\n", MacTeamID, "not signed with a Developer ID: no signature"},
		"nothing":        {"", MacTeamID, "pkgutil says nothing"},
		"application": {strings.Replace(signedPackage, "Developer ID Installer:", "Developer ID Application:", 1), MacTeamID,
			"not by the Developer ID Installer"},
		"not for distribution": {strings.Replace(signedPackage, "issued by Apple for distribution", "issued by Apple for development", 1), MacTeamID,
			"not signed with a Developer ID"},
		"another root": {strings.Replace(signedPackage, "3. Apple Root CA", "3. Some Root CA", 1), MacTeamID, "Apple's root"},
		"no chain":     {strings.SplitN(signedPackage, "   Certificate Chain:", 2)[0], MacTeamID, "Apple's root"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := pkgutilSigned(c.out, c.team); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}

// A Mac whose own settings forbid updates while the package is checked does
// not install it.
func TestMacUpdateForbiddenWhileChecking(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		f := &fakeInstaller{}
		w.macProgram("v1", api.SelfUpdatePackage, f)
		var mu sync.Mutex
		mode := api.SelfUpdatePackage
		w.program.Mode = func(context.Context) string {
			mu.Lock()
			defer mu.Unlock()
			return mode
		}
		w.program.Installer.Check = func(context.Context, string) error {
			mu.Lock()
			defer mu.Unlock()
			mode = api.SelfUpdateOff
			return nil
		}
		running(w)
		w.offerMac("v2", "package v2")
		g := w.fleet.Want(w.macUpdate("v2", 1, "package v2"))
		w.until("a report", 5*time.Minute, func() bool {
			st := w.fleet.Status()
			return st.Generation == g && st.SelfUpdate == api.SelfUpdateOff
		})
		time.Sleep(time.Hour)
		if got := f.installs(); len(got) != 0 {
			t.Errorf("installed %q", got)
		}
		if _, err := os.Stat(w.program.Installer.Dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("left %s: %v", w.program.Installer.Dir, err)
		}
	})
}
