// Package policy is what a machine's administrator lets a release do, in the
// "allow" setting of htc-zygote. The host checks every release against it, and
// the service checks a release against what a host reports before assigning
// it.
package policy

import (
	"bytes"
	_ "embed" // for the default
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/htcondor/htc-fleet/release"
)

// Policy is what the administrator lets a release do. What it does not mention
// is not allowed.
type Policy struct {
	// Images lists repositories, such as "ghcr.io/org/name". An entry that ends
	// in "/" allows everything below it.
	Images []string `json:"images"`
	// DockerSocket lets a component control Docker, which is root on the host:
	// a component that has it could go around everything else here.
	DockerSocket bool `json:"docker_socket,omitempty"`
	// DockerJobs lets a component make containers for its jobs through a
	// socket of its own, within what the rest of the policy allows: the
	// jobs' devices, capabilities, binds, GPUs and profiles count as the
	// component's.
	DockerJobs      bool `json:"docker_jobs,omitempty"`
	HostPID         bool `json:"host_pid,omitempty"`
	HostNetwork     bool `json:"host_network,omitempty"`
	GPUs            bool `json:"gpus,omitempty"`
	WritableCgroups bool `json:"writable_cgroups,omitempty"`
	// CustomProfiles allows seccomp and AppArmor profiles other than Docker's.
	CustomProfiles bool     `json:"custom_profiles,omitempty"`
	Capabilities   []string `json:"capabilities,omitempty"`
	Devices        []string `json:"devices,omitempty"`
	Binds          []Bind   `json:"binds,omitempty"`
	// NetworkDrivers lists drivers besides "bridge" and those that a component
	// of the release provides.
	NetworkDrivers []string `json:"network_drivers,omitempty"`
	// Isolation is what a release must do about isolated networks.
	Isolation Isolation `json:"isolation,omitzero"`
	// Programs are the programs of the host that a process may run, or run
	// as its reload, drain or idle command, spelled exactly but for /etc,
	// /tmp and /var, which are as good as /private/etc, /private/tmp and
	// /private/var.
	Programs []string `json:"programs,omitempty"`
	// ConfigDirs are the directories of the host that a process may own
	// whole: its config_dir, and the directory of its token_file.
	ConfigDirs []string `json:"config_dirs,omitempty"`
	// Environment names the variables of the environment that a process may
	// set. Some, such as PATH and those that start with DYLD_, it may never
	// set.
	Environment []string `json:"environment,omitempty"`
	// Users are the accounts, besides root, that a process may run as.
	Users []string `json:"users,omitempty"`
	// CondorSettings are the names of HTCondor's configuration that a
	// process's files may set, in any case. A process's files hold nothing
	// but such settings, comments and blank lines.
	CondorSettings []string `json:"condor_settings,omitempty"`
	// CondorExpressions are more such names, whose values HTCondor's
	// configuration puts in parentheses within an expression. Each value
	// must be one ClassAd expression that stays one there, with no $.
	CondorExpressions []string `json:"condor_expressions,omitempty"`
}

// Bind is a host path that containers may see, with everything below it.
type Bind struct {
	Path     string `json:"path"`
	Writable bool   `json:"writable,omitempty"`
}

//go:embed default.json
var defaultPolicy []byte

// Default is what a machine allows whose settings do not say.
func Default() (*Policy, error) {
	var p Policy
	dec := json.NewDecoder(bytes.NewReader(defaultPolicy))
	dec.DisallowUnknownFields()
	return &p, dec.Decode(&p)
}

// ReservedLabelPrefix starts the labels that htc-zygote puts on what it
// makes. A component's job_label may not start with it.
const ReservedLabelPrefix = "org.htcondor.zygote"

// Validate checks what the policy says.
func (p *Policy) Validate() error {
	for _, i := range p.Images {
		if repo, _ := strings.CutSuffix(i, "/"); repo == "" || strings.ContainsAny(repo, "@*? ") {
			return fmt.Errorf("allow.images has %q, which is not a repository", i)
		}
	}
	for _, b := range p.Binds {
		if !filepath.IsAbs(b.Path) || filepath.Clean(b.Path) != b.Path {
			return fmt.Errorf("allow.binds has %q, which is not a clean absolute path", b.Path)
		}
	}
	if err := p.validateProcesses(); err != nil {
		return err
	}
	return p.Isolation.validate()
}

// builtinDrivers are Docker's own. All but "bridge" join the host's networks.
var builtinDrivers = []string{"bridge", "host", "ipvlan", "macvlan", "null", "none", "overlay"}

// Check reports everything in a rendered release that the policy does not
// allow. source, if not nil, checks the source of each bind mount that the
// policy allows.
func (p *Policy) Check(r *release.Release, source func(release.Mount) error) error {
	errs := p.Refusals(r, source)
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("this machine's settings do not allow it: %w", errors.Join(errs...))
}

// Refusals lists what Check reports, one thing at a time.
func (p *Policy) Refusals(r *release.Release, source func(release.Mount) error) []error {
	var errs []error
	for _, n := range r.Networks {
		provided := n.After != "" && !slices.Contains(builtinDrivers, n.Driver)
		if n.Driver != "bridge" && !provided && !slices.Contains(p.NetworkDrivers, n.Driver) {
			errs = append(errs, fmt.Errorf("network %s: driver %s is not allowed", n.Name, n.Driver))
		}
	}
	for i := range r.Components {
		c := &r.Components[i]
		for _, err := range p.checkComponent(c, source) {
			errs = append(errs, fmt.Errorf("%s: %w", c.Name, err))
		}
	}
	return append(errs, p.Isolation.check(r)...)
}

func (p *Policy) checkComponent(c *release.Component, source func(release.Mount) error) (errs []error) {
	if c.IsProcess() {
		return p.checkProcess(c)
	}
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if repo := Repository(c.Image); !p.AllowsImage(repo) {
		bad("image %s is not allowed", repo)
	}
	for _, f := range []struct {
		wanted, allowed bool
		what            string
	}{
		{c.DockerSocket, p.DockerSocket, "control of Docker"},
		{c.DockerJobs != nil, p.DockerJobs, "containers for jobs"},
		{c.HostPID, p.HostPID, "seeing the machine's processes"},
		{c.Network == "host", p.HostNetwork, "the machine's own network"},
		{c.GPUs, p.GPUs, "the GPU"},
		{c.WritableCgroup, p.WritableCgroups, "writable cgroups"},
		{c.Seccomp != "", p.CustomProfiles, "its own seccomp profile"},
		{c.AppArmor != "", p.CustomProfiles, "its own AppArmor profile"},
	} {
		if f.wanted && !f.allowed {
			bad("%s is not allowed", f.what)
		}
	}
	// Docker would take a word such as "unconfined" here, or a file name.
	if c.Seccomp != "" {
		var profile map[string]json.RawMessage
		if json.Unmarshal([]byte(c.Seccomp), &profile) != nil || profile == nil {
			bad("the seccomp profile is not a JSON object")
		}
	}
	// The label is a licence to kill containers, so it must be for containers
	// that the component can make.
	if c.JobLabel != "" && !c.DockerSocket && c.DockerJobs == nil {
		bad("job_label without docker_socket or docker_jobs")
	}
	errs = append(errs, p.checkJobs(c.DockerJobs)...)
	if strings.HasPrefix(c.JobLabel, ReservedLabelPrefix) {
		bad("job_label %s is reserved", c.JobLabel)
	}
	for _, name := range c.CapAdd {
		if !slices.ContainsFunc(p.Capabilities, func(a string) bool { return capability(a) == capability(name) }) {
			bad("capability %s is not allowed", name)
		}
	}
	for _, d := range c.Devices {
		if !slices.Contains(p.Devices, d) {
			bad("device %s is not allowed", d)
		}
	}
	for _, m := range c.Mounts {
		if m.Type != "bind" {
			continue
		}
		if err := p.CheckBind(m, source); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// checkJobs reports what the policy does not allow of what jobs may have.
func (p *Policy) checkJobs(j *release.DockerJobs) (errs []error) {
	if j == nil {
		return nil
	}
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf("jobs: "+format, args...)) }
	if j.GPUs && !p.GPUs {
		bad("the GPU is not allowed")
	}
	if (j.Seccomp != "" || j.AppArmor) && !p.CustomProfiles {
		bad("profiles other than Docker's are not allowed")
	}
	for _, name := range j.CapAdd {
		if !slices.ContainsFunc(p.Capabilities, func(a string) bool { return capability(a) == capability(name) }) {
			bad("capability %s is not allowed", name)
		}
	}
	for _, d := range j.Devices {
		if !slices.Contains(p.Devices, d) {
			bad("device %s is not allowed", d)
		}
	}
	for _, b := range j.Binds {
		if m := (release.Mount{Type: "bind", Source: b.Path, ReadOnly: !b.Writable}); !p.AllowsBind(m) {
			how := "writing to"
			if m.ReadOnly {
				how = "reading"
			}
			bad("%s %s is not allowed", how, b.Path)
		}
	}
	return errs
}

// CheckBind reports whether the policy allows a bind mount, and then what
// source, if not nil, says about it.
func (p *Policy) CheckBind(m release.Mount, source func(release.Mount) error) error {
	if !p.AllowsBind(m) {
		how := "writing to"
		if m.ReadOnly {
			how = "reading"
		}
		return fmt.Errorf("%s %s is not allowed", how, m.Source)
	}
	if source == nil {
		return nil
	}
	return source(m)
}

// AllowsBind reports whether the policy lists the source, for writing if the
// mount is writable.
func (p *Policy) AllowsBind(m release.Mount) bool {
	return slices.ContainsFunc(p.Binds, func(b Bind) bool {
		under := m.Source == b.Path || b.Path == "/" || strings.HasPrefix(m.Source, b.Path+"/")
		return under && (b.Writable || m.ReadOnly)
	})
}

// AllowsImage reports whether the policy allows a repository, as Repository
// spells it.
func (p *Policy) AllowsImage(repo string) bool {
	return slices.ContainsFunc(p.Images, func(a string) bool {
		if strings.HasSuffix(a, "/") {
			return strings.HasPrefix(repo, strings.TrimSuffix(Repository(a+"x"), "x"))
		}
		return repo == Repository(a)
	})
}

// Repository spells out the repository of an image reference, without tag or
// digest: "busybox@sha256:..." is "docker.io/library/busybox".
func Repository(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if colon := strings.LastIndex(ref, ":"); colon > strings.LastIndex(ref, "/") {
		ref = ref[:colon]
	}
	first, rest, ok := strings.Cut(ref, "/")
	switch {
	case !ok:
		return "docker.io/library/" + ref
	case !strings.ContainsAny(first, ".:") && first != "localhost":
		return "docker.io/" + ref
	case first == "index.docker.io" || first == "docker.io":
		if !strings.Contains(rest, "/") {
			rest = "library/" + rest
		}
		return "docker.io/" + rest
	}
	return ref
}

func capability(name string) string {
	return strings.TrimPrefix(strings.ToUpper(name), "CAP_")
}
