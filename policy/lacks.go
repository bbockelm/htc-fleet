package policy

import (
	"slices"
	"strings"

	"github.com/bbockelm/htc-fleet/release"
)

// Lacks lists what base allows and p does not, a setting at a time, such as
// "binds /run/htc-ep (writable), /var/lib/htc-ep (writable)". It is empty if p
// allows all that base does.
func (p *Policy) Lacks(base *Policy) []string {
	var out []string
	add := func(name string, items []string) {
		if len(items) > 0 {
			out = append(out, name+" "+strings.Join(items, ", "))
		}
	}
	var images []string
	for _, i := range base.Images {
		if !p.coversImage(i) {
			images = append(images, i)
		}
	}
	add("images", images)
	for _, f := range []struct {
		base, has bool
		name      string
	}{
		{base.DockerSocket, p.DockerSocket, "docker_socket"},
		{base.DockerJobs, p.DockerJobs, "docker_jobs"},
		{base.HostPID, p.HostPID, "host_pid"},
		{base.HostNetwork, p.HostNetwork, "host_network"},
		{base.GPUs, p.GPUs, "gpus"},
		{base.WritableCgroups, p.WritableCgroups, "writable_cgroups"},
		{base.CustomProfiles, p.CustomProfiles, "custom_profiles"},
	} {
		if f.base && !f.has {
			out = append(out, f.name)
		}
	}
	add("capabilities", missing(base.Capabilities, func(c string) bool {
		return slices.ContainsFunc(p.Capabilities, func(a string) bool { return capability(a) == capability(c) })
	}))
	add("devices", missing(base.Devices, func(d string) bool { return slices.Contains(p.Devices, d) }))
	var binds []string
	for _, b := range base.Binds {
		if !p.AllowsBind(release.Mount{Type: "bind", Source: b.Path, ReadOnly: !b.Writable}) {
			text := b.Path
			if b.Writable {
				text += " (writable)"
			}
			binds = append(binds, text)
		}
	}
	add("binds", binds)
	add("network_drivers", missing(base.NetworkDrivers, func(d string) bool { return slices.Contains(p.NetworkDrivers, d) }))
	if p.Isolation.Required && !base.Isolation.Required {
		out = append(out, "isolation without required")
	}
	add("isolation.open_nets", missing(base.Isolation.OpenNets, func(n string) bool { return slices.Contains(p.Isolation.OpenNets, n) }))
	add("programs", missing(base.Programs, func(n string) bool { return slices.Contains(p.Programs, n) }))
	add("config_dirs", missing(base.ConfigDirs, func(n string) bool { return slices.Contains(p.ConfigDirs, n) }))
	add("environment", missing(base.Environment, func(n string) bool { return slices.Contains(p.Environment, n) }))
	add("users", missing(base.Users, func(n string) bool { return slices.Contains(p.Users, n) }))
	add("condor_settings", missing(base.CondorSettings, func(n string) bool { return containsFold(p.CondorSettings, n) }))
	add("condor_expressions", missing(base.CondorExpressions, func(n string) bool { return containsFold(p.CondorExpressions, n) }))
	return out
}

// containsFold reports whether list holds name, in any case.
func containsFold(list []string, name string) bool {
	return slices.ContainsFunc(list, func(a string) bool { return strings.EqualFold(a, name) })
}

// missing are the items for which has is false.
func missing(items []string, has func(string) bool) []string {
	var out []string
	for _, i := range items {
		if !has(i) {
			out = append(out, i)
		}
	}
	return out
}

// coversImage reports whether the policy allows all that an entry of Images
// allows.
func (p *Policy) coversImage(entry string) bool {
	if !strings.HasSuffix(entry, "/") {
		return p.AllowsImage(Repository(entry))
	}
	want := strings.TrimSuffix(Repository(entry+"x"), "x")
	return slices.ContainsFunc(p.Images, func(a string) bool {
		return strings.HasSuffix(a, "/") && strings.HasPrefix(want, strings.TrimSuffix(Repository(a+"x"), "x"))
	})
}
