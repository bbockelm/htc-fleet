package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bbockelm/htc-fleet/release"
)

// Policy is what the administrator lets a release do. What it does not mention
// is not allowed.
type Policy struct {
	// Images lists repositories, such as "ghcr.io/org/name". An entry that ends
	// in "/" allows everything below it.
	Images []string `json:"images"`
	// DockerSocket lets a component control Docker, which is root on the host:
	// a component that has it could go around everything else here.
	DockerSocket    bool `json:"docker_socket,omitempty"`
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
	Isolation IsolationPolicy `json:"isolation,omitzero"`
}

// Bind is a host path that containers may see, with everything below it.
type Bind struct {
	Path     string `json:"path"`
	Writable bool   `json:"writable,omitempty"`
}

func (p *Policy) validate() error {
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
	return p.Isolation.validate()
}

// builtinDrivers are Docker's own. All but "bridge" join the host's networks.
var builtinDrivers = []string{"bridge", "host", "ipvlan", "macvlan", "null", "none", "overlay"}

// check reports everything in a rendered release that the policy does not allow.
func (p *Policy) check(r *release.Release) error {
	var errs []error
	for _, n := range r.Networks {
		provided := n.After != "" && !slices.Contains(builtinDrivers, n.Driver)
		if n.Driver != "bridge" && !provided && !slices.Contains(p.NetworkDrivers, n.Driver) {
			errs = append(errs, fmt.Errorf("network %s: driver %s is not allowed", n.Name, n.Driver))
		}
	}
	for i := range r.Components {
		c := &r.Components[i]
		for _, err := range p.checkComponent(c) {
			errs = append(errs, fmt.Errorf("%s: %w", c.Name, err))
		}
	}
	errs = append(errs, p.Isolation.check(r)...)
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("this machine's settings do not allow it: %w", errors.Join(errs...))
}

func (p *Policy) checkComponent(c *release.Component) (errs []error) {
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if repo := repository(c.Image); !p.allowsImage(repo) {
		bad("image %s is not allowed", repo)
	}
	for _, f := range []struct {
		wanted, allowed bool
		what            string
	}{
		{c.DockerSocket, p.DockerSocket, "control of Docker"},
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
	if c.JobLabel != "" && !c.DockerSocket {
		bad("job_label without docker_socket")
	}
	if strings.HasPrefix(c.JobLabel, labelPrefix) {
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
		if err := p.checkBind(m); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func (p *Policy) checkBind(m release.Mount) error {
	if !p.allowsBind(m) {
		how := "writing to"
		if m.ReadOnly {
			how = "reading"
		}
		return fmt.Errorf("%s %s is not allowed", how, m.Source)
	}
	return checkBindSource(m)
}

// allowsBind reports whether the policy lists the source, for writing if the
// mount is writable.
func (p *Policy) allowsBind(m release.Mount) bool {
	return slices.ContainsFunc(p.Binds, func(b Bind) bool {
		under := m.Source == b.Path || b.Path == "/" || strings.HasPrefix(m.Source, b.Path+"/")
		return under && (b.Writable || m.ReadOnly)
	})
}

// checkBindSource makes sure that the path means what it says, now and later.
// A missing source is left to the moment the container is made.
func checkBindSource(m release.Mount) error {
	err := checkOwnedByRoot(m.Source, false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s cannot be shared with a container: %w", m.Source, err)
	}
	return nil
}

func (p *Policy) allowsImage(repo string) bool {
	return slices.ContainsFunc(p.Images, func(a string) bool {
		if strings.HasSuffix(a, "/") {
			return strings.HasPrefix(repo, strings.TrimSuffix(repository(a+"x"), "x"))
		}
		return repo == repository(a)
	})
}

// repository spells out the repository of an image reference, without tag or
// digest: "busybox@sha256:..." is "docker.io/library/busybox".
func repository(ref string) string {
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

// pinned is the reference Docker knows the image by: no tag, since Docker does
// not keep one beside a digest.
func pinned(ref string) string {
	name, digest, _ := strings.Cut(ref, "@")
	if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
		name = name[:colon]
	}
	return name + "@" + digest
}

func capability(name string) string {
	return strings.TrimPrefix(strings.ToUpper(name), "CAP_")
}
