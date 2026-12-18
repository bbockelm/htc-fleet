package release

import (
	"fmt"
	"path"
	"reflect"
	"regexp"
	"strings"
)

// Values for Component.Kind.
const (
	KindContainer = "container"
	KindProcess   = "process"
)

var (
	userRE     = regexp.MustCompile(`^_?[a-z][a-z0-9_-]{0,30}$`)
	platformRE = regexp.MustCompile(`^(linux|darwin)/[a-z0-9]+$`)
)

// RunsOn reports whether the release is for a host with this GOOS and GOARCH.
// A release without a platform is for Linux on any architecture.
func (r *Release) RunsOn(goos, goarch string) bool {
	if r.Platform == "" {
		return goos == "linux"
	}
	return r.Platform == goos+"/"+goarch
}

// IsProcess reports whether the component is a process of the host rather
// than a container.
func (c *Component) IsProcess() bool { return c.Kind == KindProcess }

// HostDirs are the directories of the host that a process owns whole: its
// ConfigDir and the directory of its TokenFile.
func (c *Component) HostDirs() []string {
	var dirs []string
	if c.ConfigDir != "" {
		dirs = append(dirs, c.ConfigDir)
	}
	if c.TokenFile != "" {
		dirs = append(dirs, path.Dir(c.TokenFile))
	}
	return dirs
}

// HostPrograms are the programs of the host that a process runs: Program and
// the first word of Reload, Drain and Idle.
func (c *Component) HostPrograms() []string {
	programs := []string{c.Program}
	for _, command := range [][]string{c.Reload, c.Drain, c.Idle} {
		if len(command) > 0 {
			programs = append(programs, command[0])
		}
	}
	return programs
}

// validatePlatform checks the platform, and what it allows.
func (r *Release) validatePlatform() (errs []error) {
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if r.Platform != "" && !platformRE.MatchString(r.Platform) {
		bad("platform %q", r.Platform)
	}
	darwin := strings.HasPrefix(r.Platform, "darwin/")
	if darwin && len(r.Networks) > 0 {
		bad("networks need Docker, which %s does not have", r.Platform)
	}
	if darwin && r.Isolation != nil {
		bad("isolation needs Docker, which %s does not have", r.Platform)
	}
	owner := map[string]string{} // directory: component
	for _, c := range r.Components {
		switch {
		case darwin && !c.IsProcess():
			bad("component %s: %s runs only processes", c.Name, r.Platform)
		case c.IsProcess() && r.Platform == "":
			bad("component %s: a release with a process must name its platform", c.Name)
		}
		if !c.IsProcess() {
			continue
		}
		for _, dir := range c.HostDirs() {
			for other, name := range owner {
				if dir == other || strings.HasPrefix(dir, other+"/") || strings.HasPrefix(other, dir+"/") {
					bad("component %s: %s overlaps %s, which belongs to %s", c.Name, dir, other, name)
				}
			}
			owner[dir] = c.Name
		}
	}
	return errs
}

// validateKind checks what depends on the kind of component.
func (c *Component) validateKind() (errs []error) {
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	switch c.Kind {
	case "", KindContainer:
		if !digestRE.MatchString(c.Image) {
			bad("image %q is not pinned by digest", c.Image)
		}
		if c.Program != "" {
			bad("program is only for processes")
		}
	case KindProcess:
		errs = append(errs, c.validateProcess()...)
	default:
		bad("kind %q", c.Kind)
	}
	return errs
}

func (c *Component) validateProcess() (errs []error) {
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	// Compared whole, so that a field added for containers is refused here
	// until somebody decides what it means for a process.
	if known := (Component{Name: c.Name, Kind: c.Kind, Program: c.Program, Command: c.Command, User: c.User,
		After: c.After, Env: c.Env, ConfigDir: c.ConfigDir, Files: c.Files, TokenFile: c.TokenFile,
		Reload: c.Reload, Drain: c.Drain, Idle: c.Idle, DrainLimitSeconds: c.DrainLimitSeconds,
		StopTimeoutSeconds: c.StopTimeoutSeconds}); !reflect.DeepEqual(known, *c) {
		bad("a process has a field that is only for containers")
	}
	if !cleanAbs(c.Program) {
		bad("program %q is not a clean absolute path", c.Program)
	}
	if c.User != "" && !userRE.MatchString(c.User) {
		bad("user %q", c.User)
	}
	for name, command := range map[string][]string{"reload": c.Reload, "drain": c.Drain, "idle": c.Idle} {
		if len(command) > 0 && !cleanAbs(command[0]) {
			bad("%s: %q is not a clean absolute path", name, command[0])
		}
	}
	if c.ConfigDir != "" && !cleanAbs(c.ConfigDir) {
		bad("config_dir %q is not a clean absolute path", c.ConfigDir)
	}
	if c.ConfigDir == "/" || c.TokenFile != "" && path.Dir(c.TokenFile) == "/" {
		bad("a process cannot own /")
	}
	return errs
}
