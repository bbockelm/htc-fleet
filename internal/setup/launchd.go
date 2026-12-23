package setup

import (
	"context"
	_ "embed" // for the LaunchDaemon
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/htcondor/htc-fleet/internal/agent"
)

//go:embed htc-zygote.plist
var launchDaemon string

// On a Mac launchd runs the agent, and a package is the only way to update it.
// Installer and package put the program at localBinary.
const (
	onMac        = runtime.GOOS == "darwin"
	daemonLabel  = "edu.wisc.chtc.htc-zygote"
	daemonTarget = "system/" + daemonLabel
	daemonPlist  = "/Library/LaunchDaemons/" + daemonLabel + ".plist"
	macCommand   = "/usr/local/bin/htc-zygote" // a link to localBinary

	// DaemonLog is where launchd puts what the agent writes.
	DaemonLog = "/private/var/log/htc-zygote.log"
	// MacReleaseKeys is where the package puts the keys of the releases.
	MacReleaseKeys = "/opt/htc-zygote/release-keys"
	// macPackageConf is the package's settings, which its postinstall
	// writes and remove keeps.
	macPackageConf = agent.ConfigDir + "/10-mac.conf"
)

// daemonFile is the LaunchDaemon, which runs localBinary.
func daemonFile() string {
	return strings.ReplaceAll(launchDaemon, "@BINARY@", localBinary)
}

// applyOnMac puts the program in place as p says, makes sure that only root
// can change it, and starts the agent.
func (h *host) applyOnMac(ctx context.Context, p plan) error {
	switch p {
	case planLocal:
		if err := os.MkdirAll(h.path(localDir), 0o755); err != nil { //nolint:gosec // a system directory
			return err
		}
		// launchd runs localBinary as root.
		if err := h.rootOnly(h.path(localDir)); err != nil {
			return fmt.Errorf("cannot install in %s: %w", localDir, err)
		}
		before, _ := os.ReadFile(h.path(daemonPlist))
		if err := h.installLocally(); err != nil {
			return err
		}
		if before != nil && string(before) != daemonFile() && h.launchctl(ctx, "print", daemonTarget) == nil {
			fmt.Printf("%s has changed. It takes effect when htc-zygote starts again, which stops the components:\n"+
				"  sudo launchctl kickstart -k %s\n", daemonPlist, daemonTarget)
		}
	case planReplaceLocal:
		// The package's program and LaunchDaemon are where the installer's were.
		if err := os.RemoveAll(h.path(localReceipt)); err != nil {
			return err
		}
	}
	if err := h.rootOnly(h.path(localBinary)); err != nil {
		return fmt.Errorf("launchd would run %s as root: %w", localBinary, err)
	}
	return h.startDaemon(ctx)
}

// startDaemon starts the agent, or makes it start the program on disk again if
// it runs. Its components keep running.
func (h *host) startDaemon(ctx context.Context) error {
	if h.launchctl(ctx, "print", daemonTarget) == nil {
		if h.launchctl(ctx, "kill", "SIGHUP", daemonTarget) == nil {
			return nil
		}
		return h.launchctl(ctx, "kickstart", daemonTarget) // loaded, not running
	}
	if err := h.launchctl(ctx, "enable", daemonTarget); err != nil {
		return err
	}
	return h.launchctl(ctx, "bootstrap", "system", daemonPlist)
}

// stopDaemon stops the agent, which stops its components, and keeps launchd
// from starting it again at the next boot.
func (h *host) stopDaemon(ctx context.Context) error {
	if !h.exists(daemonPlist) {
		return nil
	}
	if err := h.launchctl(ctx, "disable", daemonTarget); err != nil {
		return err
	}
	if h.launchctl(ctx, "print", daemonTarget) != nil {
		return nil
	}
	return h.launchctl(ctx, "bootout", daemonTarget)
}

// pkgutilOwns asks the receipts of macOS installer packages whether path is
// theirs. If pkgutil cannot answer, it counts as theirs.
func pkgutilOwns(ctx context.Context, path string) bool {
	out, err := exec.CommandContext(ctx, "/usr/sbin/pkgutil", "--file-info", path).Output() //nolint:gosec // a fixed command
	return err != nil || hasPkgID(string(out))
}

func hasPkgID(out string) bool {
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "pkgid: ") {
			return true
		}
	}
	return false
}

func launchctl(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "/bin/launchctl", args...).CombinedOutput() //nolint:gosec // fixed arguments
	if err != nil {
		return fmt.Errorf("launchctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
