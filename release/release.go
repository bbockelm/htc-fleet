// Package release defines what a fleet host runs: a signed set of container
// definitions and configuration templates, plus the per-host values that fill
// them in.
//
// The release is signed by a key the web service never holds. The service
// chooses which release a host runs and supplies values for the variables the
// release declares; it cannot add a container, a mount or a line of
// configuration. The host verifies the signature and renders the templates
// itself, with the same Render the service uses for its preview.
package release

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Format is the only release format this package reads.
const Format = 1

// Release is everything a host needs to run, except its own values.
type Release struct {
	Format  int    `json:"format"`
	Name    string `json:"name"`    // such as "chtc-spark"
	Version string `json:"version"` // shown to people; not ordered

	// Epoch only rises. A host refuses a release whose epoch is below the
	// highest it has run, so that a withdrawn release cannot be replayed.
	// Releases within one epoch may be rolled back and forth freely.
	Epoch int `json:"epoch"`

	// OfflineLimitHours is how long a host keeps running without reaching the
	// service. Zero means 168 hours.
	OfflineLimitHours int `json:"offline_limit_hours,omitempty"`

	Variables  map[string]Variable `json:"variables,omitempty"`
	Networks   []Network           `json:"networks,omitempty"`
	Components []Component         `json:"components"`

	// Isolation is optional. Hosts from before it refuse a release that has it.
	Isolation *Isolation `json:"isolation,omitempty"`
}

// Variable declares a per-host value. Values travel as strings.
type Variable struct {
	Type        string   `json:"type"` // "string", "int", "bool" or "enum"
	Description string   `json:"description,omitempty"`
	Default     *string  `json:"default,omitempty"` // a variable with no default is required
	Pattern     string   `json:"pattern,omitempty"` // string: must match in full; see SafePattern
	Enum        []string `json:"enum,omitempty"`
	Min         *int64   `json:"min,omitempty"`
	Max         *int64   `json:"max,omitempty"`
}

// TypeExpr is the type of a variable whose value is a ClassAd expression in
// HTCondor's configuration. Only format 2 has it.
const TypeExpr = "expr"

// Lookup finds a variable by name, in any case, as HTCondor matches names.
// It returns the name as the release spells it. A name that matches more
// than one variable is not found.
func (r *Release) Lookup(name string) (string, Variable, bool) {
	var found string
	for n := range r.Variables {
		if strings.EqualFold(n, name) {
			if found != "" {
				return "", Variable{}, false
			}
			found = n
		}
	}
	if found == "" {
		return "", Variable{}, false
	}
	return found, r.Variables[found], true
}

// SafePattern is what a string variable without its own pattern must match. It
// leaves out whitespace, quotes and "$", which mean something to HTCondor's
// configuration language and to JSON.
const SafePattern = `[A-Za-z0-9._:/@,+-]*`

// Network is a Docker network that the host creates.
type Network struct {
	Name    string            `json:"name"`
	Driver  string            `json:"driver"`
	Subnet  string            `json:"subnet,omitempty"`
	Gateway string            `json:"gateway,omitempty"`
	Options map[string]string `json:"options,omitempty"`
	After   string            `json:"after,omitempty"` // the component that provides the driver
}

// Component is one long-running container. All capabilities are dropped except
// CapAdd, and no-new-privileges is always set.
type Component struct {
	Name    string   `json:"name"`
	Image   string   `json:"image"` // pinned by digest
	Command []string `json:"command,omitempty"`
	User    string   `json:"user,omitempty"`
	After   []string `json:"after,omitempty"` // components that must be running first

	Network string            `json:"network"`       // "none", "bridge", "host" or the name of a Network
	Env     map[string]string `json:"env,omitempty"` // values are templates
	CapAdd  []string          `json:"cap_add,omitempty"`
	Devices []string          `json:"devices,omitempty"`
	GPUs    bool              `json:"gpus,omitempty"` // the host's GPUs, if it has any
	HostPID bool              `json:"host_pid,omitempty"`
	Mounts  []Mount           `json:"mounts,omitempty"`
	Tmpfs   []string          `json:"tmpfs,omitempty"`

	// DockerSocket mounts the host's Docker socket, which is root on the host.
	DockerSocket   bool   `json:"docker_socket,omitempty"`
	WritableCgroup bool   `json:"writable_cgroup,omitempty"`
	Seccomp        string `json:"seccomp,omitempty"`  // a profile's content; empty for Docker's default
	AppArmor       string `json:"apparmor,omitempty"` // a profile's content; empty for Docker's default
	ShmSizeMB      int    `json:"shm_size_mb,omitempty"`
	PidsLimit      int    `json:"pids_limit,omitempty"`

	// Files are rendered into one directory, mounted read-only at ConfigDir.
	// They are replaced by rename, so the container sees each change whole.
	ConfigDir string `json:"config_dir,omitempty"`
	Files     []File `json:"files,omitempty"`

	// TokenFile is where the pool token goes, readable by root only. Its
	// directory holds nothing else.
	TokenFile string `json:"token_file,omitempty"`

	// Reload is run in the container after a change that touches only files
	// marked Reload, or the token. Any other change replaces the container.
	Reload []string `json:"reload,omitempty"`
	// Drain is run before the container is replaced; Idle must then exit 0
	// before the replacement starts, or DrainLimitSeconds pass.
	Drain              []string `json:"drain,omitempty"`
	Idle               []string `json:"idle,omitempty"`
	DrainLimitSeconds  int      `json:"drain_limit_seconds,omitempty"`
	StopTimeoutSeconds int      `json:"stop_timeout_seconds,omitempty"`

	// JobLabel marks containers that this component starts through the Docker
	// socket. They outlive it, so the host removes them whenever it is not
	// running.
	JobLabel string `json:"job_label,omitempty"`
}

// Mount makes a host path or a Docker volume visible in a container.
type Mount struct {
	Type     string `json:"type"` // "bind" or "volume"
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
	Create   bool   `json:"create,omitempty"`   // make a missing bind source, root-owned and mode 0755
	Optional bool   `json:"optional,omitempty"` // skip a missing bind source
}

// File is a configuration file. Template text is copied as it is, except that
// {{name}} becomes the value of the variable.
type File struct {
	Path       string `json:"path"` // relative to ConfigDir
	Template   string `json:"template"`
	Executable bool   `json:"executable,omitempty"`
	Reload     bool   `json:"reload,omitempty"`
}

var (
	nameRE   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	digestRE = regexp.MustCompile(`^[a-z0-9][a-zA-Z0-9._:/-]*@sha256:[0-9a-f]{64}$`)
	varRE    = regexp.MustCompile(`\{\{([^{}]*)\}\}`)
)

// Validate reports whether the release is well formed. It says nothing about
// whether a host is willing to run it; that is the host's own policy.
func (r *Release) Validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if r.Format != Format {
		return fmt.Errorf("release format %d, want %d", r.Format, Format)
	}
	if !nameRE.MatchString(r.Name) {
		bad("release name %q", r.Name)
	}
	if r.Version == "" {
		bad("release has no version")
	}
	if r.Epoch < 0 || r.OfflineLimitHours < 0 {
		bad("epoch and offline_limit_hours cannot be negative")
	}
	for name, v := range r.Variables {
		if !nameRE.MatchString(name) {
			bad("variable name %q", name)
		}
		if err := v.validate(); err != nil {
			bad("variable %s: %w", name, err)
		}
	}
	if len(r.Components) == 0 {
		bad("release has no components")
	}
	started := map[string]bool{}
	for i := range r.Components {
		c := &r.Components[i]
		if !nameRE.MatchString(c.Name) || started[c.Name] {
			bad("component name %q is malformed or repeated", c.Name)
		}
		for _, dep := range c.After {
			if !started[dep] {
				bad("component %s: after %q, which is not listed before it", c.Name, dep)
			}
		}
		for _, err := range c.validate(r) {
			bad("component %s: %w", c.Name, err)
		}
		started[c.Name] = true
	}
	networks := map[string]bool{"none": true, "bridge": true, "host": true}
	for _, n := range r.Networks {
		if !nameRE.MatchString(n.Name) || networks[n.Name] {
			bad("network name %q is malformed, reserved or repeated", n.Name)
		}
		if n.Driver == "" {
			bad("network %s has no driver", n.Name)
		}
		if n.After != "" && !started[n.After] {
			bad("network %s: after %q, which is not a component", n.Name, n.After)
		}
		networks[n.Name] = true
	}
	for _, c := range r.Components {
		if !networks[c.Network] {
			bad("component %s: unknown network %q", c.Name, c.Network)
		}
	}
	if r.Isolation != nil {
		for _, err := range r.validateIsolation() {
			bad("isolation: %w", err)
		}
	}
	return errors.Join(errs...)
}

func (c *Component) validate(r *Release) (errs []error) {
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if !digestRE.MatchString(c.Image) {
		bad("image %q is not pinned by digest", c.Image)
	}
	for _, m := range c.Mounts {
		switch {
		case m.Type != "bind" && m.Type != "volume":
			bad("mount type %q", m.Type)
		case m.Type == "bind" && !cleanAbs(m.Source):
			bad("bind source %q is not a clean absolute path", m.Source)
		case m.Type == "volume" && !nameRE.MatchString(m.Source):
			bad("volume name %q", m.Source)
		}
		if !cleanAbs(m.Target) {
			bad("mount target %q is not a clean absolute path", m.Target)
		}
	}
	if len(c.Files) > 0 && !cleanAbs(c.ConfigDir) {
		bad("config_dir %q is not a clean absolute path", c.ConfigDir)
	}
	seen := map[string]bool{}
	for _, f := range c.Files {
		if !cleanRel(f.Path) || seen[f.Path] {
			bad("file path %q is unsafe or repeated", f.Path)
		}
		seen[f.Path] = true
		for _, err := range r.checkTemplate(f.Template) {
			bad("file %s: %w", f.Path, err)
		}
	}
	for name, value := range c.Env {
		if name == "" || strings.ContainsAny(name, "=\x00") {
			bad("environment name %q", name)
		}
		for _, err := range r.checkTemplate(value) {
			bad("environment %s: %w", name, err)
		}
	}
	if c.TokenFile != "" && !cleanAbs(c.TokenFile) {
		bad("token_file %q is not a clean absolute path", c.TokenFile)
	}
	return errs
}

func (r *Release) checkTemplate(text string) (errs []error) {
	for _, m := range varRE.FindAllStringSubmatch(text, -1) {
		if _, ok := r.Variables[strings.TrimSpace(m[1])]; !ok {
			errs = append(errs, fmt.Errorf("undeclared variable %q", m[0]))
		}
	}
	return errs
}

func cleanAbs(p string) bool {
	return strings.HasPrefix(p, "/") && path.Clean(p) == p && !strings.ContainsAny(p, ":,\x00\n")
}

func cleanRel(p string) bool {
	return p != "" && p != "." && !strings.HasPrefix(p, "/") && path.Clean(p) == p &&
		p != ".." && !strings.HasPrefix(p, "../") && !strings.ContainsAny(p, "\x00\n")
}

func (v *Variable) validate() error {
	switch v.Type {
	case "string", "int", "bool":
	case "enum":
		if len(v.Enum) == 0 {
			return errors.New("enum with no values")
		}
	default:
		return fmt.Errorf("type %q", v.Type)
	}
	if _, err := regexp.Compile(v.Pattern); err != nil {
		return err
	}
	if v.Default != nil {
		if err := v.Check(*v.Default); err != nil {
			return fmt.Errorf("default: %w", err)
		}
	}
	return nil
}

// Check reports whether value is allowed for this variable.
func (v *Variable) Check(value string) error {
	for _, c := range value {
		if c < ' ' || c == 0x7f || c == 0x85 || c == 0x2028 || c == 0x2029 {
			return errors.New("control characters and line breaks are not allowed")
		}
	}
	switch v.Type {
	case "string":
		pattern := v.Pattern
		if pattern == "" {
			pattern = SafePattern
		}
		re, err := regexp.Compile(`\A(?:` + pattern + `)\z`)
		if err != nil {
			return err
		}
		if !re.MatchString(value) {
			return fmt.Errorf("%q does not match %s", value, pattern)
		}
	case "int":
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || strconv.FormatInt(n, 10) != value {
			return fmt.Errorf("%q is not an integer", value)
		}
		if v.Min != nil && n < *v.Min || v.Max != nil && n > *v.Max {
			return fmt.Errorf("%d is out of range", n)
		}
	case "bool":
		if value != "true" && value != "false" {
			return fmt.Errorf("%q is not true or false", value)
		}
	case "enum":
		if !slices.Contains(v.Enum, value) {
			return fmt.Errorf("%q is not one of %s", value, strings.Join(v.Enum, ", "))
		}
	default:
		return fmt.Errorf("type %q", v.Type)
	}
	return nil
}

// Render checks values, applies defaults, and returns a copy of the release
// with every template filled in. A value the release does not declare is an
// error, as is a missing required one.
func (r *Release) Render(values map[string]string) (*Release, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	var errs []error
	full := map[string]string{}
	for name := range values {
		if _, ok := r.Variables[name]; !ok {
			errs = append(errs, fmt.Errorf("value for undeclared variable %q", name))
		}
	}
	for name, v := range r.Variables {
		value, ok := values[name]
		if !ok {
			if v.Default == nil {
				errs = append(errs, fmt.Errorf("variable %s has no value", name))
				continue
			}
			value = *v.Default
		}
		if err := v.Check(value); err != nil {
			errs = append(errs, fmt.Errorf("variable %s: %w", name, err))
		}
		full[name] = value
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	fill := func(text string) string {
		return varRE.ReplaceAllStringFunc(text, func(m string) string {
			return full[strings.TrimSpace(m[2:len(m)-2])]
		})
	}
	out := *r
	out.Components = slices.Clone(r.Components)
	for i := range out.Components {
		c := &out.Components[i]
		c.Files = slices.Clone(c.Files)
		for j := range c.Files {
			c.Files[j].Template = fill(c.Files[j].Template)
		}
		env := make(map[string]string, len(c.Env))
		for name, value := range c.Env {
			env[name] = fill(value)
		}
		c.Env = env
	}
	if r.Isolation != nil {
		iso, err := renderIsolation(r.Isolation, fill)
		if err != nil {
			return nil, err
		}
		out.Isolation = iso
	}
	return &out, nil
}
