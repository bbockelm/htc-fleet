package agent

import (
	"crypto/mldsa"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
)

// knobbed is a release whose variables are knobs, with the layers the host
// writes.
func knobbed() *release.Release {
	def, start := "900", "$(START)"
	return &release.Release{
		Format: release.FormatConf, Name: "knobbed", Version: "1", Epoch: 1,
		Variables: map[string]release.Variable{
			"START":         {Type: release.TypeExpr, Default: &start},
			"StartIdleTime": {Type: "int", Default: &def},
		},
		Components: []release.Component{{
			Name: "ep", Image: image("ep-1"), Network: "bridge", ConfigDir: "/config",
			Files: []release.File{
				{Path: "condor.d/30-defaults.conf", Layer: release.LayerDefaults},
				{Path: "condor.d/40-profile.conf", Layer: release.LayerProfile},
				{Path: "condor.d/50-machine.conf", Layer: release.LayerMachine},
			},
		}},
	}
}

func TestPlanLayers(t *testing.T) {
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	e, err := release.Sign(knobbed(), key)
	if err != nil {
		t.Fatal(err)
	}
	keys := []*mldsa.PublicKey{key.PublicKey()}
	allow := &Policy{Images: []string{"reg.test/"}, HostNetwork: true, DockerSocket: true}
	profile := map[string]string{"START": "$(START) && (TARGET.WantDemo =?= true)", "StartIdleTime": "120"}
	machine := map[string]string{"StartIdleTime": "300"}
	d := &api.Desired{Release: e, Values: map[string]string{"START": profile["START"], "StartIdleTime": "300"},
		ProfileValues: profile, MachineValues: machine}
	p, err := makePlan(d, release.Keys(keys), allow, nil, "linux/amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, f := range p.rel.Components[0].Files {
		texts = append(texts, f.Template)
	}
	want := []string{
		"# Written by htc-zygote: the release's defaults.\nSTART = ($(START))\nStartIdleTime = 900\n",
		"# Written by htc-zygote: the values of the machine's profile.\nSTART = ($(START)) && (TARGET.WantDemo =?= true)\nStartIdleTime = 120\n",
		"# Written by htc-zygote: the machine's own values.\nStartIdleTime = 300\n",
	}
	if !slices.Equal(texts, want) {
		t.Errorf("files:\n%q\nwant\n%q", texts, want)
	}

	// The layers are part of what the plan is.
	same := *d
	same.ProfileValues = map[string]string{"START": profile["START"]}
	if planKey(&same) == planKey(d) {
		t.Error("the plan's key does not cover the layers")
	}

	// The layers must come to the values.
	for name, change := range map[string]func(*api.Desired){
		"machine value differs": func(d *api.Desired) { d.MachineValues = map[string]string{"StartIdleTime": "60"} },
		"value in no layer":     func(d *api.Desired) { d.Values = map[string]string{"START": "true", "StartIdleTime": "300"} },
		"layer with no value":   func(d *api.Desired) { d.ProfileValues = map[string]string{"START": "true", "Other": "1"} },
	} {
		bad := *d
		change(&bad)
		if _, err := makePlan(&bad, release.Keys(keys), allow, nil, "linux/amd64", ""); err == nil || !strings.Contains(err.Error(), "cannot be filled in") {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A release of the first format has one map of values.
	e, err = release.Sign(sample("1"), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := makePlan(&api.Desired{Release: e, Values: map[string]string{"cores": "2"}}, release.Keys(keys), allow, nil, "linux/amd64", ""); err != nil {
		t.Errorf("format 1: %v", err)
	}
	old := &api.Desired{Release: e, Values: map[string]string{"cores": "2"}, MachineValues: map[string]string{"cores": "2"}}
	if _, err := makePlan(old, release.Keys(keys), allow, nil, "linux/amd64", ""); err == nil {
		t.Error("format 1 took a machine layer")
	}
}

func TestReportsReleaseFormats(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		if got := w.fleet.Status().ReleaseFormats; !slices.Equal(got, []int{release.Format, release.FormatConf}) {
			t.Errorf("formats %v", got)
		}
	})
}

// reloadable is sample() in the second format: StartIdleTime is marked
// reload, RESERVED_MEMORY is not.
func reloadable() *release.Release {
	r := sample("1")
	idle, reserved := "900", "1024"
	r.Format = release.FormatConf
	r.Variables = map[string]release.Variable{
		"StartIdleTime":   {Type: "int", Default: &idle, Reload: true},
		"RESERVED_MEMORY": {Type: "int", Default: &reserved},
	}
	r.Components[1].Files = []release.File{
		{Path: "condor.d/30-defaults.conf", Layer: release.LayerDefaults},
		{Path: "condor.d/40-profile.conf", Layer: release.LayerProfile},
		{Path: "condor.d/41-profile.conf", Layer: release.LayerProfile, Reload: true},
		{Path: "condor.d/50-machine.conf", Layer: release.LayerMachine},
		{Path: "condor.d/51-machine.conf", Layer: release.LayerMachine, Reload: true},
	}
	return r
}

// runningLayers runs reloadable() with a job, and sets a machine value.
func runningLayers(w *world, name, value string) string {
	w.t.Helper()
	g := w.want(reloadable())
	w.start(0)
	w.until("the release", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
	w.job()
	values := map[string]string{name: value}
	return w.fleet.Want(api.Desired{Release: w.signed(reloadable()), Values: values, MachineValues: values})
}

func TestReloadableKnobKeepsTheContainer(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := runningLayers(w, "StartIdleTime", "300")
		w.until("the new setting", 5*time.Minute, func() bool { return w.settled(g) })
		data, err := os.ReadFile(filepath.Join(w.cfg.stateDir, "components/ep/config/condor.d/51-machine.conf")) //nolint:gosec // below t.TempDir
		if err != nil || !strings.HasSuffix(string(data), "\nStartIdleTime = 300\n") {
			t.Errorf("%q, %v", data, err)
		}
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if got := strings.Join(w.docker.execs, ", "); got != "ep: reload" {
			t.Errorf("ran %s", got)
		}
		if n := strings.Count(strings.Join(w.docker.log, "\n"), "start ep"); n != 1 || w.docker.jobs() != 1 {
			t.Errorf("ep started %d times; %d jobs", n, w.docker.jobs())
		}
	})
}

func TestReservedMemoryReplacesTheContainer(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := runningLayers(w, "RESERVED_MEMORY", "2048")
		w.until("draining", 5*time.Minute, func() bool { c := w.docker.running("ep"); return c != nil && c.drained })
		w.finishJobs()
		w.until("the new setting", 5*time.Minute, func() bool { return w.settled(g) })
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if n := strings.Count(strings.Join(w.docker.log, "\n"), "start ep"); n != 2 {
			t.Errorf("ep started %d times", n)
		}
		if got := strings.Join(w.docker.execs, ", "); strings.Contains(got, "reload") {
			t.Errorf("ran %s", got)
		}
	})
}

// TestSparkReloads checks which settings of the Spark release reload the
// execution point and which replace it.
func TestSparkReloads(t *testing.T) {
	r := toolRelease(t, "--version", "test", "--epoch", "0", "--image", "ghcr.io/bbockelm/htc-ep@sha256:"+strings.Repeat("0", 64))
	// What makePlan does after the signature and the machine's policy, which
	// depends on this machine.
	hashes := func(name, value string) map[string]string {
		t.Helper()
		var l release.Layers
		if name != "" {
			l.Machine = map[string]string{name: value}
		}
		rendered, err := r.RenderLayers(l)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		p := &plan{rel: rendered, networks: map[string]string{}, parts: map[string]*part{}, needs: map[string][]string{}}
		if err := p.hashAll(); err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for c, part := range p.parts {
			out[c] = part.hash
		}
		return out
	}
	before := hashes("", "")
	for name, value := range map[string]string{
		"StartIdleTime": "300", "START": "$(START) && (TARGET.WantDemo =?= true)", "StartFreeMemory": "4096",
		"EvictFreeMemory": "2048", "HurryFreeMemory": "1024", "KillFreeMemory": "512",
		"HTC_EP_ALLOWED_NETWORKS": "10.1.0.0/16", "HTC_EP_BLOCKED_NETWORKS": "10.2.0.0/16",
	} {
		if after := hashes(name, value); !maps.Equal(after, before) {
			t.Errorf("%s replaces a container", name)
		}
	}
	for name, value := range map[string]string{
		"RESERVED_MEMORY": "2048", "RESERVED_DISK": "2048", "CONDOR_HOST": "cm.example.org",
		"HTC_EP_JOB_NETWORK": "none", "DEFAULT_CONTAINER_IMAGE": `"docker://ghcr.io/x/y:1"`,
	} {
		after := hashes(name, value)
		if after["ep"] == before["ep"] {
			t.Errorf("%s does not replace the execution point", name)
		}
		if after["guard"] != before["guard"] {
			t.Errorf("%s replaces the guard", name)
		}
	}
}

// TestSparkCacheNetwork checks that the Pelican cache of the Spark releases
// with the VPN downloads through it, on the network of the vpn component with
// that network's gateway for its names, and that of the others through htc-ep.
func TestSparkCacheNetwork(t *testing.T) {
	policy, err := DefaultPolicy()
	if err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][]string{{}, {"--vpn"}, {"--wsl"}, {"--wsl", "--vpn"}} {
		vpn := slices.Contains(flags, "--vpn")
		r := toolRelease(t, append([]string{"--version", "test", "--epoch", "0",
			"--image", "ghcr.io/bbockelm/htc-ep@sha256:" + strings.Repeat("0", 64)}, flags...)...)
		var l release.Layers
		if vpn {
			l.Machine = map[string]string{"CCB_OUTBOUND_NEXT_HOP": "wss://ccb.example.org/ccb/tunnel"}
		}
		rendered, err := r.RenderLayers(l)
		if err != nil {
			t.Fatalf("%v: %v", flags, err)
		}
		// The distribution for Windows has its own policy.
		if err := policy.Check(rendered, nil); err != nil && !slices.Contains(flags, "--wsl") {
			t.Errorf("%v: %v", flags, err)
		}
		p := &plan{rel: rendered, networks: map[string]string{}, parts: map[string]*part{}, needs: map[string][]string{}}
		if err := p.hashAll(); err != nil {
			t.Fatalf("%v: %v", flags, err)
		}
		cache := p.parts["cache"]
		if !vpn {
			if cache.c.Network != "htc-ep" || cache.c.DNS != nil || slices.Contains(rendered.Needs(), release.FeatureDNS) ||
				!slices.Equal(cache.meta.After, []string{"guard"}) {
				t.Errorf("%v: cache on %s, name servers %q, after %q; release needs %q",
					flags, cache.c.Network, cache.c.DNS, cache.meta.After, rendered.Needs())
			}
			continue
		}
		i := slices.IndexFunc(rendered.Networks, func(n release.Network) bool { return n.Name == cache.c.Network })
		if i < 0 {
			t.Fatalf("%v: the cache is on %s, which the release does not make", flags, cache.c.Network)
		}
		n := rendered.Networks[i]
		if n.Driver != "htc-ccb-vpn" || n.After != "vpn" || !slices.Equal(cache.c.DNS, []string{n.Gateway}) {
			t.Errorf("%v: cache on %+v, name servers %q", flags, n, cache.c.DNS)
		}
		// It starts after the driver, and is replaced with it, but not with ep.
		if !slices.Contains(p.needs["cache"], n.Name) || !slices.Equal(cache.meta.After, []string{"guard", "vpn"}) {
			t.Errorf("%v: the cache needs %q, after %q", flags, p.needs["cache"], cache.meta.After)
		}
		if !slices.Contains(rendered.Needs(), release.FeatureDNS) {
			t.Errorf("%v: the release needs %q", flags, rendered.Needs())
		}
	}
}
