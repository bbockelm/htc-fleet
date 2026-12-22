package policy

import (
	"bytes"
	"encoding/json"
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/release"
)

func image(name string) string {
	return "reg.test/" + name + "@sha256:" + strings.Repeat("0", 64)
}

func TestRepository(t *testing.T) {
	for ref, want := range map[string]string{
		"busybox@sha256:00":                  "docker.io/library/busybox",
		"busybox:1@sha256:00":                "docker.io/library/busybox",
		"htcondor/execute":                   "docker.io/htcondor/execute",
		"docker.io/busybox":                  "docker.io/library/busybox",
		"index.docker.io/htcondor/execute:1": "docker.io/htcondor/execute",
		"localhost/a":                        "localhost/a",
		"localhost:5000/a:2@sha256:00":       "localhost:5000/a",
		"ghcr.io/a/b":                        "ghcr.io/a/b",
	} {
		if got := Repository(ref); got != want {
			t.Errorf("%s: got %s, want %s", ref, got, want)
		}
	}
}

func TestAllowedImages(t *testing.T) {
	p := Policy{Images: []string{"ghcr.io/org/one", "ghcr.io/team/", "htcondor/"}}
	for repo, want := range map[string]bool{
		"ghcr.io/org/one": true, "ghcr.io/org/one2": false, "ghcr.io/org/one/two": false,
		"ghcr.io/team/x": true, "ghcr.io/team/x/y": true, "ghcr.io/teammate/x": false,
		"htcondor/execute": true, "evil.io/htcondor/execute": false,
	} {
		if got := p.AllowsImage(Repository(repo + "@sha256:00")); got != want {
			t.Errorf("%s: %t", repo, got)
		}
	}
}

func TestPolicyOnComponents(t *testing.T) {
	p := Policy{
		Images: []string{"reg.test/"}, CustomProfiles: true, Capabilities: []string{"CAP_NET_ADMIN"},
		Devices: []string{"/dev/fuse"}, Binds: []Bind{{Path: "/usr"}, {Path: "/htc-test", Writable: true}},
	}
	for name, c := range map[string]struct {
		change func(*release.Component)
		reason string // empty if it is allowed
	}{
		"nothing":            {func(*release.Component) {}, ""},
		"capability":         {func(c *release.Component) { c.CapAdd = []string{"net_admin"} }, ""},
		"another capability": {func(c *release.Component) { c.CapAdd = []string{"SYS_ADMIN"} }, "capability SYS_ADMIN"},
		"every capability":   {func(c *release.Component) { c.CapAdd = []string{"ALL"} }, "capability ALL"},
		"device":             {func(c *release.Component) { c.Devices = []string{"/dev/fuse"} }, ""},
		"device elsewhere":   {func(c *release.Component) { c.Devices = []string{"/dev/sda:/dev/fuse"} }, "device"},
		"docker socket":      {func(c *release.Component) { c.DockerSocket = true }, "control of Docker"},
		"host network":       {func(c *release.Component) { c.Network = "host" }, "own network"},
		"gpus":               {func(c *release.Component) { c.GPUs = true }, "the GPU"},
		"cgroups":            {func(c *release.Component) { c.WritableCgroup = true }, "cgroups"},
		"seccomp":            {func(c *release.Component) { c.Seccomp = `{"defaultAction":"SCMP_ACT_ERRNO"}` }, ""},
		"no seccomp":         {func(c *release.Component) { c.Seccomp = "unconfined" }, "not a JSON object"},
		"null seccomp":       {func(c *release.Component) { c.Seccomp = "null" }, "not a JSON object"},
		"job label alone":    {func(c *release.Component) { c.JobLabel = "com.docker.compose.project" }, "job_label without"},
		"read below": {func(c *release.Component) {
			c.Mounts = []release.Mount{{Type: "bind", Source: "/usr/bin", Target: "/x", ReadOnly: true}}
		}, ""},
		"write below": {func(c *release.Component) {
			c.Mounts = []release.Mount{{Type: "bind", Source: "/usr/bin", Target: "/x"}}
		}, "writing to"},
		"write allowed": {func(c *release.Component) {
			c.Mounts = []release.Mount{{Type: "bind", Source: "/htc-test/new", Target: "/x"}}
		}, ""},
		"beside": {func(c *release.Component) {
			c.Mounts = []release.Mount{{Type: "bind", Source: "/usrlocal", Target: "/x", ReadOnly: true}}
		}, "reading /usrlocal"},
	} {
		comp := release.Component{Name: "c", Image: image("x"), Network: "bridge"}
		c.change(&comp)
		err := p.Check(&release.Release{Components: []release.Component{comp}}, nil)
		if (err == nil) != (c.reason == "") || err != nil && !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// What a component's jobs may have counts as the component's.
	p.DockerJobs = true
	for name, c := range map[string]struct {
		change func(*release.DockerJobs)
		reason string
	}{
		"nothing":          {func(*release.DockerJobs) {}, ""},
		"device":           {func(j *release.DockerJobs) { j.Devices = []string{"/dev/fuse"} }, ""},
		"another device":   {func(j *release.DockerJobs) { j.Devices = []string{"/dev/kvm"} }, "jobs: device /dev/kvm"},
		"capability":       {func(j *release.DockerJobs) { j.CapAdd = []string{"NET_ADMIN"} }, ""},
		"other capability": {func(j *release.DockerJobs) { j.CapAdd = []string{"SYS_ADMIN"} }, "jobs: capability SYS_ADMIN"},
		"gpus":             {func(j *release.DockerJobs) { j.GPUs = true }, "jobs: the GPU"},
		"read":             {func(j *release.DockerJobs) { j.Binds = []release.JobBind{{Path: "/usr/share"}} }, ""},
		"write":            {func(j *release.DockerJobs) { j.Binds = []release.JobBind{{Path: "/usr/share", Writable: true}} }, "jobs: writing to /usr/share"},
		"elsewhere":        {func(j *release.DockerJobs) { j.Binds = []release.JobBind{{Path: "/etc"}} }, "jobs: reading /etc"},
	} {
		comp := release.Component{Name: "c", Image: image("x"), Network: "bridge", JobLabel: "j=1", DockerJobs: &release.DockerJobs{}}
		c.change(comp.DockerJobs)
		err := p.Check(&release.Release{Components: []release.Component{comp}}, nil)
		if (err == nil) != (c.reason == "") || err != nil && !strings.Contains(err.Error(), c.reason) {
			t.Errorf("jobs, %s: %v", name, err)
		}
	}
	p.DockerJobs = false
	comp := release.Component{Name: "c", Image: image("ep"), Network: "bridge", JobLabel: "j=1", DockerJobs: &release.DockerJobs{}}
	if err := p.Check(&release.Release{Components: []release.Component{comp}}, nil); err == nil || !strings.Contains(err.Error(), "containers for jobs") {
		t.Errorf("docker_jobs where it is not allowed: %v", err)
	}
	for driver, ok := range map[string]bool{"bridge": true, "macvlan": false, "host": false, "htc": true} {
		n := release.Network{Name: "n", Driver: driver, After: "c"}
		if err := p.Check(&release.Release{Networks: []release.Network{n}}, nil); (err == nil) != ok {
			t.Errorf("driver %s: %v", driver, err)
		}
	}
	if err := p.Check(&release.Release{Networks: []release.Network{{Name: "n", Driver: "htc"}}}, nil); err == nil {
		t.Error("took a driver that nobody provides")
	}
}

// zoned is a rendered release with one isolated network and a component on it.
func zoned(nets ...string) *release.Release {
	reach := []release.Reach{{Resolvers: true}, {Host: "cm.test", Ports: []string{"9618/tcp"}}}
	for _, n := range nets {
		reach = append(reach, release.Reach{Nets: n})
	}
	return &release.Release{
		Networks: []release.Network{
			{Name: "ep", Driver: "bridge", Options: map[string]string{"com.docker.network.bridge.name": "htc-ep0"}},
		},
		Components: []release.Component{{Name: "c", Image: image("x"), Network: "ep"}},
		Isolation:  &release.Isolation{Zones: []release.Zone{{Name: "ep", Network: "ep", Reach: reach}}},
	}
}

func TestIsolation(t *testing.T) {
	open := []string{"10.1.2.0/24", "192.168.0.0/16", "fd00:1::/64"}
	for name, c := range map[string]struct {
		policy Isolation
		change func(*release.Release)
		reason string // empty if it is allowed
	}{
		"not required, none":     {Isolation{}, func(r *release.Release) { r.Isolation = nil }, ""},
		"not required, zoned":    {Isolation{}, func(*release.Release) {}, ""},
		"not required, unzoned":  {Isolation{}, func(r *release.Release) { r.Isolation.Zones = nil }, ""},
		"not required, bridge":   {Isolation{}, func(r *release.Release) { r.Components[0].Network = "bridge" }, ""},
		"required, zoned":        {Isolation{Required: true}, func(*release.Release) {}, ""},
		"required, empty nets":   {Isolation{Required: true}, func(r *release.Release) { *r = *zoned("") }, ""},
		"required, none":         {Isolation{Required: true}, func(r *release.Release) { r.Isolation = nil }, "has no isolation"},
		"required, unzoned":      {Isolation{Required: true}, func(r *release.Release) { r.Isolation.Zones = nil }, "network ep is in no isolation zone"},
		"required, bridge":       {Isolation{Required: true}, func(r *release.Release) { r.Components[0].Network = "bridge" }, "c: Docker's bridge network"},
		"required, host network": {Isolation{Required: true}, func(r *release.Release) { r.Components[0].Network = "host" }, "c: the machine's own network"},
		"required, none network": {Isolation{Required: true}, func(r *release.Release) { r.Components[0].Network = "none" }, ""},
		"required, unzoned bridge": {Isolation{Required: true}, func(r *release.Release) {
			r.Networks = append(r.Networks, release.Network{Name: "jobs", Driver: "bridge"})
		}, "network jobs is in no isolation zone"},
		"required, provided driver": {Isolation{Required: true}, func(r *release.Release) {
			r.Networks = append(r.Networks, release.Network{Name: "vpn", Driver: "htc", After: "c"})
		}, "network vpn is in no isolation zone"},
		"required, macvlan": {Isolation{Required: true}, func(r *release.Release) {
			r.Networks = append(r.Networks, release.Network{Name: "lan", Driver: "macvlan"})
		}, "network lan is in no isolation zone"},
		"nets, nothing open":  {Isolation{}, func(r *release.Release) { *r = *zoned("10.1.2.0/24") }, "opening 10.1.2.0/24 is not allowed"},
		"nets inside":         {Isolation{OpenNets: open}, func(r *release.Release) { *r = *zoned("10.1.2.0/25,192.168.4.4,10.1.2.0/24") }, ""},
		"nets wider":          {Isolation{OpenNets: open}, func(r *release.Release) { *r = *zoned("10.1.0.0/16") }, "opening 10.1.0.0/16"},
		"nets beside":         {Isolation{OpenNets: open}, func(r *release.Release) { *r = *zoned("10.1.3.0/24") }, "opening 10.1.3.0/24"},
		"nets one of two":     {Isolation{OpenNets: open}, func(r *release.Release) { *r = *zoned("192.168.1.0/24", "172.16.0.0/12") }, "opening 172.16.0.0/12"},
		"nets with host bits": {Isolation{OpenNets: open}, func(r *release.Release) { *r = *zoned("10.1.3.7/16") }, "opening 10.1.0.0/16"},
		"nets everything":     {Isolation{OpenNets: open}, func(r *release.Release) { *r = *zoned("0.0.0.0/0") }, "opening 0.0.0.0/0"},
		"IPv6 nets inside":    {Isolation{OpenNets: open}, func(r *release.Release) { *r = *zoned("fd00:1::/80,fd00:1::7,10.1.2.0/24") }, ""},
		"IPv6 nets wider":     {Isolation{OpenNets: open}, func(r *release.Release) { *r = *zoned("fd00::/16") }, "opening fd00::/16"},
		"IPv6 nets beside":    {Isolation{OpenNets: open}, func(r *release.Release) { *r = *zoned("fd00:2::/64") }, "opening fd00:2::/64"},
		"IPv6 everything":     {Isolation{OpenNets: open}, func(r *release.Release) { *r = *zoned("::/0") }, "opening ::/0"},
		"IPv6, IPv4 open":     {Isolation{OpenNets: []string{"0.0.0.0/0"}}, func(r *release.Release) { *r = *zoned("2001:db8::/32") }, "opening 2001:db8::/32"},
		"IPv4, IPv6 open":     {Isolation{OpenNets: []string{"::/0"}}, func(r *release.Release) { *r = *zoned("10.0.0.0/8") }, "opening 10.0.0.0/8"},
		"nets in a later zone": {Isolation{OpenNets: open}, func(r *release.Release) {
			r.Networks = append(r.Networks, release.Network{Name: "jobs", Driver: "bridge"})
			r.Isolation.Zones = append(r.Isolation.Zones, release.Zone{Name: "jobs", Network: "jobs", Reach: []release.Reach{{Nets: "8.8.8.8"}}})
		}, "zone jobs: opening 8.8.8.8/32"},
		"required and nets": {Isolation{Required: true}, func(r *release.Release) {
			*r = *zoned("10.0.0.0/8")
			r.Isolation.Zones = nil
		}, "network ep is in no isolation zone"},
	} {
		r := zoned()
		c.change(r)
		p := Policy{Images: []string{"reg.test/"}, HostNetwork: true, NetworkDrivers: []string{"macvlan"}, Isolation: c.policy}
		err := p.Check(r, nil)
		if (err == nil) != (c.reason == "") || err != nil && !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestIsolationPolicySettings(t *testing.T) {
	read := func(text string) (*Policy, error) {
		var p Policy
		dec := json.NewDecoder(bytes.NewReader([]byte(text)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			return nil, err
		}
		return &p, p.Validate()
	}
	p, err := read(`{"images": [], "isolation": {"required": true, "open_nets": ["10.1.2.0/24", "192.0.2.7/32", "fd00:1::/64", "2001:db8::7/128"]}}`)
	if err != nil || !p.Isolation.Required || len(p.Isolation.OpenNets) != 4 {
		t.Errorf("%+v, %v", p, err)
	}
	if p, err := read(`{"images": []}`); err != nil || p.Isolation.Required || p.Isolation.OpenNets != nil {
		t.Errorf("without isolation: %+v, %v", p, err)
	}
	for _, text := range []string{
		`{"isolation": {"requires": true}}`,
		`{"isolation": {"required": "yes"}}`,
		`{"isolation": {"open_nets": "10.0.0.0/8"}}`,
		`{"isolation": {"open_nets": ["10.1.2.3/24"]}}`,
		`{"isolation": {"open_nets": ["10.1.2.3"]}}`,
		`{"isolation": {"open_nets": ["fd00::1/8"]}}`,
		`{"isolation": {"open_nets": ["fd00::1"]}}`,
		`{"isolation": {"open_nets": ["::ffff:10.0.0.0/104"]}}`,
		`{"isolation": {"open_nets": ["fe80::/64%eth0"]}}`,
		`{"isolation": {"open_nets": ["10.0.0.0/8 "]}}`,
	} {
		if _, err := read(text); err == nil {
			t.Errorf("%s: accepted", text)
		}
	}
	for _, n := range []string{"FD00:1::/64", "fd00:0001::/64", "fd00:1:0:0::/64", "2001:db8:0:0:0:0:0:7/128"} {
		_, err := read(`{"isolation": {"open_nets": ["` + n + `"]}}`)
		if want := netip.MustParsePrefix(n).String(); err == nil || !strings.Contains(err.Error(), strconv.Quote(want)) {
			t.Errorf("%s: %v", n, err)
		}
	}
	def, err := Default()
	if err != nil || def.Isolation.Required {
		t.Errorf("the default policy requires isolation, or is unreadable: %v", err)
	}
}

func TestLacks(t *testing.T) {
	base := &Policy{
		Images: []string{"ghcr.io/org/one", "ghcr.io/team/"}, DockerSocket: true, HostPID: true, GPUs: true,
		Capabilities: []string{"CHOWN", "NET_ADMIN"}, Devices: []string{"/dev/net/tun"},
		Binds:          []Bind{{Path: "/run/htc-ep", Writable: true}, {Path: "/var/lib/htc-ep", Writable: true}, {Path: "/etc/hostname"}},
		NetworkDrivers: []string{"macvlan"}, Isolation: Isolation{OpenNets: []string{"10.0.0.0/8"}},
	}
	same := *base
	if got := same.Lacks(base); len(got) != 0 {
		t.Errorf("the same: %q", got)
	}
	wider := &Policy{Images: []string{"ghcr.io/"}, DockerSocket: true, HostPID: true, HostNetwork: true, GPUs: true,
		Capabilities: []string{"cap_chown", "CAP_NET_ADMIN", "SYS_ADMIN"}, Devices: []string{"/dev/net/tun"},
		Binds: []Bind{{Path: "/", Writable: true}}, NetworkDrivers: []string{"macvlan"}, Isolation: Isolation{OpenNets: []string{"10.0.0.0/8"}}}
	if got := wider.Lacks(base); len(got) != 0 {
		t.Errorf("wider: %q", got)
	}
	old := &Policy{Images: []string{"ghcr.io/org/one", "ghcr.io/team/x"}, DockerSocket: true,
		Capabilities: []string{"CHOWN"}, Binds: []Bind{{Path: "/run/htc-ep"}, {Path: "/etc"}}, Isolation: Isolation{Required: true}}
	want := []string{
		"images ghcr.io/team/", "host_pid", "gpus", "capabilities NET_ADMIN", "devices /dev/net/tun",
		"binds /run/htc-ep (writable), /var/lib/htc-ep (writable)", "network_drivers macvlan", "isolation without required",
		"isolation.open_nets 10.0.0.0/8",
	}
	if got := old.Lacks(base); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// The default is what this version of htc-zygote allows.
func TestDefault(t *testing.T) {
	p, err := Default()
	if err != nil || p.Validate() != nil || len(p.Images) == 0 {
		t.Errorf("%+v %v", p, err)
	}
}
