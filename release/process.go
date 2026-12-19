package release

import (
	"fmt"
	"path"
	"reflect"
	"regexp"
	"slices"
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

// ValidUser reports whether name may be the user of a process.
func ValidUser(name string) bool { return userRE.MatchString(name) }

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

// refusedEnv names variables of the environment that change what a program
// loads or runs. A process may not set them, whatever a machine allows.
var refusedEnv = []string{
	"PATH", "IFS", "ENV", "BASH_ENV", "SHELLOPTS", "BASHOPTS", "PS4", "PROMPT_COMMAND", "CDPATH", "GLOBIGNORE",
	"SHELL", "ZDOTDIR", "HOME", "TMPDIR", "OPENSSL_CONF", "OPENSSL_ENGINES", "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS",
	"JDK_JAVA_OPTIONS", "TCLLIBPATH", "GCONV_PATH", "LOCPATH", "NLSPATH", "PERLLIB", "CLASSPATH", "CONDOR_CONFIG",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "FTP_PROXY",
}

// refusedEnvPrefixes start the names of more such variables.
var refusedEnvPrefixes = []string{"DYLD_", "LD_", "PYTHON", "PERL5", "PERL_", "RUBY", "NODE_", "LUA_", "BASH_FUNC_", "MALLOC", "GIT_",
	"_CONDOR_"}

// RefusedEnv reports whether a process may never set the variable name, in
// any case.
func RefusedEnv(name string) bool {
	upper := strings.ToUpper(name)
	return slices.Contains(refusedEnv, upper) ||
		slices.ContainsFunc(refusedEnvPrefixes, func(p string) bool { return strings.HasPrefix(upper, p) })
}

// macLinks lead into /private on a Mac.
var macLinks = []string{"/etc", "/tmp", "/var"}

// HostPath spells a path of a process as a Mac resolves it: /etc, /tmp and
// /var are /private/etc, /private/tmp and /private/var.
func HostPath(p string) string {
	for _, link := range macLinks {
		if p == link || strings.HasPrefix(p, link+"/") {
			return "/private" + p
		}
	}
	return p
}

// SamePath reports whether two paths of processes are the same after
// HostPath, with letters in the same case.
func SamePath(a, b string) bool { return HostPath(a) == HostPath(b) }

// Below reports whether path is dir or lies under it after HostPath, with
// letters in any case, as on a Mac's file system.
func Below(path, dir string) bool {
	return under(strings.ToLower(HostPath(path)), strings.ToLower(HostPath(dir)))
}

// Within reports whether path is dir or lies under it after HostPath, with
// letters in the same case.
func Within(path, dir string) bool { return under(HostPath(path), HostPath(dir)) }

func under(path, dir string) bool { return path == dir || strings.HasPrefix(path, dir+"/") }

// ASCIIPath reports whether a path is printable ASCII, in which the case of
// letters is all that a Mac's file system ignores.
func ASCIIPath(p string) bool {
	return !strings.ContainsFunc(p, func(r rune) bool { return r < ' ' || r > '~' })
}

// HostPrograms are the programs of the host that a process runs: Program and
// the first word of Reload, Drain, Idle and Report.
func (c *Component) HostPrograms() []string {
	programs := []string{c.Program}
	for _, command := range [][]string{c.Reload, c.Drain, c.Idle, c.Report} {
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
	if r.Host != "" && r.Host != HostWSL {
		bad("host %q", r.Host)
	}
	darwin := strings.HasPrefix(r.Platform, "darwin/")
	if darwin && r.Host != "" {
		bad("a release for host %q runs on Linux, not %s", r.Host, r.Platform)
	}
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
				if Below(dir, other) || Below(other, dir) {
					bad("component %s: %s overlaps %s, which belongs to %s", c.Name, dir, other, name)
				}
			}
			owner[dir] = c.Name
		}
	}
	// What a release writes, a process of it may not run.
	for _, c := range r.Components {
		if !c.IsProcess() {
			continue
		}
		for _, program := range c.HostPrograms() {
			for dir, name := range owner {
				if Below(program, dir) {
					bad("component %s: %s lies in %s, which belongs to %s", c.Name, program, dir, name)
				}
			}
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
		StopTimeoutSeconds: c.StopTimeoutSeconds, Report: c.Report}); !reflect.DeepEqual(known, *c) {
		bad("a process has a field that is only for containers")
	}
	if !cleanAbs(c.Program) {
		bad("program %q is not a clean absolute path", c.Program)
	}
	if c.User != "" && !ValidUser(c.User) {
		bad("user %q", c.User)
	}
	for name, command := range map[string][]string{"reload": c.Reload, "drain": c.Drain, "idle": c.Idle, "report": c.Report} {
		if len(command) > 0 && !cleanAbs(command[0]) {
			bad("%s: %q is not a clean absolute path", name, command[0])
		}
	}
	if c.ConfigDir != "" && !cleanAbs(c.ConfigDir) {
		bad("config_dir %q is not a clean absolute path", c.ConfigDir)
	}
	for _, p := range append(c.HostPrograms(), c.ConfigDir, c.TokenFile) {
		if !ASCIIPath(p) {
			bad("%q is not in printable ASCII", p)
		}
	}
	if c.ConfigDir == "/" || c.TokenFile != "" && path.Dir(c.TokenFile) == "/" {
		bad("a process cannot own /")
	}
	for _, f := range c.Files {
		if f.Executable {
			bad("file %s: a process's files are not executable", f.Path)
		}
	}
	for name := range c.Env {
		if RefusedEnv(name) {
			bad("environment %s is not for a process", name)
		}
	}
	return errs
}
