package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
)

// MacTeamID is the Team ID of the Developer ID Installer certificate that
// signs the Mac package. A build may name another with -ldflags -X.
var MacTeamID = "GLD345D9J8"

const (
	maxPackageSize = 1 << 30
	// installLimit is how long the installer of a package may take.
	installLimit = time.Hour
)

// Installer replaces the program by installing the package of an update, once
// the machine's owner lets it: on a Mac the Mac package, which it downloads
// from the service; on Linux the deb or RPM of the update's version, which the
// package manager takes from the service's repository.
type Installer struct {
	// Version is that of the running program.
	Version string
	// Dir holds the package while it is installed, and what is known of the
	// installation. Only root may change it.
	Dir string
	// Format is release.Deb or release.RPM on Linux, and empty on a Mac.
	// Arch is the architecture, as Go names it, of the Linux package.
	Format, Arch string
	// Check verifies the Mac package's signature. Start starts installing,
	// apart from this program, which the package replaces: the Mac package
	// at a path, or the version of the Linux package that
	// release.PackageVersion gives. It returns the ID of the process, or 0 if
	// it is not known, which Alive asks about.
	Check func(ctx context.Context, path string) error
	Start func(what, log, status string) (int, error)
	Alive func(pid int) bool
	// Limit is how long the installation may take; 0 is installLimit.
	Limit time.Duration
	// Grace is how long the program may go on after the installation
	// reported success, until the package's script starts the new version.
	Grace time.Duration

	succeeded time.Time // when the installation was seen to succeed while this version ran

	pending *installing // the installation that was started, if any
	loaded  bool        // pending has been read from Dir
}

// installing is in Dir: an installation that was started.
type installing struct {
	Version string    `json:"version"`
	Epoch   int       `json:"epoch"`
	Digest  string    `json:"digest"` // of the update
	SHA256  string    `json:"sha256"` // of the package
	PID     int       `json:"pid,omitempty"`
	Started time.Time `json:"started"`
}

// NewInstaller is the Installer of a Mac.
func NewInstaller(version, dir string) *Installer {
	return &Installer{Version: version, Dir: dir, Check: checkPackageSignature, Start: startInstaller, Alive: alive}
}

func (in *Installer) file(name string) string { return filepath.Join(in.Dir, name) }

func (in *Installer) limit() time.Duration { return cmp.Or(in.Limit, installLimit) }

// installer names what installs the package, for reasons.
func (in *Installer) installer() string {
	if in.Format != "" {
		return "the package manager"
	}
	return "the installer"
}

// choose decides about an update for a machine that has installed updates up
// to epoch had. It returns the name and SHA-256 of the package to install;
// nothing if the update is the version that runs; or why the update is
// refused.
func (in *Installer) choose(u *release.Update, l *release.PackageList, had int) (name, sum, refusal string) {
	switch {
	case u.Version == in.Version:
		return "", "", ""
	case u.Epoch < had:
		return "", "", fmt.Sprintf("update %s was withdrawn: its epoch is %d, and this machine has had epoch %d", u.Version, u.Epoch, had)
	}
	what := "Mac package"
	if in.Format == "" {
		name = release.MacPackage(u.Version)
	} else {
		if err := release.CheckPackageVersion(release.PackageVersion(u.Version)); err != nil {
			return "", "", fmt.Sprintf("update %s has no package that this machine installs: %v", u.Version, err)
		}
		name = release.LinuxPackage(in.Format, u.Version, in.Arch)
		what = "package for this machine"
		if name != "" {
			what = "package " + name
		}
	}
	if l != nil && name != "" {
		if sum, ok := l.Packages[name]; ok {
			return name, sum, ""
		}
	}
	return "", "", fmt.Sprintf("update %s has no %s", u.Version, what)
}

// selfUpdate is how the program is updated, as it reports it: with an
// Installer, once the owner lets it, it installs packages itself.
func (e *engine) selfUpdate(s *State) string {
	p := e.program
	switch {
	case p.Installer == nil && p.mode == api.SelfUpdatePackageLocal:
		return api.SelfUpdatePackage
	case p.Installer != nil && p.mode == api.SelfUpdatePackage && s.Desired != nil && s.Desired.AutoUpdate:
		return api.SelfUpdatePackageOn
	}
	return p.mode
}

// keepPackage installs, where the owner lets it, the package of a signed
// update that names another version. It returns why that has not happened.
func (e *engine) keepPackage(ctx context.Context, d *decision, s *State, v *view) string {
	p, in := e.program, e.program.Installer
	if busy, about, why := e.settleInstall(v); busy || why != "" {
		if s.Desired == nil || s.Desired.Update == nil || s.Desired.Update.Digest() != about {
			return "" // the reason is about another update
		}
		return why
	}
	if !api.InstallsPackages(e.selfUpdate(s)) || s.Desired == nil || s.Desired.Update == nil || s.Revoked || e.stopping {
		return ""
	}
	digest := s.Desired.Update.Digest()
	if p.about != digest && e.busy["update"] == nil {
		p.about, p.err, p.next, p.attempts = digest, "", time.Time{}, backoff{}
	}
	refuse := func(reason string) string {
		e.trail.updateRefused(digest, reason)
		return reason
	}
	u, err := release.OpenUpdate(s.Desired.Update, e.cfg.keys)
	if err != nil {
		return refuse(err.Error())
	}
	var l *release.PackageList
	if s.Desired.Packages != nil {
		if l, err = release.OpenPackages(&release.UpdateFile{Envelope: *s.Desired.Update, Packages: s.Desired.Packages}, e.cfg.keys); err != nil {
			return refuse(err.Error())
		}
	}
	name, sum, why := in.choose(u, l, s.UpdateEpoch)
	switch {
	case why != "":
		return refuse(why)
	case name == "":
		if u.Epoch > s.UpdateEpoch {
			e.save(func(s *State) { s.UpdateEpoch = max(s.UpdateEpoch, u.Epoch) })
		}
		return ""
	case s.BadUpdate != nil && s.BadUpdate.Key == sum:
		return s.BadUpdate.Reason
	case e.busy["update"] != nil || !e.quiet(d, v):
		return p.err
	}
	if wait := time.Until(p.next); wait > 0 {
		v.again(wait)
		return p.err
	}
	allowed := func(ctx context.Context) string {
		if m := p.Mode(ctx); m != api.SelfUpdatePackage {
			return m
		}
		s := e.store.get()
		return e.selfUpdate(&s)
	}
	r := &installing{Version: u.Version, Epoch: u.Epoch, Digest: digest, SHA256: sum}
	e.log.Info("installing the package of an update", "version", u.Version)
	e.start(ctx, "update", "update", downloadLimit+time.Minute, func(ctx context.Context) error {
		return in.install(ctx, e.fleet, name, r, allowed)
	}, func(err error) {
		var bad errBadProgram
		var mode modeError
		switch {
		case errors.As(err, &mode):
			if string(mode) == api.SelfUpdateOff {
				p.mode = api.SelfUpdateOff
			}
		case err == nil:
			in.pending = r
		case errors.As(err, &bad):
			e.condemn(auditUpdateRefused, sum, u.Version, err.Error())
		default:
			p.err = refuse(fmt.Sprintf("update %s: %v", u.Version, err))
			p.attempts.max = time.Hour
			p.next = time.Now().Add(30*time.Second + p.attempts.next())
			e.log.Warn("could not install the package of an update", "error", err)
		}
	})
	return p.err
}

// install downloads the Mac package and checks it, and starts installing the
// package. If it does not start the installer, it leaves nothing behind.
func (in *Installer) install(ctx context.Context, f *fleet, name string, r *installing, allowed func(context.Context) string) (err error) {
	if err := in.clear(); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, in.clear())
		}
	}()
	if err := makeDir(in.Dir, 0o700); err != nil {
		return err
	}
	what := release.PackageVersion(r.Version)
	if in.Format == "" {
		if what, err = in.download(ctx, f, name, r); err != nil {
			return err
		}
	}
	if mode := allowed(ctx); !api.InstallsPackages(mode) {
		return modeError(mode)
	}
	r.Started = time.Now()
	if err := writeJSON(in.file("installing.json"), r); err != nil {
		return err
	}
	pid, err := in.Start(what, in.file("installer.log"), in.file("installer.status"))
	if err != nil {
		return fmt.Errorf("could not start %s: %w", in.installer(), err)
	}
	// The installer runs now, whatever happens here. Without its process ID
	// on disk, a restart waits for its status alone.
	r.PID = pid
	_ = writeJSON(in.file("installing.json"), r)
	return nil
}

// download downloads the Mac package into Dir and checks it. It returns the
// file.
func (in *Installer) download(ctx context.Context, f *fleet, name string, r *installing) (string, error) {
	file, err := os.CreateTemp(in.Dir, ".download-") // mode 0600
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	h := sha256.New()
	if err := f.download(ctx, api.PackagesPath+name, maxPackageSize, io.MultiWriter(file, h)); err != nil {
		return "", errors.Join(err, file.Close())
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != r.SHA256 {
		return "", errors.Join(fmt.Errorf("the download is not what was signed: its SHA-256 is %s, not %s", got, r.SHA256), file.Close())
	}
	pkg := in.file(name)
	if err := errors.Join(syncFile(file), file.Close(), os.Rename(file.Name(), pkg)); err != nil {
		return "", err
	}
	if err := in.Check(ctx, pkg); err != nil {
		return "", errBadProgram{err}
	}
	return pkg, nil
}

// settleInstall finds out how an installation that was started has ended.
// It reports whether it still runs, or why it did not work, and the digest
// of the update.
func (e *engine) settleInstall(v *view) (busy bool, about, why string) {
	in := e.program.Installer
	if !in.loaded {
		in.loaded = true
		var r installing
		if err := readJSON(in.file("installing.json"), &r); err != nil {
			e.log.Error("cannot tell what became of an installation", "error", err)
		}
		if r.Version != "" {
			in.pending = &r
		}
	}
	r := in.pending
	if r == nil {
		return false, "", ""
	}
	code, done := in.exitCode()
	if !done || code != 0 || r.Version == in.Version {
		in.succeeded = time.Time{}
	} else if in.succeeded.IsZero() {
		in.succeeded = time.Now()
	}
	switch {
	case r.Version == in.Version:
		e.save(func(s *State) {
			s.UpdateEpoch, s.BadUpdate = max(s.UpdateEpoch, r.Epoch), nil
			s.Updated = &api.Updated{Version: r.Version, Time: time.Now()}
		})
		e.trail.record(auditUpdateInstalled, audit.AppEvent{Subject: r.Digest, Details: map[string]any{"Version": r.Version, "Epoch": r.Epoch, "SHA256": r.SHA256}})
		e.log.Info("the package of an update is installed", "version", r.Version)
	case !done && (r.PID == 0 || in.Alive(r.PID)) && time.Since(r.Started) < in.limit():
		v.again(in.limit() - time.Since(r.Started))
		return true, r.Digest, ""
	case !done:
		why = in.installer() + " did not finish"
	case code != 0:
		log, _ := os.ReadFile(in.file("installer.log"))
		why = in.installer() + " failed" + cmp.Or(lastLine(string(log)), fmt.Sprintf(" with status %d", code))
	case time.Since(in.succeeded) < in.Grace:
		v.again(in.Grace - time.Since(in.succeeded))
		return true, r.Digest, ""
	default:
		why = "it was installed, but version " + in.Version + " still runs"
	}
	if why != "" {
		why = e.condemn(auditUpdateRefused, r.SHA256, r.Version, why)
	}
	in.pending = nil
	if err := in.clear(); err != nil {
		e.log.Error("could not clean up after the installation", "error", err)
	}
	return false, r.Digest, why
}

// exitCode returns how the installer ended, if it has.
func (in *Installer) exitCode() (int, bool) {
	data, err := os.ReadFile(in.file("installer.status"))
	if err != nil {
		return 0, false
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return -1, true
	}
	return code, true
}

// clear removes the package and what is known of its installation.
func (in *Installer) clear() error { return os.RemoveAll(in.Dir) }

// installerScript runs the installer apart from this program: in a session of
// its own, whose leader exits at once, so that it goes on when launchd stops
// or starts this program again. It writes the installer's exit status last.
const installerScript = `( /usr/sbin/installer -pkg "$1" -target / > "$2" 2>&1; echo $? > "$3.new"; mv -f "$3.new" "$3" ) < /dev/null > /dev/null 2>&1 &
echo $!`

func startInstaller(pkg, log, status string) (int, error) {
	cmd := exec.Command("/bin/sh", "-c", installerScript, "sh", pkg, log, status) //nolint:gosec,noctx // a fixed script; it must outlive this program
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := cmd.Output()
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(out)))
}

// alive reports whether a process runs.
func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// checkPackageSignature asks pkgutil whether the Developer ID Installer of
// MacTeamID signed a package.
func checkPackageSignature(ctx context.Context, path string) error {
	out, err := exec.CommandContext(ctx, "/usr/sbin/pkgutil", "--check-signature", path).Output() //nolint:gosec // a fixed command
	if bad := pkgutilSigned(string(out), MacTeamID); bad != nil {
		return bad
	}
	if err != nil {
		return fmt.Errorf("pkgutil: %w", err)
	}
	return nil
}

var chainEntry = regexp.MustCompile(`^[0-9]+\. (.*)$`)

// pkgutilSigned checks what pkgutil --check-signature says of a package:
// that Apple issued the certificate that signed it, for distribution, and
// that it is the Developer ID Installer certificate of team.
func pkgutilSigned(out, team string) error {
	if team == "" {
		return errors.New("this build does not say whose packages to trust")
	}
	var status string
	var chain []string
	inChain := false
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Status: "):
			status = strings.TrimPrefix(line, "Status: ")
		case line == "Certificate Chain:":
			inChain = true
		case inChain:
			if m := chainEntry.FindStringSubmatch(line); m != nil {
				chain = append(chain, m[1])
			}
		}
	}
	switch {
	case status != "signed by a developer certificate issued by Apple for distribution":
		return fmt.Errorf("the package is not signed with a Developer ID: %s", cmp.Or(status, "pkgutil says nothing of its signature"))
	case len(chain) < 2 || chain[len(chain)-1] != "Apple Root CA":
		return errors.New("the package's certificate does not lead to Apple's root")
	case !strings.HasPrefix(chain[0], "Developer ID Installer: ") || !strings.HasSuffix(chain[0], " ("+team+")"):
		return fmt.Errorf("the package is signed by %q, not by the Developer ID Installer of team %s", chain[0], team)
	}
	return nil
}
