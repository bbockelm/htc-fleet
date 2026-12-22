// Package setup puts the agent on a machine and takes it off again.
package setup

import (
	"context"
	_ "embed" // for the units
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/agent"
	"github.com/bbockelm/htc-fleet/version"
)

//go:embed htc-zygote.service
var service string

//go:embed htc.slice
var slice string

//go:embed guard
var guard string

const (
	serviceUnit = "htc-zygote.service"
	sliceUnit   = "htc.slice"

	// localDir, in paths_*.go, belongs to the installer script's kind of
	// installation. The agent may write there, to update itself.
	localBinary  = localDir + "/htc-zygote"
	localGuard   = localDir + "/guard"
	localReceipt = localDir + "/installed"
	localCommand = "/usr/local/sbin/htc-zygote" // a link to localBinary
	localUnits   = "/etc/systemd/system"

	// PackagedBinary is where a package puts the program.
	PackagedBinary = "/usr/sbin/htc-zygote"
	packagedUnits  = "/usr/lib/systemd/system"
)

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ownedByPackage asks the package managers on this machine whether a file is
// theirs. If one cannot answer, the file counts as owned.
func ownedByPackage(ctx context.Context, path string) bool {
	if onMac {
		return pkgutilOwns(ctx, path)
	}
	for _, query := range [][]string{{"dpkg-query", "--search", path}, {"rpm", "--query", "--file", path}} {
		if _, err := exec.LookPath(query[0]); err != nil {
			continue
		}
		err := exec.CommandContext(ctx, query[0], query[1:]...).Run() //nolint:gosec // fixed commands
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			continue // not found
		}
		return true
	}
	return false
}

// host is the machine that setup changes. Paths are as the machine names
// them; root, which tests set, goes before each when a file is touched.
type host struct {
	root      string
	self      func() (string, error)
	owned     func(ctx context.Context, path string) bool
	systemctl func(ctx context.Context, args ...string) error

	// On a Mac launchd runs the agent, and only root may be able to change
	// the program.
	mac       bool
	launchctl func(ctx context.Context, args ...string) error
	rootOnly  func(path string) error
}

var machine = &host{self: os.Executable, owned: ownedByPackage, systemctl: systemctl,
	mac: onMac, launchctl: launchctl, rootOnly: agent.CheckOwnedByRoot}

func (h *host) path(p string) string { return filepath.Join(h.root, p) }

func (h *host) exists(p string) bool { return exists(h.path(p)) }

// Packaged reports whether a package looks after this installation.
func Packaged(ctx context.Context) bool { return machine.packaged(ctx) }

func (h *host) packaged(ctx context.Context) bool {
	unit := filepath.Join(packagedUnits, serviceUnit)
	if h.mac {
		unit = daemonPlist
	}
	self, err := h.self()
	return err != nil || h.owned(ctx, self) || h.exists(unit) && h.owned(ctx, unit)
}

// local reports whether the installer's kind of installation, or a unit of
// it, is here.
func (h *host) local() bool {
	if h.mac { // the package's program is at localBinary too
		return h.exists(localReceipt)
	}
	return h.exists(localReceipt) || h.exists(localBinary) || h.exists(filepath.Join(localUnits, serviceUnit))
}

// SelfUpdate says whether this program may replace itself. On a Mac only a
// package replaces it: the agent installs one if the machine's owner turns
// that on in the service, or ZYGOTE_SELF_UPDATE is True here, unless it is
// False here.
func SelfUpdate(ctx context.Context, cfg *agent.Config) string {
	if onMac {
		return macSelfUpdate(cfg)
	}
	if Packaged(ctx) {
		return api.SelfUpdatePackage
	}
	self, err := os.Executable()
	// Only an installation by Install has the guard, and only systemd runs it.
	if err != nil || self != localBinary || !exists(localReceipt) || os.Getenv("NOTIFY_SOCKET") == "" {
		return api.SelfUpdateOff
	}
	if cfg.SelfUpdate != nil && !*cfg.SelfUpdate {
		return api.SelfUpdateOff
	}
	return api.SelfUpdateOn
}

// macSelfUpdate is SelfUpdate on a Mac. ZYGOTE_SELF_UPDATE = Auto leaves the
// choice to the service; True and False make it here.
func macSelfUpdate(cfg *agent.Config) string {
	switch {
	case cfg.SelfUpdate == nil:
		return api.SelfUpdatePackage
	case *cfg.SelfUpdate:
		return api.SelfUpdatePackageLocal
	}
	return api.SelfUpdateOff
}

// Stale says what to do if an update of the program needs files around it that
// it did not bring along. It is empty if nothing needs to be done.
func Stale() string { return machine.stale() }

func (h *host) stale() string {
	if !h.exists(localReceipt) {
		return ""
	}
	for path, text := range localFiles(h.mac) {
		if data, err := os.ReadFile(h.path(path)); err != nil || string(data) != text {
			return fmt.Sprintf("version %s is in use, but %s is from another version; run the installer again", version.Version, path)
		}
	}
	return ""
}

// Refresh rewrites the unit, slice and guard of an installation by the
// installer as this version has them, and has systemd read them again. The
// program stays as it is. A package's files are left to the package manager.
func Refresh(ctx context.Context) error { return machine.refresh(ctx) }

func (h *host) refresh(ctx context.Context) error {
	switch {
	case h.mac:
		return errors.New("on a Mac the package puts the files in place")
	case !h.exists(localReceipt):
		return errors.New("htc-zygote was not put in place by the installer")
	case h.packaged(ctx):
		return errors.New("a package looks after this installation")
	}
	for path, text := range localFiles(false) {
		if err := replace(h.path(path), []byte(text), 0o644); err != nil {
			return err
		}
	}
	return h.systemctl(ctx, "daemon-reload")
}

// RefreshLimit is how long RefreshOutside waits.
const RefreshLimit = 2 * time.Minute

// RefreshOutside has systemd run Refresh, from localBinary, outside the
// agent's service, which may not write the units. The start of a oneshot
// service ends with it, so this waits for it. With --wait or --pipe,
// systemd-run would talk to systemd through D-Bus, which a machine may not
// have; as root without them, it uses systemd's own socket.
func RefreshOutside(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, RefreshLimit)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemd-run", "--quiet", "--collect", //nolint:gosec // fixed arguments
		"--service-type=oneshot", "--description=Rewrites the units of htc-zygote", localBinary, "refresh-install").CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemd-run: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// units returns the content of the unit files. With the guard, an update may
// be on trial, and stop-jobs is not run from a program that has yet to prove
// itself.
func units(binary, guardLine, writable string) map[string]string {
	stopJobs := binary + " stop-jobs"
	if guardLine != "" {
		stopJobs = "/bin/sh -c 'test -e " + filepath.Join(filepath.Dir(binary), "update", "trial") + " || exec " + stopJobs + "'"
	}
	return map[string]string{
		serviceUnit: strings.NewReplacer("@BINARY@", binary, "@GUARD@", guardLine, "@WRITABLE@", writable, "@STOPJOBS@", stopJobs).Replace(service),
		sliceUnit:   slice,
	}
}

func localFiles(mac bool) map[string]string {
	if mac {
		return map[string]string{daemonPlist: daemonFile()}
	}
	files := map[string]string{localGuard: guard}
	for name, text := range units(localBinary, "ExecStartPre=/bin/sh "+localGuard+"\n", "ReadWritePaths="+localDir+"\n") {
		files[filepath.Join(localUnits, name)] = text
	}
	return files
}

// replace writes a file in one step.
func replace(path string, data []byte, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // system directories
		return err
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, 0o600); err != nil { //nolint:gosec // our own paths, or the directory that package-files is given
		return err
	}
	return errors.Join(os.Chmod(tmp, mode), os.Rename(tmp, path))
}

// PackageFiles writes below root the files that a package owns, apart from
// the program: PackagedBinary, or on a Mac localBinary.
func PackageFiles(root string) error {
	if onMac {
		return replace(filepath.Join(root, daemonPlist), []byte(daemonFile()), 0o644)
	}
	for name, text := range units(PackagedBinary, "", "") {
		if err := replace(filepath.Join(root, packagedUnits, name), []byte(text), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// command is the link to localBinary that people type.
func (h *host) command() string {
	if h.mac {
		return macCommand
	}
	return localCommand
}

// installLocally puts this program and what belongs to it in place.
func (h *host) installLocally() error {
	self, err := h.self()
	if err != nil {
		return err
	}
	// A person has decided, so whatever an update was doing is over.
	if err := os.RemoveAll(h.path(filepath.Join(localDir, "update"))); err != nil {
		return err
	}
	if self != localBinary {
		data, err := os.ReadFile(h.path(self)) //nolint:gosec // ourselves
		if err != nil {
			return err
		}
		if err := replace(h.path(localBinary), data, 0o755); err != nil {
			return err
		}
	}
	for path, text := range localFiles(h.mac) {
		if err := replace(h.path(path), []byte(text), 0o644); err != nil {
			return err
		}
	}
	command := h.path(h.command())
	if err := os.MkdirAll(filepath.Dir(command), 0o755); err != nil { //nolint:gosec // a system directory
		return err
	}
	if err := os.Symlink(localBinary, command+".new"); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := os.Rename(command+".new", command); err != nil {
		return err
	}
	return replace(h.path(localReceipt), []byte(version.Version+"\n"), 0o644)
}

// removeLocal deletes the installer's kind of installation: the program, its
// command, guard and units. The settings, state and enrollment stay.
func (h *host) removeLocal() error {
	var errs []error
	for path := range localFiles(h.mac) {
		errs = append(errs, os.RemoveAll(h.path(path)))
	}
	return errors.Join(append(errs, os.RemoveAll(h.path(h.command())), os.RemoveAll(h.path(localDir)))...)
}

// plan is what Install does with the programs.
type plan int

const (
	planLocal        plan = iota // put this program in place, as the installer does
	planPackaged                 // use the package's
	planReplaceLocal             // use the package's, and remove the installer's
)

// plan decides, before anything is written, what Install does.
func (h *host) plan(ctx context.Context) (plan, error) {
	if !h.packaged(ctx) {
		return planLocal, nil
	}
	self, err := h.self()
	switch {
	case err == nil && h.owned(ctx, self) && h.local():
		return planReplaceLocal, nil
	case err == nil && h.owned(ctx, self):
		return planPackaged, nil
	case err == nil && strings.HasPrefix(self, localDir+"/") && h.exists(PackagedBinary) && h.owned(ctx, PackagedBinary):
		return 0, fmt.Errorf("htc-zygote is also installed as a package. Run the same command as sudo %s install: "+
			"it replaces this installation with the package's, and keeps the machine's enrollment", PackagedBinary)
	}
	return 0, errors.New("htc-zygote was installed as a package; upgrade it with the package manager")
}

// apply puts the programs in place as p says, and starts the agent.
func (h *host) apply(ctx context.Context, p plan) error {
	if h.mac {
		return h.applyOnMac(ctx, p)
	}
	switch p {
	case planLocal:
		if err := h.installLocally(); err != nil {
			return err
		}
	case planReplaceLocal:
		// Disabled first: what enabled it names the unit that goes.
		if err := h.systemctl(ctx, "disable", "--quiet", serviceUnit); err != nil {
			return err
		}
		if err := h.removeLocal(); err != nil {
			return err
		}
		fmt.Println("Replaced the installation by the installer with the package's.")
	}
	// A reload runs the program that is running again, so the package's
	// program takes over only by a restart. Containers keep running.
	start := "reload-or-restart" // starts it if it is not running
	if p == planReplaceLocal {
		start = "restart"
	}
	for _, args := range [][]string{
		{"daemon-reload"},
		{"enable", "--quiet", serviceUnit},
		{start, serviceUnit},
	} {
		if err := h.systemctl(ctx, args...); err != nil {
			return err
		}
	}
	return nil
}

// Install sets this machine up and starts the agent. With a service and keys
// it writes them to agent.InstallConf, and the keys to agent.KeysDir; a later
// file in agent.ConfigDir that names others wins over them. Without, the
// settings must be there already.
func Install(ctx context.Context, service string, keys []string) error {
	switch {
	case onMac && !exists("/bin/launchctl"):
		return errors.New("this machine has no launchd")
	case !onMac && !exists("/run/systemd/system"):
		return errors.New("this machine does not run systemd")
	}
	p, err := machine.plan(ctx)
	if err != nil {
		return err
	}
	path := agent.DefaultConfigPath
	// A file that would be refused stops this before anything is written.
	if err := agent.CheckFile(path); err != nil {
		return err
	}
	if service != "" {
		// settings.json, and the copy in path, are for an earlier version
		// if an update is taken back.
		if err := agent.SaveInstalled(path, service, keys); err != nil {
			return err
		}
		if err := agent.WriteInstallConf(service, keys); err != nil {
			return err
		}
	} else if _, err := agent.ConvertInstalled(); err != nil {
		return err
	}
	now, err := agent.LoadConfig(agent.ConfigFile)
	if err != nil {
		return err
	}
	from := now.Origins()
	if service != "" && !strings.HasPrefix(from["FLEETD_URL"], agent.InstallConf+":") && now.Service != strings.TrimRight(service, "/") {
		fmt.Printf("%s names another service, which it keeps: %s\n", from["FLEETD_URL"], now.Service)
	}
	if service != "" && !strings.HasPrefix(from["FLEET_RELEASE_KEYS"], agent.InstallConf+":") {
		fmt.Printf("%s names release keys of its own, which it keeps.\n", from["FLEET_RELEASE_KEYS"])
	}
	return machine.apply(ctx, p)
}

// Stop stops the agent for good, and with it every container.
func Stop(ctx context.Context) error {
	if onMac {
		return machine.stopDaemon(ctx)
	}
	if !exists("/run/systemd/system") || systemctl(ctx, "cat", serviceUnit) != nil {
		return nil
	}
	return systemctl(ctx, "disable", "--now", "--quiet", serviceUnit)
}

// RemoveFiles deletes what Install and the agent have written. What belongs to
// a package stays.
func RemoveFiles(ctx context.Context, cfg *agent.Config) error {
	var errs []error
	packaged := Packaged(ctx)
	switch {
	case onMac && packaged:
		errs = append(errs, os.RemoveAll(localReceipt)) // the rest is the package's
	case !packaged || machine.local():
		errs = append(errs, machine.removeLocal())
		if !onMac && exists("/run/systemd/system") {
			errs = append(errs, systemctl(ctx, "daemon-reload"))
		}
	}
	if onMac {
		errs = append(errs, os.RemoveAll(DaemonLog))
	}
	for _, d := range []string{cfg.StateDir(), cfg.RunDir()} {
		errs = append(errs, os.RemoveAll(d))
	}
	etc := filepath.Dir(agent.DefaultConfigPath)
	if onMac && packaged {
		errs = append(errs, removeAllBut(etc, macPackageConf))
	} else {
		errs = append(errs, os.RemoveAll(etc))
	}
	return errors.Join(errs...)
}

// removeAllBut deletes dir and what it holds, apart from keep, a file below
// it, and the directories that lead to keep. Without keep, it deletes all.
func removeAllBut(dir, keep string) error {
	if info, err := os.Lstat(keep); err != nil || !info.Mode().IsRegular() || !strings.HasPrefix(keep, dir+"/") {
		return os.RemoveAll(dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		switch {
		case path == keep:
		case e.IsDir() && strings.HasPrefix(keep, path+"/"):
			errs = append(errs, removeAllBut(path, keep))
		default:
			errs = append(errs, os.RemoveAll(path))
		}
	}
	return errors.Join(errs...)
}

func systemctl(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput() //nolint:gosec // fixed arguments
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
