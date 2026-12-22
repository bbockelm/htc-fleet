package agent

import (
	"runtime"
	"time"
)

// PackageLimit is how long the package manager may take to install the
// package of an update on Linux.
const PackageLimit = 15 * time.Minute

// NewPackageInstaller is the Installer of a Linux machine whose htc-zygote is
// a package of a kind, release.Deb or release.RPM. start has the package
// manager install a version of the package apart from this program, writing
// its output to the file log and its exit status to the file status.
func NewPackageInstaller(version, dir, format string, start func(version, log, status string) error) *Installer {
	return &Installer{Version: version, Dir: dir, Format: format, Arch: runtime.GOARCH,
		Start: func(v, log, status string) (int, error) { return 0, start(v, log, status) },
		Alive: func(int) bool { return true },
		// systemd stops the package manager a little after PackageLimit.
		Limit: PackageLimit + 5*time.Minute,
		// The package's script reloads the service as it installs.
		Grace: 2 * time.Minute,
	}
}
