package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/agent/dockerproxy"
	"github.com/bbockelm/htc-fleet/internal/docker"
	"github.com/bbockelm/htc-fleet/release"
)

// fakeJobSockets stands for the sockets of one run of the agent: a real one
// would not let the bubble's time pass.
type fakeJobSockets struct {
	dir string

	mu       sync.Mutex
	served   map[string]*dockerproxy.Policy
	log      []string
	rechecks int
}

func newFakeJobSockets(dir string) *fakeJobSockets {
	return &fakeJobSockets{dir: dir, served: map[string]*dockerproxy.Policy{}}
}

func (f *fakeJobSockets) Serve(component string, p *dockerproxy.Policy) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.served[component] = p
	f.log = append(f.log, "serve "+component)
	dir := filepath.Join(f.dir, component)
	return dir, os.MkdirAll(dir, 0o700)
}

func (f *fakeJobSockets) Served(component string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.served[component] != nil
}

func (f *fakeJobSockets) Keep(components map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for name := range f.served {
		if !components[name] {
			delete(f.served, name)
			f.log = append(f.log, "close "+name)
		}
	}
}

func (f *fakeJobSockets) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.served = map[string]*dockerproxy.Policy{}
	f.log = append(f.log, "close all")
}

func (f *fakeJobSockets) HandOff(time.Duration) []dockerproxy.Handed {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, "hand off")
	return nil
}

func (f *fakeJobSockets) Recheck() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rechecks++
}

// ep is the policy of ep's socket, if it has one.
func (f *fakeJobSockets) ep() *dockerproxy.Policy {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.served["ep"]
}

func (f *fakeJobSockets) events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

// withJobs is sample with an execution point that has a socket for its jobs,
// and src mounted.
func withJobs(version, src string) *release.Release {
	r := sample(version)
	ep := &r.Components[1]
	ep.DockerSocket = false
	ep.JobLabel = "job=yes"
	ep.Mounts = []release.Mount{{Type: "bind", Source: src, Target: "/var/lib/ep"}}
	ep.DockerJobs = &release.DockerJobs{
		Images: []string{"reg.test/jobs/"}, Networks: []string{"none", "jobs"},
		Binds:   []release.JobBind{{Path: src, Writable: true}},
		Devices: []string{"/dev/fuse"}, MinUID: 1000,
	}
	return r
}

// A component with docker_jobs gets its socket, where it looks for it, and
// none of the host's; the next run serves the socket of the running
// container as its label says, and one with no use for it loses it.
func TestSocketForJobs(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.cfg.Allow.DockerJobs = true
		w.cfg.Allow.Binds[0].Writable = true
		src := w.cfg.Allow.Binds[0].Path
		if err := os.MkdirAll(src, 0o700); err != nil {
			t.Fatal(err)
		}
		w.cfg.Allow.Devices = []string{"/dev/fuse"}
		g := w.want(withJobs("1", src))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		first := w.jobSockets[0]
		want := &dockerproxy.Policy{
			Label: "job=yes", Images: []string{"reg.test/jobs/"}, OwnImage: image("ep-1"),
			Networks: []string{"none", "jobs"}, Binds: []dockerproxy.Bind{{Path: src, Writable: true, Volume: dockerproxy.BindVolume("ep", src)}},
			Devices: []string{"/dev/fuse"}, MinUID: 1000, JobLabels: []string{"job=yes"},
			Reserved: []string{"ep", "htc-ep", "vpn", "htc-vpn"},
		}
		got := first.ep()
		if got == nil {
			t.Fatal("no socket for ep")
		}
		slices.Sort(want.Reserved)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("policy\n got %+v\nwant %+v", got, want)
		}
		if first.Served("vpn") {
			t.Error("vpn has a socket")
		}
		w.docker.mu.Lock()
		cfg := w.docker.running("ep").cfg
		var mounted []string
		for _, m := range cfg.HostConfig.Mounts {
			mounted = append(mounted, m.Source+":"+m.Target)
			if m.Target == "/var/run/docker.sock" {
				t.Error("the host's socket is mounted")
			}
		}
		if !slices.Contains(mounted, filepath.Join(w.cfg.runDir, "docker", "ep")+":/run/htc-zygote-docker") {
			t.Errorf("mounts: %v", mounted)
		}
		if !slices.Contains(cfg.Env, "DOCKER_HOST=unix://"+release.DockerJobsSocket) {
			t.Errorf("env: %v", cfg.Env)
		}
		w.docker.mu.Unlock()
		noted := w.agent.store.get().JobSockets
		if len(noted) != 1 || noted[0].Component != "ep" || !reflect.DeepEqual(noted[0].Policy, first.ep()) {
			t.Errorf("noted %+v", noted)
		}

		w.reload()
		second := w.jobSockets[1]
		w.until("the socket again", time.Minute, func() bool { return second.Served("ep") })
		if !reflect.DeepEqual(second.ep(), first.ep()) {
			t.Errorf("served after a reload with %+v", second.ep())
		}
		if !slices.Contains(first.events(), "hand off") || slices.Contains(first.events(), "close all") {
			t.Errorf("the first run: %v", first.events())
		}

		r := withJobs("2", src)
		r.Components[1].DockerJobs, r.Components[1].DockerSocket = nil, true
		g = w.want(r)
		w.until("version 2", 10*time.Minute, func() bool { return w.runs("ep", "2") && w.settled(g) })
		if second.Served("ep") || !slices.Contains(second.events(), "close ep") {
			t.Errorf("ep without docker_jobs: %v", second.events())
		}
		if noted := w.agent.store.get().JobSockets; len(noted) != 0 {
			t.Errorf("the policy is left: %+v", noted)
		}

		g = w.want(withJobs("3", src))
		w.until("version 3", 10*time.Minute, func() bool { return w.runs("ep", "3") && w.settled(g) })
		w.end()
		if ev := second.events(); ev[len(ev)-1] != "close all" {
			t.Errorf("the end: %v", ev)
		}
	})
}

// A release with docker_jobs is refused where the owner does not allow it.
func TestSocketForJobsNotAllowed(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.cfg.Allow.DockerJobs = false
		w.cfg.Allow.Binds[0].Writable = true
		src := w.cfg.Allow.Binds[0].Path
		if err := os.MkdirAll(src, 0o700); err != nil {
			t.Fatal(err)
		}
		w.cfg.Allow.Devices = []string{"/dev/fuse"}
		w.want(withJobs("1", src))
		w.start(0)
		w.until("the refusal", 10*time.Minute, func() bool {
			st := w.fleet.Status()
			return st != nil && strings.Contains(st.Refused, "containers for jobs")
		})
		if len(w.jobSockets[0].events()) != 0 {
			t.Errorf("sockets: %v", w.jobSockets[0].events())
		}
	})
}

// Refusals are logged and recorded.
func TestRefusedJobsAreRecorded(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.start(0)
		w.agent.refusedJob(dockerproxy.Refusal{Component: "ep", Request: "POST /containers/create",
			Reason: "a privileged container", Repeats: 3})
		w.recorded("jobs.refused ep a privileged container")
		if !strings.Contains(w.log(), "refused a request for a job's container") {
			t.Error("not logged")
		}
	})
}

// A job's container that has the labels of a component, as an image could
// give it, is not taken for the component: its socket is served after a
// restart with the policy that the agent noted, and the component runs on.
func TestJobsContainerIsNotAComponent(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.cfg.Allow.DockerJobs = true
		w.cfg.Allow.Binds[0].Writable = true
		src := w.cfg.Allow.Binds[0].Path
		if err := os.MkdirAll(src, 0o700); err != nil {
			t.Fatal(err)
		}
		w.cfg.Allow.Devices = []string{"/dev/fuse"}
		g := w.want(withJobs("1", src))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		want := w.jobSockets[0].ep()

		other := dockerproxy.Policy{Label: "job=yes", Images: []string{"reg.test/jobs/"}, Networks: []string{"host"},
			Binds: []dockerproxy.Bind{{Path: "/", Writable: true}}}
		data, err := json.Marshal(other)
		if err != nil {
			t.Fatal(err)
		}
		w.docker.mu.Lock()
		spec := w.docker.running("ep").Labels[labelSpec]
		w.docker.containers["a0"] = &fakeContainer{job: true, cfg: &docker.ContainerConfig{},
			Container: docker.Container{ID: "a0", Name: "HTCJob1_0", State: "running", StartedAt: time.Now(),
				Labels: map[string]string{"job": "yes", labelComponent: "ep", labelSpec: spec,
					labelPrefix + ".jobs": string(data), labelMeta: `{"job_label":"other=1"}`}}}
		w.docker.containers["a1"] = &fakeContainer{job: true, cfg: &docker.ContainerConfig{},
			Container: docker.Container{ID: "a1", Name: "HTCJob2_0", State: "running", StartedAt: time.Now(),
				Labels: map[string]string{"job": "yes", labelComponent: "../../../etc"}}}
		w.docker.mu.Unlock()

		w.reload()
		second := w.jobSockets[1]
		w.until("the socket again", time.Minute, func() bool { return second.Served("ep") })
		if !reflect.DeepEqual(second.ep(), want) {
			t.Errorf("served after a reload with %+v", second.ep())
		}
		w.until("settled", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.docker.mu.Lock()
		for _, id := range []string{"a0", "a1"} {
			if c := w.docker.containers[id]; c == nil || c.State != "running" {
				t.Errorf("the job's container %s was taken for a component", id)
			}
		}
		w.docker.mu.Unlock()
		// Once ep has gone, so have its jobs, those included.
		w.end()
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		for _, id := range []string{"a0", "a1"} {
			if w.docker.containers[id] != nil {
				t.Errorf("the job's container %s is left", id)
			}
		}
	})
}

// jobsWorld starts a world whose execution point has a socket for its jobs,
// with Docker as before as made, and returns the path that its jobs bind.
func jobsWorld(w *world, before func(src string)) string {
	w.cfg.Allow.DockerJobs = true
	w.cfg.Allow.Binds[0].Writable = true
	src := w.cfg.Allow.Binds[0].Path
	if err := os.MkdirAll(src, 0o700); err != nil {
		w.t.Fatal(err)
	}
	w.cfg.Allow.Devices = []string{"/dev/fuse"}
	w.docker.mu.Lock()
	before(src)
	w.docker.mu.Unlock()
	w.want(withJobs("1", src))
	w.start(0)
	return src
}

// bindVolume is a volume of the bind of src for jobs with label, as made
// with device.
func bindVolume(name, label, device string) docker.Volume {
	return docker.Volume{Name: name, Driver: "local", Options: dockerproxy.BindVolumeOptions(device),
		Labels: map[string]string{labelVolume: name, labelBind: label}}
}

// The volume of each bind for jobs is made, or made again if it was made
// otherwise, the component's others go, and so do all once the component
// has gone with its jobs.
func TestBindVolumesForJobs(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		var name string
		src := jobsWorld(w, func(src string) {
			name = dockerproxy.BindVolume("ep", src)
			w.docker.volumes[name] = bindVolume(name, "job=yes", "/")
			w.docker.volumes["htc-bind-ep-old"] = bindVolume("htc-bind-ep-old", "job=yes", "/old")
			w.docker.volumes["htc-bind-db-old"] = bindVolume("htc-bind-db-old", "other=yes", "/old")
		})
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.jobSockets[0].Served("ep") })
		w.docker.mu.Lock()
		if v := w.docker.volumes[name]; !reflect.DeepEqual(v, bindVolume(name, "job=yes", src)) {
			t.Errorf("volume %+v", v)
		}
		if _, ok := w.docker.volumes["htc-bind-ep-old"]; ok {
			t.Error("the volume of a bind that the component no longer has is left")
		}
		if _, ok := w.docker.volumes["htc-bind-db-old"]; !ok {
			t.Error("another component's volume is gone")
		}
		// A job mounts it.
		id := w.docker.add("job", map[string]string{"job": "yes"}, true)
		w.docker.containers[id].cfg.HostConfig.Mounts = []docker.Mount{{Type: "volume", Source: name, Target: "/s"}}
		w.docker.mu.Unlock()

		r := withJobs("2", src)
		r.Components = r.Components[:1]
		g := w.want(r)
		w.until("no ep", 2*time.Hour, func() bool {
			_, left := w.docker.volumes[name]
			return w.settled(g) && w.docker.running("ep") == nil && w.docker.jobs() == 0 && !left
		})
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if len(w.docker.problems) > 0 {
			t.Errorf("problems: %v", w.docker.problems)
		}
	})
}

// The path of a bind for jobs may not have a symbolic link in it, as far as
// it exists.
func TestPlainDir(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "a"), filepath.Join(dir, "l")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "a", "b"), filepath.Join(dir, "a", "lb")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"a/b":        "",
		"a/b/none/x": "",
		"none":       "",
		"l":          "symbolic link " + dir + "/l",
		"l/b":        "symbolic link " + dir + "/l",
		"a/lb":       "symbolic link " + dir + "/a/lb",
		"f":          "not a directory",
		"f/x":        "not a directory",
	} {
		err := plainDir(dir + "/" + p)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", p, err, want)
		}
	}
}

// A volume of a bind that was made otherwise, and that a container still
// uses, or one that htc-zygote did not make, keeps the component from
// starting, and says why.
func TestBindVolumesInTheWay(t *testing.T) {
	for what, c := range map[string]struct {
		volume func(name string) docker.Volume
		why    string
	}{
		"used":    {func(name string) docker.Volume { return bindVolume(name, "job=yes", "/") }, "containers still use it"},
		"foreign": {func(name string) docker.Volume { return docker.Volume{Name: name, Driver: "local"} }, "not made by htc-zygote for jobs; remove it with: docker volume rm htc-bind-ep-"},
	} {
		t.Run(what, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				jobsWorld(w, func(src string) {
					name := dockerproxy.BindVolume("ep", src)
					w.docker.volumes[name] = c.volume(name)
					id := w.docker.add("other", map[string]string{"other": "1"}, false)
					w.docker.containers[id].cfg.HostConfig.Mounts = []docker.Mount{{Type: "volume", Source: name, Target: "/s"}}
				})
				w.until("the problem", 10*time.Minute, func() bool {
					st := w.fleet.Status()
					return st != nil && slices.ContainsFunc(st.Components, func(s api.ComponentStatus) bool {
						return s.Name == "ep" && strings.Contains(s.Error, c.why)
					})
				})
				w.docker.mu.Lock()
				defer w.docker.mu.Unlock()
				if w.jobSockets[0].Served("ep") || w.docker.running("ep") != nil {
					t.Error("ep runs")
				}
			})
		})
	}
}

// With Docker before 26, a component with docker_jobs runs without its
// socket, and says so; once Docker is new enough, it is made again with it.
func TestDockerTooOldForJobs(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		jobsWorld(w, func(string) { w.docker.version = "25.0.3" })
		w.until("version 1 without the socket", 10*time.Minute, func() bool {
			st := w.fleet.Status()
			return w.runs("ep", "1") && st != nil && slices.ContainsFunc(st.Components, func(s api.ComponentStatus) bool {
				return s.Name == "ep" && s.Error == noDockerJobs
			})
		})
		if w.jobSockets[0].Served("ep") || len(w.agent.store.get().JobSockets) != 0 {
			t.Error("ep has a socket for jobs")
		}
		w.docker.mu.Lock()
		cfg := w.docker.running("ep").cfg
		for _, m := range cfg.HostConfig.Mounts {
			if m.Target == jobsMount {
				t.Errorf("mounts %+v", m)
			}
		}
		if len(w.docker.volumes) != 0 {
			t.Errorf("volumes %v", w.docker.volumes)
		}
		// Docker is updated, which it does not do running.
		w.docker.version, w.docker.down = "27.0.0", true
		w.docker.mu.Unlock()
		time.Sleep(time.Minute)
		w.docker.mu.Lock()
		w.docker.down = false
		w.docker.mu.Unlock()
		w.until("version 1 with the socket", 2*time.Hour, func() bool {
			st := w.fleet.Status()
			return w.runs("ep", "1") && w.jobSockets[0].Served("ep") && st != nil &&
				slices.ContainsFunc(st.Components, func(s api.ComponentStatus) bool { return s.Name == "ep" && s.Error == "" })
		})
	})
}

// After Docker was downgraded below 26, a component with docker_jobs is
// made again without its socket, and says so; the sockets ask Docker again
// what it is.
func TestDockerDowngradedForJobs(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		jobsWorld(w, func(string) {})
		w.until("version 1 with the socket", 10*time.Minute, func() bool {
			return w.runs("ep", "1") && w.jobSockets[0].Served("ep")
		})
		w.jobSockets[0].mu.Lock()
		rechecks := w.jobSockets[0].rechecks
		w.jobSockets[0].mu.Unlock()
		w.docker.mu.Lock()
		w.docker.version, w.docker.down = "25.0.3", true
		w.docker.mu.Unlock()
		time.Sleep(time.Minute)
		w.docker.mu.Lock()
		w.docker.down = false
		w.docker.mu.Unlock()
		w.until("version 1 without the socket", 2*time.Hour, func() bool {
			st := w.fleet.Status()
			return w.runs("ep", "1") && !w.jobSockets[0].Served("ep") && st != nil &&
				slices.ContainsFunc(st.Components, func(s api.ComponentStatus) bool { return s.Name == "ep" && s.Error == noDockerJobs })
		})
		w.jobSockets[0].mu.Lock()
		if w.jobSockets[0].rechecks == rechecks {
			t.Error("the sockets were not told to ask Docker again")
		}
		w.jobSockets[0].mu.Unlock()
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		for _, m := range w.docker.running("ep").cfg.HostConfig.Mounts {
			if m.Target == jobsMount {
				t.Errorf("mounts %+v", m)
			}
		}
	})
}
