// Package release defines what a fleet host runs: a signed set of container or
// process definitions and configuration templates, plus the per-host values
// that fill them in.
//
// The release is signed by a key the web service never holds. The service
// chooses which release a host runs and supplies values for the variables the
// release declares; it cannot add a container, a mount or a line of
// configuration. The host verifies the signature and renders the templates
// itself, with the same Render the service uses for its preview.
package release

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/PelicanPlatform/classad/parser"
)

// The release formats. In FormatConf, variables are HTCondor configuration
// knobs: a variable's name is a knob's, it may be an expression (TypeExpr),
// and a file may be a layer (File.Layer) that the host writes as
// assignments.
const (
	Format     = 1
	FormatConf = 2
)

// Formats are the release formats that this package reads.
var Formats = []int{Format, FormatConf}

// The features of releases that hosts from before them refuse.
const (
	FeatureReport     = "report"      // the report command of a component
	FeatureDNS        = "dns"         // the name servers of a container
	FeatureDockerJobs = "docker_jobs" // a Docker socket for a component's jobs
	// FeatureEndorsed is a release signed by an endorsed key (Endorsement).
	// Needs does not report it: it is about the signature.
	FeatureEndorsed = "endorsed"
)

// Features are what a release of these formats may use that hosts from before
// it refuse. Those hosts do not report it.
var Features = []string{FeatureReport, FeatureDNS, FeatureDockerJobs, FeatureEndorsed}

// Needs returns which of Features the release uses.
func (r *Release) Needs() []string {
	var out []string
	if slices.ContainsFunc(r.Components, func(c Component) bool { return len(c.Report) > 0 }) {
		out = append(out, FeatureReport)
	}
	if slices.ContainsFunc(r.Components, func(c Component) bool { return len(c.DNS) > 0 }) {
		out = append(out, FeatureDNS)
	}
	if slices.ContainsFunc(r.Components, func(c Component) bool { return c.DockerJobs != nil }) {
		out = append(out, FeatureDockerJobs)
	}
	return out
}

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

	// Platform is the one platform that the release is for, such as
	// "darwin/arm64". Empty means Linux on any architecture; see RunsOn.
	Platform string `json:"platform,omitempty"`

	// Host is the one kind of host that the release is for: HostWSL, or empty
	// for every other. Hosts from before it refuse a release that has it.
	Host string `json:"host,omitempty"`

	Variables  map[string]Variable `json:"variables,omitempty"`
	Networks   []Network           `json:"networks,omitempty"`
	Components []Component         `json:"components"`

	// Isolation is optional. Hosts from before it refuse a release that has it.
	Isolation *Isolation `json:"isolation,omitempty"`
}

// HostWSL is the kind of a host that is a Windows PC's WSL distribution, under
// the htc-wsl service.
const HostWSL = "wsl"

// Variable declares a per-host value. Values travel as strings.
type Variable struct {
	Type        string   `json:"type"` // "string", "int", "bool", "enum", or in FormatConf "expr"
	Description string   `json:"description,omitempty"`
	Default     *string  `json:"default,omitempty"` // a variable with no default is required
	Pattern     string   `json:"pattern,omitempty"` // string: must match in full; see SafePattern
	Enum        []string `json:"enum,omitempty"`
	Min         *int64   `json:"min,omitempty"`
	Max         *int64   `json:"max,omitempty"`
	// Reload, in FormatConf, puts the variable's profile and machine values
	// in the layer files marked Reload, so that a change of them reloads the
	// component rather than replacing it.
	Reload bool `json:"reload,omitempty"`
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

// Component is one long-running container, or a process on a host without
// Docker. In a container all capabilities are dropped except CapAdd, and
// no-new-privileges is always set.
//
// A process has only Name, Kind, Program, Command, User, After, Env, ConfigDir,
// Files, TokenFile, Reload, Drain, Idle, Report and the two time limits. Its
// program is already installed on the host: a release never brings one.
type Component struct {
	Name    string   `json:"name"`
	Kind    string   `json:"kind,omitempty"`    // KindContainer if empty
	Image   string   `json:"image,omitempty"`   // container: pinned by digest
	Program string   `json:"program,omitempty"` // process: an absolute path; Command holds its arguments
	Command []string `json:"command,omitempty"`
	User    string   `json:"user,omitempty"`  // process: an account of the host; root if empty
	After   []string `json:"after,omitempty"` // components that must be running first

	Network string `json:"network,omitempty"` // "none", "bridge", "host" or the name of a Network
	// DNS are the IP addresses of the container's name servers, which it asks
	// through its own network, so none is a loopback address. Empty leaves
	// them to Docker. Hosts from before it refuse a release that has it.
	DNS     []string          `json:"dns,omitempty"`
	Env     map[string]string `json:"env,omitempty"` // values are templates
	CapAdd  []string          `json:"cap_add,omitempty"`
	Devices []string          `json:"devices,omitempty"`
	GPUs    bool              `json:"gpus,omitempty"` // the host's GPUs, if it has any
	HostPID bool              `json:"host_pid,omitempty"`
	Mounts  []Mount           `json:"mounts,omitempty"`
	Tmpfs   []string          `json:"tmpfs,omitempty"`

	// DockerSocket mounts the host's Docker socket, which is root on the host.
	DockerSocket bool `json:"docker_socket,omitempty"`
	// DockerJobs gives the container a Docker socket of its own, at
	// DockerJobsSocket, through which it may make and manage containers for
	// its jobs and nothing else. Hosts from before it refuse a release that
	// has it.
	DockerJobs     *DockerJobs `json:"docker_jobs,omitempty"`
	WritableCgroup bool        `json:"writable_cgroup,omitempty"`
	Seccomp        string      `json:"seccomp,omitempty"`  // a profile's content; empty for Docker's default
	AppArmor       string      `json:"apparmor,omitempty"` // a profile's content; empty for Docker's default
	ShmSizeMB      int         `json:"shm_size_mb,omitempty"`
	PidsLimit      int         `json:"pids_limit,omitempty"`

	// Files are rendered into one directory, mounted read-only at ConfigDir.
	// They are replaced by rename, so the container sees each change whole.
	// For a process ConfigDir is the directory itself, and holds nothing else.
	ConfigDir string `json:"config_dir,omitempty"`
	Files     []File `json:"files,omitempty"`

	// TokenFile is where the pool token goes, readable by root only. Its
	// directory holds nothing else.
	TokenFile string `json:"token_file,omitempty"`

	// Reload, Drain, Idle and Report name a program of the host by its absolute
	// path if the component is a process.
	//
	// Reload is run in the container after a change that touches only files
	// marked Reload, or the token. Any other change replaces the container.
	Reload []string `json:"reload,omitempty"`
	// Drain is run before the container is replaced; Idle must then exit 0
	// before the replacement starts, or DrainLimitSeconds pass.
	Drain              []string `json:"drain,omitempty"`
	Idle               []string `json:"idle,omitempty"`
	DrainLimitSeconds  int      `json:"drain_limit_seconds,omitempty"`
	StopTimeoutSeconds int      `json:"stop_timeout_seconds,omitempty"`
	// Report is run in the container every 30 seconds while it runs. It
	// prints what ParseReport reads. Hosts from before it refuse a release
	// that has it.
	Report []string `json:"report,omitempty"`

	// JobLabel marks containers that this component starts through the Docker
	// socket. They outlive it, so the host removes them whenever it is not
	// running. With DockerJobs it is KEY=VALUE, and every container of a job
	// gets it.
	JobLabel string `json:"job_label,omitempty"`
}

// DockerJobsSocket is where a component with DockerJobs finds its socket.
// DOCKER_HOST says so too.
const DockerJobsSocket = "/run/htc-zygote-docker/docker.sock"

// DockerJobs is what a component may ask of Docker for its jobs. A job's
// container always has the component's job_label, no capabilities but
// CapAdd, no-new-privileges, nothing of the host's namespaces, a limit on its
// processes, a numbered user, and a cgroup within htc.slice.
type DockerJobs struct {
	// Images are the names that jobs' images have; one that ends in "/"
	// allows all below it. The component's own image is allowed too.
	Images []string `json:"images"`
	// Networks are those a job's container may be on: "none", or networks
	// of the release.
	Networks []string `json:"networks"`
	// DNS are the name servers that a job's container may be given.
	DNS []string `json:"dns,omitempty"`
	// Binds are the host paths, with what is below them, that a job's
	// container may mount. Each is at or below the source of a bind mount of
	// the component, and writable only if that is.
	Binds []JobBind `json:"binds,omitempty"`
	// Devices are host devices that a job's container may have.
	Devices []string `json:"devices,omitempty"`
	// GPUs lets a job's container have the GPUs that the component has.
	GPUs bool `json:"gpus,omitempty"`
	// CapAdd are capabilities that a job's container may keep.
	CapAdd []string `json:"cap_add,omitempty"`
	// Seccomp is a seccomp profile that a job's container may have in place
	// of Docker's.
	Seccomp string `json:"seccomp,omitempty"`
	// AppArmor lets a job's container run under the component's own
	// AppArmor profile.
	AppArmor bool `json:"apparmor,omitempty"`
	// Env are NAME=VALUE entries, of names that start with NVIDIA_, that a
	// job's container may have. It may have no others of such names.
	Env []string `json:"env,omitempty"`
	// MinUID is the lowest user and group number that a job's container
	// may run as; below 1 is 1.
	MinUID int `json:"min_uid,omitempty"`
}

// JobBind is a host path that jobs' containers may mount.
type JobBind struct {
	Path     string `json:"path"`
	Writable bool   `json:"writable,omitempty"`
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
//
// In FormatConf a file may instead be a layer, with no template: the host
// writes it as HTCondor configuration, NAME = value on each line. The layer
// "defaults" has the default of each variable that has one, "profile" the
// values of the host's profile, and "machine" the host's own values. A
// release puts them in the order in which they are read, so that the
// machine's win. A profile or machine layer marked Reload has the values of
// the variables marked Reload, and one not marked has the others; a
// component has each that its variables need.
type File struct {
	Path       string `json:"path"` // relative to ConfigDir
	Template   string `json:"template"`
	Layer      string `json:"layer,omitempty"`
	Executable bool   `json:"executable,omitempty"`
	Reload     bool   `json:"reload,omitempty"`
}

// LayersOf are the layers of values: profile and machine if either is given,
// which must then come to values, or else values as the profile's.
func LayersOf(values, profile, machine map[string]string) (Layers, error) {
	if profile == nil && machine == nil {
		return Layers{Profile: values}, nil
	}
	merged := maps.Clone(profile)
	if merged == nil {
		merged = map[string]string{}
	}
	maps.Copy(merged, machine)
	if !maps.Equal(merged, values) {
		return Layers{}, errors.New("the values of the profile and the machine do not come to the values")
	}
	return Layers{Profile: profile, Machine: machine}, nil
}

// The layers of FormatConf.
const (
	LayerDefaults = "defaults"
	LayerProfile  = "profile"
	LayerMachine  = "machine"
)

// Layers are a host's values by where they come from. Machine's win over
// Profile's, and both over the release's defaults.
type Layers struct {
	Profile, Machine map[string]string
}

// reservedNames may not be variables of FormatConf: a profile uses the first
// three, and HTCondor defines the others.
var reservedNames = []string{"FLEET_RELEASE", "FLEET_DESCRIPTION", "SETTABLE_ATTRS_OWNER", "MINUTE", "HOUR"}

var (
	nameRE   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	knobRE   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	digestRE = regexp.MustCompile(`^[a-z0-9][a-zA-Z0-9._:/-]*@sha256:[0-9a-f]{64}$`)
	varRE    = regexp.MustCompile(`\{\{([^{}]*)\}\}`)
)

// ValidName reports whether name is well formed as the name of a component,
// a network or a release.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// Validate reports whether the release is well formed. It says nothing about
// whether a host is willing to run it; that is the host's own policy.
func (r *Release) Validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if !slices.Contains(Formats, r.Format) {
		return fmt.Errorf("release format %d; this version reads formats %d and %d", r.Format, Format, FormatConf)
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
	for _, err := range r.checkVariables() {
		bad("%w", err)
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
		if !c.IsProcess() && !networks[c.Network] {
			bad("component %s: unknown network %q", c.Name, c.Network)
		}
	}
	errs = append(errs, r.validatePlatform()...)
	if r.Isolation != nil {
		for _, err := range r.validateIsolation() {
			bad("isolation: %w", err)
		}
	}
	return errors.Join(errs...)
}

func (c *Component) validate(r *Release) (errs []error) {
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	errs = append(errs, c.validateKind()...)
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
	for _, err := range c.checkLayers(r) {
		bad("%w", err)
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
	for _, server := range c.DNS {
		if err := checkDNS(server); err != nil {
			bad("%w", err)
		}
	}
	for _, err := range c.validateDockerJobs(r) {
		bad("docker_jobs: %w", err)
	}
	return errs
}

func checkDNS(server string) error {
	a, err := netip.ParseAddr(server)
	switch {
	case err != nil || a.Zone() != "" || a.IsUnspecified() || a.String() != server:
		return fmt.Errorf("dns %q is not an IP address", server)
	case a.IsLoopback():
		// Docker would ask it from the host.
		return fmt.Errorf("dns %s is a loopback address", server)
	}
	return nil
}

var (
	jobImageRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]*(/[a-z0-9][a-z0-9._-]*)*/?$`)
	capRE      = regexp.MustCompile(`^[A-Za-z_]+$`)
)

func (c *Component) validateDockerJobs(r *Release) (errs []error) {
	j := c.DockerJobs
	if j == nil {
		return nil
	}
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if c.DockerSocket {
		bad("a component has docker_socket or docker_jobs, not both")
	}
	if k, v, ok := strings.Cut(c.JobLabel, "="); !ok || k == "" || v == "" || strings.ContainsAny(c.JobLabel, " \n\x00") {
		bad("job_label must be KEY=VALUE")
	}
	if len(j.Images) == 0 {
		bad("no images")
	}
	for _, i := range j.Images {
		if !jobImageRE.MatchString(i) {
			bad("image %q is not a repository or a prefix of one", i)
		}
	}
	known := map[string]bool{"none": true}
	for _, n := range r.Networks {
		known[n.Name] = true
	}
	if len(j.Networks) == 0 {
		bad("no networks")
	}
	for _, n := range j.Networks {
		if !known[n] {
			bad("network %q is neither none nor a network of the release", n)
		}
	}
	for _, server := range j.DNS {
		if err := checkDNS(server); err != nil {
			bad("%w", err)
		}
	}
	return append(errs, c.validateJobsHost()...)
}

// validateJobsHost checks what of the host jobs may have.
func (c *Component) validateJobsHost() (errs []error) {
	j := c.DockerJobs
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	for _, b := range j.Binds {
		if !cleanAbs(b.Path) {
			bad("bind %q is not a clean absolute path", b.Path)
			continue
		}
		if !slices.ContainsFunc(c.Mounts, func(m Mount) bool {
			under := b.Path == m.Source || strings.HasPrefix(b.Path, m.Source+"/")
			return m.Type == "bind" && under && (!b.Writable || !m.ReadOnly)
		}) {
			bad("bind %s is not below a bind mount of the component that allows it", b.Path)
		}
		// Docker mounts the path itself as the component sees it when the
		// first job mounts it, so the component may not be able to change
		// what it is.
		if i := slices.IndexFunc(c.Mounts, func(m Mount) bool {
			return m.Type == "bind" && !m.ReadOnly && strings.HasPrefix(b.Path, strings.TrimSuffix(m.Source, "/")+"/")
		}); i >= 0 {
			bad("bind %s is below %s, which the component may change: it must be a bind mount of the component, or below a read-only one", b.Path, c.Mounts[i].Source)
		}
	}
	for _, d := range j.Devices {
		if !cleanAbs(d) || !strings.HasPrefix(d, "/dev/") {
			bad("device %q", d)
		}
	}
	if j.GPUs && !c.GPUs {
		bad("gpus without the component's gpus")
	}
	for _, name := range j.CapAdd {
		if !capRE.MatchString(name) || strings.EqualFold(name, "ALL") {
			bad("capability %q", name)
		}
	}
	if j.Seccomp != "" {
		var profile map[string]json.RawMessage
		if json.Unmarshal([]byte(j.Seccomp), &profile) != nil || profile == nil {
			bad("the seccomp profile is not a JSON object")
		}
	}
	if j.AppArmor && c.AppArmor == "" {
		bad("apparmor without the component's own profile")
	}
	for _, e := range j.Env {
		if name, _, ok := strings.Cut(e, "="); !ok || !strings.HasPrefix(name, "NVIDIA_") {
			bad("env %q is not NVIDIA_NAME=VALUE", e)
		}
	}
	if j.MinUID < 0 {
		bad("min_uid is negative")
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

func (v *Variable) validate(format int, name string) error {
	switch v.Type {
	case "string", "int", "bool", TypeExpr:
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
		if err := v.CheckAs(format, name, *v.Default); err != nil {
			return fmt.Errorf("default: %w", err)
		}
	}
	return nil
}

// Check reports whether value is allowed for this variable in a release of
// the first format.
func (v *Variable) Check(value string) error { return v.CheckAs(Format, "", value) }

// checkLayers checks a component's layer files: each is of FormatConf, has
// no template, and there is one for each layer and kind of variable that the
// component's profile or machine layers need.
func (c *Component) checkLayers(r *Release) (errs []error) {
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	type kind struct {
		layer  string
		reload bool
	}
	have := map[kind]bool{}
	for _, f := range c.Files {
		switch f.Layer {
		case "":
			continue
		case LayerDefaults, LayerProfile, LayerMachine:
		default:
			add("file %s: layer %q is not defaults, profile or machine", f.Path, f.Layer)
			continue
		}
		k := kind{f.Layer, f.Reload}
		switch {
		case r.Format != FormatConf:
			add("file %s: a layer needs format %d", f.Path, FormatConf)
		case f.Template != "" || f.Executable:
			add("file %s: a layer has no template and is not executable", f.Path)
		case f.Layer == LayerDefaults && f.Reload:
			add("file %s: the defaults change with the release, so their layer is not reloaded", f.Path)
		case have[k]:
			add("file %s: a second file for layer %s", f.Path, f.Layer)
		}
		have[k] = true
	}
	for _, layer := range []string{LayerProfile, LayerMachine} {
		if !have[kind{layer, false}] && !have[kind{layer, true}] {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(r.Variables)) {
			reload := r.Variables[name].Reload
			if !have[kind{layer, reload}] {
				add("variable %s (reload %t) has no file in the %s layer", name, reload, layer)
			}
		}
	}
	return errs
}

// checkVariables checks the declarations of the variables.
func (r *Release) checkVariables() (errs []error) {
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	folded := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(r.Variables)) {
		v := r.Variables[name]
		switch {
		case r.Format == Format && !nameRE.MatchString(name):
			add("variable name %q", name)
		case r.Format == FormatConf && !knobRE.MatchString(name):
			add("variable name %q is not an HTCondor configuration name", name)
		case r.Format == FormatConf && slices.Contains(reservedNames, strings.ToUpper(name)):
			add("variable name %s is the fleet repository's own, or HTCondor's", name)
		case r.Format == FormatConf && folded[strings.ToUpper(name)] != "":
			add("variables %s and %s differ only in case", folded[strings.ToUpper(name)], name)
		}
		folded[strings.ToUpper(name)] = name
		if (v.Type == TypeExpr || v.Reload) && r.Format != FormatConf {
			add("variable %s: type expr and reload need format %d", name, FormatConf)
		}
		if err := v.validate(r.Format, name); err != nil {
			add("variable %s: %w", name, err)
		}
	}
	return errs
}

// checkConf checks what HTCondor's configuration requires of a value: it may
// not end in \, and '$' may only begin $(MINUTE), $(HOUR) or, in an
// expression, $(name).
func (v *Variable) checkConf(name, value string) error {
	if strings.HasSuffix(strings.TrimRight(value, " \t"), `\`) {
		return errors.New(`a value may not end in \, which would continue it`)
	}
	rest := macroRE.ReplaceAllStringFunc(value, func(m string) string {
		ref := m[2 : len(m)-1]
		if strings.EqualFold(ref, "MINUTE") || strings.EqualFold(ref, "HOUR") || v.Type == TypeExpr && strings.EqualFold(ref, name) {
			return ""
		}
		return m
	})
	if strings.Contains(rest, "$") {
		return fmt.Errorf("%q: '$' may only begin $(MINUTE), $(HOUR) or, in an expression, $(%s)", value, name)
	}
	return nil
}

// checkExpr checks that value is a ClassAd expression without comments, with
// $(MINUTE) and $(HOUR) as numbers and a self-reference as (true), and that
// each macro in it is a whole primary: outside a string or quoted name, and
// touching no name, number, quote or other macro.
func checkExpr(name, value string) error {
	if err := checkMacros(value); err != nil {
		return err
	}
	if strings.TrimSpace(value) == "" {
		return errors.New("an expression may not be empty")
	}
	if _, err := parser.ParseExpr(expand(name, value, "true")); err != nil {
		return fmt.Errorf("%q is not a ClassAd expression: %w", value, err)
	}
	return nil
}

// checkMacros checks where the macros of an expression stand, and that it
// holds no comment.
func checkMacros(value string) error {
	var quote byte
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case quote != 0 && c == '\\' && i+1 < len(value) && value[i+1] == '$',
			quote != 0 && c == '$':
			return fmt.Errorf("%q: a macro may not be inside a string or a quoted name", value)
		case quote != 0 && c == '\\':
			i++
		case quote != 0 && c == quote:
			quote = 0
		case quote != 0:
		case c == '"' || c == '\'':
			quote = c
		case c == '/' && i+1 < len(value) && (value[i+1] == '/' || value[i+1] == '*'):
			return fmt.Errorf("%q: an expression may not hold a comment", value)
		case c == '$':
			loc := macroRE.FindStringIndex(value[i:])
			if loc == nil || loc[0] != 0 {
				continue
			}
			end := i + loc[1]
			if i > 0 && strings.IndexByte(gluesBefore, value[i-1]) >= 0 || end < len(value) && strings.IndexByte(gluesAfter, value[end]) >= 0 {
				return fmt.Errorf("%q: %s must stand apart from names, numbers, quotes and other macros", value, value[i:end])
			}
			i = end - 1
		}
	}
	return nil
}

// A macro may not follow or precede these, which would join it to the token
// next to it.
const (
	nameChars   = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_."
	gluesBefore = nameChars + `"')]$`
	gluesAfter  = nameChars + `"'([$`
)

// expand is value with $(MINUTE) and $(HOUR) as numbers and each reference
// to name as (prior), as HTCondor reads value assigned to name after prior.
func expand(name, value, prior string) string {
	return macroRE.ReplaceAllStringFunc(value, func(m string) string {
		switch ref := m[2 : len(m)-1]; {
		case strings.EqualFold(ref, "MINUTE"):
			return "60"
		case strings.EqualFold(ref, "HOUR"):
			return "3600"
		case strings.EqualFold(ref, name):
			return "(" + prior + ")"
		}
		return m
	})
}

// selfRefs counts the references of value to name.
func selfRefs(name, value string) (n int) {
	for _, m := range macroRE.FindAllStringSubmatch(value, -1) {
		if strings.EqualFold(m[1], name) {
			n++
		}
	}
	return n
}

// maxComposed bounds an expression as HTCondor reads it from the layers.
const maxComposed = 64 << 10

// checkComposed checks an expression variable as HTCondor reads it from the
// layers in order, defaults, profile and machine: each reference to itself is
// the value of the layers below, in parentheses, and true below the lowest.
func (r *Release) checkComposed(l Layers) (errs []error) {
	for _, name := range slices.Sorted(maps.Keys(r.Variables)) {
		v := r.Variables[name]
		if v.Type != TypeExpr {
			continue
		}
		var values []string
		if v.Default != nil {
			values = append(values, *v.Default)
		}
		for _, layer := range []map[string]string{l.Profile, l.Machine} {
			if value, ok := layer[name]; ok {
				values = append(values, value)
			}
		}
		composed := "true"
		for _, value := range values {
			if len(value)+selfRefs(name, value)*(len(composed)+2) > maxComposed {
				errs = append(errs, fmt.Errorf("variable %s: its layers come to more than %d bytes", name, maxComposed))
				composed = ""
				break
			}
			composed = expand(name, value, composed)
		}
		if composed == "" {
			continue
		}
		if _, err := parser.ParseExpr(composed); err != nil {
			errs = append(errs, fmt.Errorf("variable %s: its layers come to %q, which is not a ClassAd expression: %w", name, composed, err))
		}
	}
	return errs
}

// written is values as a layer writes them: each reference of a value to its
// own variable in parentheses.
func written(values map[string]string) map[string]string {
	out := make(map[string]string, len(values))
	for name, value := range values {
		out[name] = macroRE.ReplaceAllStringFunc(value, func(m string) string {
			if strings.EqualFold(m[2:len(m)-1], name) {
				return "(" + m + ")"
			}
			return m
		})
	}
	return out
}

// macroRE finds HTCondor's macros and $ functions.
var macroRE = regexp.MustCompile(`\$\(([A-Za-z_][A-Za-z0-9_]*)\)`)

// CheckAs reports whether value is allowed for the variable name in a release
// of the format. In FormatConf a value is written into HTCondor's
// configuration: it may not end in \, and '$' may only begin $(MINUTE),
// $(HOUR) or, in an expression, $(name).
func (v *Variable) CheckAs(format int, name, value string) error {
	for _, c := range value {
		if c < ' ' || c == 0x7f || c == 0x85 || c == 0x2028 || c == 0x2029 {
			return errors.New("control characters and line breaks are not allowed")
		}
	}
	if format == FormatConf {
		if err := v.checkConf(name, value); err != nil {
			return err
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
	case TypeExpr:
		if format != FormatConf {
			return fmt.Errorf("type %q", v.Type)
		}
		return checkExpr(name, value)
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
// error, as is a missing required one. In FormatConf, values are taken as
// the profile's; see RenderLayers.
func (r *Release) Render(values map[string]string) (*Release, error) {
	return r.RenderLayers(Layers{Profile: values})
}

// RenderLayers is Render with the values by where they come from. A
// template is filled with the value in effect: the machine's, or else the
// profile's, or else the default. In FormatConf the layers are written as
// well.
func (r *Release) RenderLayers(l Layers) (*Release, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	var errs []error
	full := map[string]string{}
	for _, layer := range []map[string]string{l.Profile, l.Machine} {
		for _, name := range slices.Sorted(maps.Keys(layer)) {
			v, ok := r.Variables[name]
			if !ok {
				errs = append(errs, fmt.Errorf("value for undeclared variable %q", name))
				continue
			}
			if err := v.CheckAs(r.Format, name, layer[name]); err != nil {
				errs = append(errs, fmt.Errorf("variable %s: %w", name, err))
			}
			full[name] = layer[name]
		}
	}
	for _, name := range slices.Sorted(maps.Keys(r.Variables)) {
		if _, ok := full[name]; ok {
			continue
		}
		v := r.Variables[name]
		if v.Default == nil {
			errs = append(errs, fmt.Errorf("variable %s has no value", name))
			continue
		}
		full[name] = *v.Default
	}
	if r.Format == Format && len(l.Machine) > 0 {
		errs = append(errs, fmt.Errorf("format %d has no layers; its values are one map", Format))
	}
	if r.Format == FormatConf && len(errs) == 0 {
		errs = r.checkComposed(l)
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
			f := &c.Files[j]
			switch f.Layer {
			case LayerDefaults:
				defaults := map[string]string{}
				for name, v := range r.Variables {
					if v.Default != nil {
						defaults[name] = *v.Default
					}
				}
				f.Template = layerText("the release's defaults", written(defaults))
			case LayerProfile:
				f.Template = layerText("the values of the machine's profile", written(r.reloading(l.Profile, f.Reload)))
			case LayerMachine:
				f.Template = layerText("the machine's own values", written(r.reloading(l.Machine, f.Reload)))
			default:
				f.Template = fill(f.Template)
			}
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

// reloading are the values of the variables whose Reload is reload.
func (r *Release) reloading(values map[string]string, reload bool) map[string]string {
	out := map[string]string{}
	for name, v := range values {
		if r.Variables[name].Reload == reload {
			out[name] = v
		}
	}
	return out
}

// layerText writes values as HTCondor configuration, in the order of their
// names.
func layerText(what string, values map[string]string) string {
	var b strings.Builder
	b.WriteString("# Written by htc-zygote: " + what + ".\n")
	names := slices.SortedFunc(maps.Keys(values), func(a, b string) int { return strings.Compare(strings.ToUpper(a), strings.ToUpper(b)) })
	for _, name := range names {
		b.WriteString(name + " = " + values[name] + "\n")
	}
	return b.String()
}
