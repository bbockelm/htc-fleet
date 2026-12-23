package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/htcondor/htc-fleet/internal/docker"
	"github.com/htcondor/htc-fleet/release"
)

// Runtime runs the components: Docker on Linux, launchd on a Mac.
type Runtime = dockerAPI

// NewRuntime returns what runs the components on this machine.
func NewRuntime(cfg *Config) Runtime {
	if runtime.GOOS == "darwin" {
		return newProcessHost(filepath.Join(cfg.stateDir, "launchd"), filepath.Join(cfg.runDir, "logs"), launchctl{domain: "system"})
	}
	return docker.New(DockerSocket)
}

// hostPlatform is GOOS/GOARCH, unless a test says otherwise.
func (c *Config) hostPlatform() string {
	if c.platform != "" {
		return c.platform
	}
	return runtime.GOOS + "/" + runtime.GOARCH
}

// checkPlatform refuses a release that is not for this machine.
func checkPlatform(r *release.Release, platform, kind string) error {
	switch goos, goarch, _ := strings.Cut(platform, "/"); {
	case r.Host == release.HostWSL && kind != release.HostWSL:
		return fmt.Errorf("release %s %s is for Windows PCs, and this machine is none", r.Name, r.Version)
	case r.Host == "" && kind == release.HostWSL:
		return fmt.Errorf("release %s %s is not for Windows PCs, and this machine is one", r.Name, r.Version)
	case r.RunsOn(goos, goarch):
		return nil
	}
	want := r.Platform
	if want == "" {
		want = "Linux"
	}
	return fmt.Errorf("release %s %s is for %s, and this machine is %s", r.Name, r.Version, want, platform)
}

// checkProcessPaths makes sure that only root can change the programs that
// processes run and the directories that they own, now and later. A missing
// directory is made when the process starts, below one that only root can
// change.
func checkProcessPaths(r *release.Release) error {
	var errs []error
	for _, c := range r.Components {
		if !c.IsProcess() {
			continue
		}
		for _, program := range c.HostPrograms() {
			if err := checkOwnedByRoot(program, true); err != nil {
				errs = append(errs, fmt.Errorf("%s: %s cannot be run: %w", c.Name, program, err))
			}
		}
		for _, dir := range c.HostDirs() {
			if err := checkOwnedByRoot(dir, true); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, fmt.Errorf("%s: %s cannot be used: %w", c.Name, dir, err))
			}
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("this machine's settings do not allow it: %w", errors.Join(errs...))
}

// CheckOwnedByRoot reports an error unless only root can change path and the
// directories above it.
func CheckOwnedByRoot(path string) error { return checkOwnedByRoot(path, true) }

// hostDir makes a process's directory, which only root can change, with
// nothing in it if empty is set. It must belong to root, as the directories
// above it do.
func hostDir(dir string, mode fs.FileMode, empty bool) error {
	if err := checkOwnedByRoot(dir, false); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if empty {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	if err := makeBindSource(dir); err != nil {
		return err
	}
	if err := checkOwnedByRoot(dir, false); err != nil {
		return err
	}
	if err := os.Chmod(dir, mode); err != nil {
		return err
	}
	return checkOwnedByRoot(dir, true)
}

// releaseDirs gives up the directories of a process: once it has gone,
// they are deleted. A process that uses them again waits until then. Only a
// process of launchd has them, and only those that allow lets a process own
// are deleted; it returns the others.
func releaseDirs(ctx context.Context, d dockerAPI, b *box, allow *Policy) (ignored []string, err error) {
	if _, processes := d.(*processHost); !processes || len(b.meta.Dirs) == 0 {
		return nil, nil
	}
	var dirs []string
	for _, dir := range b.meta.Dirs {
		if allow != nil && slices.ContainsFunc(allow.ConfigDirs, func(a string) bool { return release.Within(dir, a) }) {
			dirs = append(dirs, dir)
		} else {
			ignored = append(ignored, dir)
		}
	}
	if len(dirs) == 0 {
		return ignored, nil
	}
	if err := d.Stop(ctx, b.ID, b.meta.stopTimeout()); err != nil && !docker.IsNotFound(err) {
		return ignored, err
	}
	var errs []error
	for _, dir := range dirs {
		if err := checkOwnedByRoot(dir, false); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, os.RemoveAll(dir))
	}
	return ignored, errors.Join(errs...)
}

// overlaps reports whether two sets of directories share one, or one is
// below another, as release.Below compares them.
func overlaps(a, b []string) bool {
	return slices.ContainsFunc(a, func(x string) bool {
		return slices.ContainsFunc(b, func(y string) bool { return release.Below(x, y) || release.Below(y, x) })
	})
}
