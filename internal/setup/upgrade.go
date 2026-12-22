package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/agent"
	"github.com/bbockelm/htc-fleet/release"
)

const (
	// fleetRepo is the ID of the service's repository on a machine, as its
	// repository files name it, and aptSources the file of apt.
	fleetRepo  = "htc-fleet"
	aptSources = "/etc/apt/sources.list.d/htc-fleet.sources"
	aptGet     = "/usr/bin/apt-get"
	dnf        = "/usr/bin/dnf"
	// upgradeUnit is the transient unit that UpgradePackage runs in.
	upgradeUnit = "htc-zygote-upgrade"
	// UpgradeLimit is how long UpgradePackage lets the package manager take.
	UpgradeLimit = agent.PackageLimit
	// timedOut is the status that UpgradePackage writes after UpgradeLimit.
	timedOut = 124
)

// managers are the programs that upgrade each kind of package.
var managers = map[string]string{release.Deb: aptGet, release.RPM: dnf}

// PackageFormat is release.Deb or release.RPM if a package of that kind
// looks after this installation, the program runs from it, and the machine
// has what UpgradePackage needs: systemd, and apt-get or dnf. It is empty
// otherwise.
func PackageFormat(ctx context.Context) string { return machine.packageFormat(ctx) }

func (h *host) packageFormat(ctx context.Context) string {
	if h.mac || !h.exists("/run/systemd/system") {
		return ""
	}
	self, err := h.self()
	if err != nil || self != PackagedBinary {
		return ""
	}
	format := h.format(ctx, self)
	if format == "" || !h.exists(managers[format]) {
		return ""
	}
	return format
}

// packageFormatOf asks dpkg and rpm whether a file is theirs.
func packageFormatOf(ctx context.Context, path string) string {
	for format, query := range map[string][]string{release.Deb: {"dpkg-query", "--search", path}, release.RPM: {"rpm", "--query", "--file", path}} {
		if _, err := exec.LookPath(query[0]); err != nil {
			continue
		}
		if exec.CommandContext(ctx, query[0], query[1:]...).Run() == nil { //nolint:gosec // fixed commands
			return format
		}
	}
	return ""
}

// packageSelfUpdate is SelfUpdate where the agent installs packages itself.
// ZYGOTE_SELF_UPDATE = Auto leaves the choice to the service; True and False
// make it here.
func packageSelfUpdate(cfg *agent.Config) string {
	switch {
	case cfg.SelfUpdate == nil:
		return api.SelfUpdatePackage
	case *cfg.SelfUpdate:
		return api.SelfUpdatePackageLocal
	}
	return api.SelfUpdateOff
}

// checkUpgrade reports whether UpgradePackage takes a kind of package and a
// version.
func checkUpgrade(format, version string) error {
	if managers[format] == "" {
		return fmt.Errorf("%q is not a kind of package", format)
	}
	return release.CheckPackageVersion(version)
}

// upgradeCommands are what UpgradePackage runs. apt reads the lists of the
// service's repository again, and no other's, then installs that one version,
// what it strictly needs and nothing else, keeping changed configuration
// files. dnf uses the service's repository alone.
func upgradeCommands(format, version string) [][]string {
	switch format {
	case release.Deb:
		return [][]string{
			{aptGet, "update", "-o", "Dir::Etc::SourceList=" + aptSources, "-o", "Dir::Etc::SourceParts=-",
				"-o", "APT::Get::List-Cleanup=0", "-o", "DPkg::Lock::Timeout=300"},
			{aptGet, "install", "--yes", "--no-install-recommends", "--no-remove", "--allow-downgrades",
				"-o", "DPkg::Lock::Timeout=300", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold",
				"htc-zygote=" + version},
		}
	case release.RPM:
		return [][]string{{dnf, "--assumeyes", "--refresh", "--repo=" + fleetRepo, "--setopt=install_weak_deps=False",
			"install", "htc-zygote-" + version}}
	}
	return nil
}

// upgradeEnv is added to the environment of the package manager. needrestart
// would otherwise restart services, Docker among them.
var upgradeEnv = []string{"DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_SUSPEND=1"}

// upgradeArgs are those of systemd-run for UpgradePackage.
func upgradeArgs(format, version, log, status string) []string {
	return []string{"--quiet", "--collect", "--unit=" + upgradeUnit, "--description=Upgrades htc-zygote",
		"--property=RuntimeMaxSec=" + strconv.Itoa(int((UpgradeLimit + time.Minute).Seconds())),
		PackagedBinary, "upgrade-package", format, version, log, status}
}

// StartUpgrade has systemd run UpgradePackage, from PackagedBinary, outside
// the agent's service, which may not run the package manager. It returns once
// the unit has started; the package's script starts the new version. As in
// RefreshOutside, systemd-run is used without --wait.
func StartUpgrade(ctx context.Context, format, version, log, status string) error {
	if err := checkUpgrade(format, version); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemd-run", upgradeArgs(format, version, log, status)...).CombinedOutput() //nolint:gosec // fixed arguments and a checked version
	if err != nil {
		return fmt.Errorf("systemd-run: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// runner runs a command with its output going to out, and returns its exit
// status.
type runner func(ctx context.Context, out io.Writer, env, argv []string) (int, error)

// UpgradePackage has the package manager install a version of htc-zygote, of
// a kind of package, from the service's repository. It writes the output to
// the file log and, last, the exit status to the file status.
func UpgradePackage(ctx context.Context, format, version, log, status string) error {
	return machine.upgradePackage(ctx, format, version, log, status, runPackageManager)
}

func (h *host) upgradePackage(ctx context.Context, format, version, log, status string, run runner) error {
	out, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // the agent's own file
	if err != nil {
		return err
	}
	code, why := h.upgrade(ctx, out, format, version, run)
	if why != "" {
		_, _ = fmt.Fprintln(out, why)
	}
	err = errors.Join(out.Close(), replace(status, []byte(strconv.Itoa(code)+"\n"), 0o600))
	if why != "" {
		err = errors.Join(errors.New(why), err)
	}
	return err
}

// upgrade runs the commands, and returns the status, and why it failed if
// that is not in the output.
func (h *host) upgrade(ctx context.Context, out io.Writer, format, version string, run runner) (int, string) {
	if err := checkUpgrade(format, version); err != nil {
		return 2, err.Error()
	}
	if format == release.Deb && !h.exists(aptSources) {
		return 1, "the service's repository is not in " + aptSources
	}
	ctx, cancel := context.WithTimeout(ctx, UpgradeLimit)
	defer cancel()
	for _, argv := range upgradeCommands(format, version) {
		code, err := run(ctx, out, upgradeEnv, argv)
		switch {
		case ctx.Err() != nil:
			return timedOut, fmt.Sprintf("%s took more than %s", filepath.Base(argv[0]), UpgradeLimit)
		case err != nil:
			return 1, fmt.Sprintf("could not run %s: %v", argv[0], err)
		case code != 0:
			return code, ""
		}
	}
	return 0, ""
}

// runPackageManager runs a command. Past the deadline it is asked to stop,
// and killed if it does not within a minute.
func runPackageManager(ctx context.Context, out io.Writer, env, argv []string) (int, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // fixed commands and a checked version
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = time.Minute
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}
