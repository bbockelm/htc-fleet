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

	// localDir belongs to the installer script's kind of installation. The
	// agent may write there, to update itself.
	localDir     = "/usr/local/lib/htc-zygote"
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

// Packaged reports whether a package looks after this installation.
func Packaged(ctx context.Context) bool {
	unit := filepath.Join(packagedUnits, serviceUnit)
	self, err := os.Executable()
	return err != nil || ownedByPackage(ctx, self) || exists(unit) && ownedByPackage(ctx, unit)
}

// SelfUpdate says whether this program may replace itself.
func SelfUpdate(ctx context.Context, cfg *agent.Config) string {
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

// Stale says what to do if an update of the program needs files around it that
// it did not bring along. It is empty if nothing needs to be done.
func Stale() string {
	if !exists(localReceipt) {
		return ""
	}
	for path, text := range localFiles() {
		if data, err := os.ReadFile(path); err != nil || string(data) != text { //nolint:gosec // fixed paths
			return fmt.Sprintf("version %s is in use, but %s is from another version; run the installer again", version.Version, path)
		}
	}
	return ""
}

// units returns the content of the unit files.
func units(binary, guardLine, writable string) map[string]string {
	return map[string]string{
		serviceUnit: strings.NewReplacer("@BINARY@", binary, "@GUARD@", guardLine, "@WRITABLE@", writable).Replace(service),
		sliceUnit:   slice,
	}
}

func localFiles() map[string]string {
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
// PackagedBinary.
func PackageFiles(root string) error {
	for name, text := range units(PackagedBinary, "", "") {
		if err := replace(filepath.Join(root, packagedUnits, name), []byte(text), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// installLocally puts this program and what belongs to it in place.
func installLocally() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	// A person has decided, so whatever an update was doing is over.
	if err := os.RemoveAll(filepath.Join(localDir, "update")); err != nil {
		return err
	}
	if self != localBinary {
		data, err := os.ReadFile(self) //nolint:gosec // ourselves
		if err != nil {
			return err
		}
		if err := replace(localBinary, data, 0o755); err != nil {
			return err
		}
	}
	for path, text := range localFiles() {
		if err := replace(path, []byte(text), 0o644); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(localCommand), 0o755); err != nil { //nolint:gosec // a system directory
		return err
	}
	if err := os.Symlink(localBinary, localCommand+".new"); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := os.Rename(localCommand+".new", localCommand); err != nil {
		return err
	}
	return replace(localReceipt, []byte(version.Version+"\n"), 0o644)
}

// Install sets this machine up and starts the agent. With a service and keys
// it writes them to agent.InstallConf, and the keys to agent.KeysDir; a later
// file in agent.ConfigDir that names others wins over them. Without, the
// settings must be there already.
func Install(ctx context.Context, service string, keys []string) error {
	if !exists("/run/systemd/system") {
		return errors.New("this machine does not run systemd")
	}
	packaged := Packaged(ctx)
	if self, err := os.Executable(); packaged && (err != nil || !ownedByPackage(ctx, self)) {
		return errors.New("htc-zygote was installed as a package; upgrade it with the package manager")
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
	if !packaged {
		if err := installLocally(); err != nil {
			return err
		}
	}
	for _, args := range [][]string{
		{"daemon-reload"},
		{"enable", "--quiet", serviceUnit},
		{"reload-or-restart", serviceUnit}, // starts it if it is not running
	} {
		if err := systemctl(ctx, args...); err != nil {
			return err
		}
	}
	return nil
}

// Stop stops the agent for good, and with it every container.
func Stop(ctx context.Context) error {
	if !exists("/run/systemd/system") || systemctl(ctx, "cat", serviceUnit) != nil {
		return nil
	}
	return systemctl(ctx, "disable", "--now", "--quiet", serviceUnit)
}

// RemoveFiles deletes what Install and the agent have written. What belongs to
// a package stays.
func RemoveFiles(ctx context.Context, cfg *agent.Config) error {
	var errs []error
	if !Packaged(ctx) {
		for path := range localFiles() {
			errs = append(errs, os.RemoveAll(path))
		}
		errs = append(errs, os.RemoveAll(localCommand), os.RemoveAll(localDir))
		if exists("/run/systemd/system") {
			errs = append(errs, systemctl(ctx, "daemon-reload"))
		}
	}
	for _, d := range []string{cfg.StateDir(), cfg.RunDir(), filepath.Dir(agent.DefaultConfigPath)} {
		errs = append(errs, os.RemoveAll(d))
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
