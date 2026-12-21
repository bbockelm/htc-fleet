package dockerproxy

import (
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sentMount is a mount as the proxy passed it on.
type sentMount struct {
	Type, Source, Target string
	ReadOnly             bool
	VolumeOptions        *struct {
		NoCopy  bool
		Subpath string
	}
	BindOptions json.RawMessage
}

// sentMounts returns HostConfig.Mounts and HostConfig.Binds of the last
// request that the proxy passed on.
func (r *rig) sentMounts() ([]sentMount, []string) {
	r.t.Helper()
	var sent struct {
		HostConfig struct {
			Mounts []sentMount
			Binds  []string
		}
	}
	if err := json.Unmarshal(r.lastForwarded().Body, &sent); err != nil {
		r.t.Fatal(err)
	}
	return sent.HostConfig.Mounts, sent.HostConfig.Binds
}

// forgetDaemon makes the proxy ask Docker about itself again.
func (r *rig) forgetDaemon() {
	r.m.Recheck()
}

// Each bind goes to Docker as a mount of the volume that the agent made of
// the bind's path, with the rest as a path within it, and nothing copied
// into it from the image. Binds and bind mounts alike.
func TestBindsBecomeVolumeMounts(t *testing.T) {
	r := newRig(t)
	sandbox := filepath.Join(r.execute, "dir_1", "scratch")
	got := r.do("POST", api+"/containers/create?name=HTCJob1_0_slot1_1_PID9", r.starter())
	if got.status != http.StatusCreated {
		t.Fatalf("%d %s", got.status, got.body)
	}
	last := r.lastForwarded()
	if last.Path != "/v1.45/containers/create" {
		t.Errorf("Docker was asked %s", last.Path)
	}
	mounts, binds := r.sentMounts()
	if len(binds) != 0 {
		t.Errorf("binds went on: %v", binds)
	}
	want := []struct {
		volume, target, subpath string
		readOnly                bool
	}{
		{r.policy.Binds[0].Volume, sandbox, "dir_1/scratch", false},
		{r.policy.Binds[1].Volume, r.cache, "", true},
	}
	if len(mounts) != len(want) {
		t.Fatalf("mounts %+v", mounts)
	}
	for i, w := range want {
		m := mounts[i]
		if m.Type != "volume" || m.Source != w.volume || m.Target != w.target || m.ReadOnly != w.readOnly ||
			m.VolumeOptions == nil || !m.VolumeOptions.NoCopy || m.VolumeOptions.Subpath != w.subpath || m.BindOptions != nil {
			t.Errorf("mount %d: %+v %+v, want %+v", i, m, m.VolumeOptions, w)
		}
	}
	// What Docker made starts.
	var made struct {
		ID string `json:"Id"`
	}
	_ = json.Unmarshal([]byte(got.body), &made)
	if got := r.do("POST", api+"/containers/"+made.ID+"/start", nil); got.status != http.StatusNoContent {
		t.Fatalf("start: %d %s", got.status, got.body)
	}

	// A newer version of the API is kept; a create with no path within a
	// volume keeps the one it has.
	if got := r.do("POST", "/v1.47/containers/create", r.starter()); got.status != http.StatusCreated {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if p := r.lastForwarded().Path; p != "/v1.47/containers/create" {
		t.Errorf("Docker was asked %s", p)
	}
	body := r.starter()
	host(body)["Binds"] = []string{r.execute + ":/execute"}
	if got := r.do("POST", api+"/containers/create", body); got.status != http.StatusCreated {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if p := r.lastForwarded().Path; p != api+"/containers/create" {
		t.Errorf("Docker was asked %s", p)
	}
	if mounts, _ := r.sentMounts(); len(mounts) != 2 || mounts[0].Target != "/execute" || mounts[0].VolumeOptions.Subpath != "" {
		t.Errorf("mounts %+v", mounts)
	}

	// A read-only bind of what is writable stays read-only.
	host(body)["Binds"] = []string{sandbox + ":/s:ro,rprivate"}
	if got := r.do("POST", api+"/containers/create", body); got.status != http.StatusCreated {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if mounts, _ := r.sentMounts(); !mounts[0].ReadOnly || mounts[0].Target != "/s" {
		t.Errorf("mounts %+v", mounts)
	}
}

// The narrowest of binds that nest is the one that a path is below.
func TestNarrowestBind(t *testing.T) {
	p := &Policy{Binds: []Bind{
		{Path: "/run/htc-ep", Volume: "wide"},
		{Path: "/run/htc-ep/cache", Writable: true, Volume: "narrow"},
		{Path: "/", Volume: "all"},
	}}
	for src, want := range map[string][2]string{
		"/run/htc-ep/cache/x": {"narrow", "x"},
		"/run/htc-ep/cache":   {"narrow", ""},
		"/run/htc-ep/cachex":  {"wide", "cachex"},
		"/run/htc-ep":         {"wide", ""},
		"/etc/passwd":         {"all", "etc/passwd"},
		"/":                   {"all", ""},
	} {
		b, sub, err := p.bindOf(src)
		if err != nil || b.Volume != want[0] || sub != want[1] {
			t.Errorf("%s: %s %q %v, want %v", src, b.Volume, sub, err, want)
		}
	}
	for _, sub := range []string{"", ".", "..", "a/..", "a//b", "/a", "a/", "./a", "a/./b"} {
		if validSubpath(sub) {
			t.Errorf("%q is taken as a path within a volume", sub)
		}
	}
	for _, sub := range []string{"a", "dir_1/scratch", "..a", "a..", ".a"} {
		if !validSubpath(sub) {
			t.Errorf("%q is not taken as a path within a volume", sub)
		}
	}
}

// A bind's volume must be there, as the agent made it, before a job may
// mount what is below its path.
func TestBindVolumesAreChecked(t *testing.T) {
	r := newRig(t)
	execute := r.policy.Binds[0]
	for name, c := range map[string]struct {
		volume *fakeVolume
		why    string
	}{
		"missing":          {nil, "has not made its volume"},
		"of another path":  {&fakeVolume{Driver: "local", Options: BindVolumeOptions("/")}, "not as the machine made it"},
		"another driver":   {&fakeVolume{Driver: "nfs", Options: BindVolumeOptions(execute.Path)}, "not as the machine made it"},
		"with more to it":  {&fakeVolume{Driver: "local", Options: map[string]string{"type": "none", "o": "bind,rshared", "device": execute.Path}}, "not as the machine made it"},
		"Docker's own":     {&fakeVolume{Driver: "local"}, "not as the machine made it"},
		"as the agent did": {&fakeVolume{Driver: "local", Options: BindVolumeOptions(execute.Path)}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			r.d.mu.Lock()
			delete(r.d.volumes, execute.Volume)
			if c.volume != nil {
				v := *c.volume
				v.Name = execute.Volume
				r.d.volumes[v.Name] = &v
			}
			r.d.mu.Unlock()
			before := len(r.forwarded())
			got := r.do("POST", api+"/containers/create", r.starter())
			if c.why == "" {
				if got.status != http.StatusCreated {
					t.Fatalf("%d %s", got.status, got.body)
				}
				return
			}
			if got.status != http.StatusForbidden || !strings.Contains(got.body, c.why) {
				t.Fatalf("%d %s", got.status, got.body)
			}
			if len(r.forwarded()) != before {
				t.Fatal("it reached Docker")
			}
		})
	}
	// A policy from before the agent made volumes has none to mount.
	r.change(func(p *Policy) {
		p.Binds = []Bind{{Path: r.execute, Writable: true}, r.policy.Binds[1]}
	})
	if got := r.do("POST", api+"/containers/create", r.starter()); got.status != http.StatusForbidden || !strings.Contains(got.body, "no volume") {
		t.Fatalf("%d %s", got.status, got.body)
	}
}

// Docker before 26 mounts no path within a volume, and drops those of the
// containers it loads, as after it was downgraded: with it, a job's
// container may have no binds, and none starts.
func TestOldDockerTakesNoSubpaths(t *testing.T) {
	r := newRig(t)
	r.d.mu.Lock()
	b := r.d.addLocked("made", true, map[string]any{"NetworkMode": "jobs"})
	b.Image = "sha256:" + strings.Repeat("1", 64)
	r.d.apiVersion = "1.44"
	r.d.mu.Unlock()
	r.forgetDaemon()
	before := len(r.forwarded())
	whole := r.starter()
	host(whole)["Binds"] = []string{r.execute + ":/execute"}
	for name, body := range map[string]map[string]any{"below a bind": r.starter(), "a bind's path": whole} {
		got := r.do("POST", api+"/containers/create", body)
		if got.status != http.StatusForbidden || !strings.Contains(got.body, "Docker 26 or later") {
			t.Fatalf("%s: %d %s", name, got.status, got.body)
		}
	}
	if got := r.do("POST", api+"/containers/"+b.ID+"/start", nil); got.status != http.StatusForbidden || !strings.Contains(got.body, "Docker 26 or later") {
		t.Fatalf("start: %d %s", got.status, got.body)
	}
	if len(r.forwarded()) != before {
		t.Fatal("it reached Docker")
	}
	none := r.starter()
	delete(host(none), "Binds")
	delete(host(none), "Mounts")
	if got := r.do("POST", api+"/containers/create", none); got.status != http.StatusCreated {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if p := r.lastForwarded().Path; p != api+"/containers/create" {
		t.Errorf("Docker was asked %s", p)
	}
	// Once Docker is new enough again, and the proxy has asked it, the
	// container starts.
	r.d.mu.Lock()
	r.d.apiVersion = "1.45"
	r.d.mu.Unlock()
	r.m.Recheck()
	if got := r.do("POST", api+"/containers/"+b.ID+"/start", nil); got.status != http.StatusNoContent {
		t.Fatalf("start: %d %s", got.status, got.body)
	}
}

// Before a container starts, its mounts must be those that create makes:
// of the volumes of binds, read-only as the policy says, with nothing else
// to them, of volumes that are still as the agent made them.
func TestStartChecksMounts(t *testing.T) {
	r := newRig(t)
	execute, cache := r.policy.Binds[0], r.policy.Binds[1]
	spec := func(volume, target, subpath string, readOnly bool) map[string]any {
		return map[string]any{"Type": "volume", "Source": volume, "Target": target, "ReadOnly": readOnly,
			"VolumeOptions": map[string]any{"NoCopy": true, "Subpath": subpath}}
	}
	point := func(volume, target string, rw bool) map[string]any {
		return map[string]any{"Type": "volume", "Name": volume, "Source": "/var/lib/docker/volumes/" + volume + "/_data",
			"Destination": target, "Driver": "local", "RW": rw}
	}
	good := spec(execute.Volume, "/s", "dir_1", false)
	goodPoint := point(execute.Volume, "/s", true)
	with := func(m map[string]any, k string, v any) map[string]any {
		out := maps.Clone(m)
		out[k] = v
		return out
	}
	for name, c := range map[string]struct {
		binds  []string
		specs  []map[string]any
		points []map[string]any
		why    string
	}{
		"as create makes it":     {nil, []map[string]any{good, spec(cache.Volume, "/c", "", true)}, []map[string]any{goodPoint, point(cache.Volume, "/c", false)}, ""},
		"with binds":             {[]string{execute.Path + ":/s"}, nil, []map[string]any{{"Type": "bind", "Source": execute.Path, "Destination": "/s", "RW": true}}, "binds"},
		"a bind mount":           {nil, []map[string]any{{"Type": "bind", "Source": execute.Path, "Target": "/s"}}, nil, "mount of bind"},
		"another volume":         {nil, []map[string]any{spec("data", "/d", "", false)}, nil, "mount of volume data"},
		"a driver's options":     {nil, []map[string]any{with(good, "VolumeOptions", map[string]any{"NoCopy": true, "DriverConfig": map[string]any{"Name": "local"}})}, []map[string]any{goodPoint}, "options"},
		"labels for the volume":  {nil, []map[string]any{with(good, "VolumeOptions", map[string]any{"NoCopy": true, "Labels": map[string]string{"a": "b"}})}, []map[string]any{goodPoint}, "options"},
		"the image copied in":    {nil, []map[string]any{with(good, "VolumeOptions", map[string]any{"Subpath": "dir_1"})}, []map[string]any{goodPoint}, "options"},
		"no volume options":      {nil, []map[string]any{with(good, "VolumeOptions", nil)}, []map[string]any{goodPoint}, "options"},
		"bind options":           {nil, []map[string]any{with(good, "BindOptions", map[string]any{"Propagation": "rshared"})}, []map[string]any{goodPoint}, "another type"},
		"a target not clean":     {nil, []map[string]any{spec(execute.Volume, "/s/", "dir_1", false)}, []map[string]any{point(execute.Volume, "/s", true)}, `at \"/s/\"`},
		"a relative target":      {nil, []map[string]any{spec(execute.Volume, "s", "dir_1", false)}, []map[string]any{point(execute.Volume, "s", true)}, `at \"s\"`},
		"a path out":             {nil, []map[string]any{spec(execute.Volume, "/s", "../x", false)}, []map[string]any{goodPoint}, "below"},
		"the cache writable":     {nil, []map[string]any{spec(cache.Volume, "/c", "", false)}, []map[string]any{point(cache.Volume, "/c", true)}, "read-only"},
		"mounted writable":       {nil, []map[string]any{spec(cache.Volume, "/c", "", true)}, []map[string]any{point(cache.Volume, "/c", true)}, "otherwise"},
		"mounted elsewhere":      {nil, []map[string]any{good}, []map[string]any{point(execute.Volume, "/elsewhere", true)}, "otherwise"},
		"a named volume mounted": {nil, []map[string]any{good}, []map[string]any{goodPoint, point("data", "/d", true)}, "volume data"},
	} {
		t.Run(name, func(t *testing.T) {
			r.d.mu.Lock()
			b := r.d.addLocked(strings.ReplaceAll(name, " ", "_"), true, map[string]any{"NetworkMode": "jobs", "Binds": c.binds, "Mounts": c.specs})
			b.Image, b.Mounts = "sha256:"+strings.Repeat("1", 64), c.points
			r.d.mu.Unlock()
			got := r.do("POST", api+"/containers/"+b.ID+"/start", nil)
			if c.why == "" {
				if got.status != http.StatusNoContent {
					t.Fatalf("%d %s", got.status, got.body)
				}
				return
			}
			if got.status != http.StatusForbidden || !strings.Contains(got.body, c.why) {
				t.Fatalf("%d %s, want a refusal about %q", got.status, got.body, c.why)
			}
		})
	}
	// A volume that is no longer as the agent made it is not mounted.
	r.d.mu.Lock()
	b := r.d.addLocked("later", true, map[string]any{"NetworkMode": "jobs", "Mounts": []map[string]any{good}})
	b.Mounts = []map[string]any{goodPoint}
	r.d.mu.Unlock()
	r.d.addVolume(execute.Volume, "/")
	if got := r.do("POST", api+"/containers/"+b.ID+"/start", nil); got.status != http.StatusForbidden || !strings.Contains(got.body, "not as the machine made it") {
		t.Fatalf("%d %s", got.status, got.body)
	}
}

// A create asks for no platform, and passes on nothing in its query but the
// name.
func TestCreateQuery(t *testing.T) {
	r := newRig(t)
	before := len(r.forwarded())
	if got := r.do("POST", api+"/containers/create?platform=linux/arm64", r.starter()); got.status != http.StatusForbidden || !strings.Contains(got.body, "platform") {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if len(r.forwarded()) != before {
		t.Fatal("it reached Docker")
	}
	if got := r.do("POST", api+"/containers/create?name=HTCJob1_0_slot1_1_PID9&platform=&x=y", r.starter()); got.status != http.StatusCreated {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if q := r.lastForwarded().Query; q != "name=HTCJob1_0_slot1_1_PID9" {
		t.Fatalf("Docker got %q", q)
	}
}

// Once Docker cannot be reached, as while it restarts, perhaps as another
// version, the proxy asks it again what it is before it goes by that.
func TestUnreachableDockerIsAskedAgain(t *testing.T) {
	root := t.TempDir()
	m := New(filepath.Join(root, "docker.sock"), filepath.Join(root, "run"), slog.New(slog.DiscardHandler), nil)
	m.facts, m.factsAt = daemonFacts{api: subpathAPI}, time.Now()
	if _, err := m.daemon(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.lookup(t.Context(), "/info", &struct{}{}); err == nil {
		t.Fatal("Docker was reached")
	}
	if _, err := m.daemon(t.Context()); err == nil {
		t.Fatal("it went by what Docker said before")
	}
	if _, err := m.daemon(t.Context()); err == nil {
		t.Fatal("it went by what Docker said before, the second time")
	}
}
