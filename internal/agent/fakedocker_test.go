package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htc-fleet/internal/docker"
)

// fakeDocker is a Docker daemon in memory. It notes every violation of what
// must always hold, in problems.
type fakeDocker struct {
	mu         sync.Mutex
	n          int
	images     map[string]bool
	noPull     map[string]string        // image: why it cannot be downloaded
	pullTime   time.Duration            // how long a download takes
	dies       map[string]time.Duration // image: how long it runs before it exits
	stuck      map[string]bool          // image: never idle
	containers map[string]*fakeContainer
	networks   map[string]docker.Network
	// bridges are the bridges that networks name, by network.
	bridges    map[string]string
	readTime   time.Duration // how long the log takes to come
	noStart    time.Duration // containers fail to start after this time, unless it is zero
	createTime time.Duration // how long making a container takes, cancelled or not
	noReload   bool
	gpu        bool   // the host has a GPU, which a container may ask for
	noRemove   bool   // containers of jobs cannot be removed
	noNetwork  string // why networks cannot be created
	noStop     string // why containers cannot be stopped
	volumes    map[string]docker.Volume
	version    string // Docker's, as info says; 27.0.0 if not set
	watchers   map[int]func(docker.Event)
	spoke      chan struct{} // closed when a container writes or ends
	down       bool
	execs      []string // "component: command"
	// reportOut is what the report command prints, if it is set. Otherwise
	// it prints the cores of running jobs and how many reports there were.
	reportOut string
	reports   int
	// reportHangs, if set, holds each report until it is closed.
	reportHangs chan struct{}
	// netRemoveHangs, if set, holds each removal of a network, before it is
	// done, until it is closed; netRemoving counts the removals held so.
	netRemoveHangs chan struct{}
	netRemoving    int
	// netCreateHangs, if set, holds each creation of a network, before it is
	// done, until it is closed; netCreating counts the creations held so.
	netCreateHangs chan struct{}
	netCreating    int
	// stopHangs, if it has a component, holds each stop of its containers,
	// before it is done, until the channel is closed; stopsHeld counts the
	// stops held so.
	stopHangs map[string]chan struct{}
	stopsHeld int
	log            []string // every change, in order
	problems       []string
	// panics counts the calls, by name, that are to panic.
	panics map[string]int
}

// maybePanic panics if a call is to. f.mu is not held.
func (f *fakeDocker) maybePanic(call string) {
	f.mu.Lock()
	n := f.panics[call]
	if n > 0 {
		f.panics[call] = n - 1
	}
	f.mu.Unlock()
	if n > 0 {
		panic("the fake Docker panics in " + call)
	}
}

type fakeContainer struct {
	docker.Container
	cfg     *docker.ContainerConfig
	drained bool
	lines   []docker.LogLine
	foreign bool
	job     bool
	bridge  string // the bridge it is on, if its network names one
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		images: map[string]bool{}, noPull: map[string]string{}, dies: map[string]time.Duration{}, stuck: map[string]bool{},
		containers: map[string]*fakeContainer{}, networks: map[string]docker.Network{}, bridges: map[string]string{}, volumes: map[string]docker.Volume{},
		watchers: map[int]func(docker.Event){}, spoke: make(chan struct{}), panics: map[string]int{},
	}
}

func notFound(what string) error {
	return &docker.Error{Status: http.StatusNotFound, Message: "no such " + what}
}

func (f *fakeDocker) bad(format string, args ...any) {
	f.problems = append(f.problems, fmt.Sprintf(format, args...))
}

func (f *fakeDocker) did(format string, args ...any) {
	f.log = append(f.log, fmt.Sprintf(format, args...))
}

func (f *fakeDocker) event() {
	close(f.spoke)
	f.spoke = make(chan struct{})
	for _, w := range f.watchers {
		w(docker.Event{})
	}
}

// running returns the container of a component that runs, or nil.
func (f *fakeDocker) running(name string) *fakeContainer {
	for _, c := range f.containers {
		if c.Labels[labelComponent] == name && c.Running() && !c.job {
			return c
		}
	}
	return nil
}

func (f *fakeDocker) jobs() (n int) {
	for _, c := range f.containers {
		if c.job {
			n++
		}
	}
	return n
}

// add makes a container that the agent did not.
func (f *fakeDocker) add(name string, labels map[string]string, job bool) string {
	f.n++
	id := fmt.Sprintf("c%d", f.n)
	f.containers[id] = &fakeContainer{job: job, foreign: !job, cfg: &docker.ContainerConfig{},
		Container: docker.Container{ID: id, Name: name, Labels: labels, State: "running", StartedAt: time.Now()}}
	return id
}

func withoutDigest(ref string) string {
	name, _, _ := strings.Cut(ref, "@")
	return name
}

// exit makes a running container fail.
func (f *fakeDocker) exit(c *fakeContainer) {
	if c.Running() {
		c.State, c.ExitCode = "exited", 1
		f.did("exit %s", c.Labels[labelComponent])
		f.event()
	}
}

// session is one agent's connection. When the agent crashes nothing it has
// asked for is answered any more.
type session struct {
	*fakeDocker
	dead chan struct{}
	// crashAt counts down with each call that changes something, before and
	// after the change; at zero the agent crashes.
	crashAt int
	crash   func()
	calls   int
}

var errDead = errors.New("the agent has crashed")

func (s *session) isDead() bool {
	select {
	case <-s.dead:
		return true
	default:
		return false
	}
}

// tick counts one point at which the agent may crash. f.mu is held.
func (s *session) tick() error {
	if s.isDead() {
		return errDead
	}
	s.calls++
	if s.calls == s.crashAt {
		close(s.dead)
		s.crash()
		return errDead
	}
	if s.down {
		return errors.New("cannot reach Docker")
	}
	return nil
}

// change makes a change with a possible crash on either side of it.
func (s *session) change(f func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.tick(); err != nil {
		return err
	}
	err := f()
	if tickErr := s.tick(); tickErr != nil {
		return tickErr
	}
	return err
}

func (s *session) look(f func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isDead() {
		return errDead
	}
	if s.down {
		return errors.New("cannot reach Docker")
	}
	return f()
}

func (s *session) Info(context.Context) (info docker.Info, err error) {
	return info, s.look(func() error {
		info = docker.Info{CgroupDriver: "systemd", ServerVersion: cmp.Or(s.version, "27.0.0")}
		return nil
	})
}

func (s *session) HasImage(_ context.Context, ref string) (ok bool, err error) {
	return ok, s.look(func() error { ok = s.images[ref]; return nil })
}

func (s *session) Pull(ctx context.Context, ref string) error {
	if !sleep(ctx, s.pullTime) {
		return ctx.Err()
	}
	return s.change(func() error {
		if why := s.noPull[ref]; why != "" {
			return errors.New(why)
		}
		s.did("pull %s", withoutDigest(ref))
		s.images[ref] = true
		return nil
	})
}

func (s *session) RemoveImage(_ context.Context, ref string) error {
	return s.change(func() error {
		for _, c := range s.containers {
			if c.cfg.Image == ref {
				return &docker.Error{Status: http.StatusConflict, Message: "image is in use"}
			}
		}
		if !s.images[ref] {
			return notFound("image")
		}
		delete(s.images, ref)
		return nil
	})
}

func (s *session) Containers(_ context.Context, label string) (out []docker.Container, err error) {
	return out, s.look(func() error {
		key, value, exact := strings.Cut(label, "=")
		for _, id := range slices.Sorted(maps.Keys(s.containers)) {
			c := s.containers[id]
			if got, ok := c.Labels[key]; ok && (!exact || got == value) {
				out = append(out, c.Container)
			}
		}
		return nil
	})
}

func (s *session) Create(_ context.Context, name string, cfg *docker.ContainerConfig) (id string, err error) {
	s.maybePanic("create")
	s.mu.Lock()
	wait := s.createTime
	s.mu.Unlock()
	time.Sleep(wait)
	return id, s.change(func() error {
		for _, c := range s.containers {
			if c.Name == name {
				return &docker.Error{Status: http.StatusConflict, Message: "name in use"}
			}
		}
		if !s.images[cfg.Image] {
			return notFound("image " + cfg.Image)
		}
		if n := cfg.HostConfig.NetworkMode; n != "bridge" && n != "host" && n != "none" && s.networks[n].ID == "" {
			return notFound("network " + n)
		}
		if len(cfg.HostConfig.DeviceRequests) > 0 && !s.gpu {
			return &docker.Error{Status: http.StatusInternalServerError,
				Message: "failed to discover GPU vendor from CDI: no known GPU vendor found"}
		}
		id = s.add(name, cfg.Labels, false)
		c := s.containers[id]
		c.cfg, c.foreign, c.State, c.Image = cfg, false, "created", cfg.Image
		c.bridge = s.bridges[cfg.HostConfig.NetworkMode]
		return nil
	})
}

func (s *session) Start(_ context.Context, id string) error {
	s.mu.Lock()
	fail := s.noStart
	s.mu.Unlock()
	if fail > 0 {
		time.Sleep(fail)
		return errors.New("it cannot be started")
	}
	return s.change(func() error {
		c := s.containers[id]
		if c == nil {
			return notFound("container")
		}
		name := c.Labels[labelComponent]
		if s.running(name) != nil {
			s.bad("%s started twice", name)
		}
		var m meta
		if err := jsonUnmarshal(c.Labels[labelMeta], &m); err != nil {
			s.bad("meta: %v", err)
		}
		if m.JobLabel != "" && s.jobs() > 0 {
			s.bad("%s started while jobs of an earlier one were there", name)
		}
		for _, a := range m.After {
			if s.running(a) == nil {
				s.bad("%s started without %s", name, a)
			}
		}
		for _, n := range m.Networks {
			if s.networks[n].ID == "" {
				s.bad("%s started without network %s", name, n)
			}
		}
		c.State, c.StartedAt = "running", time.Now()
		s.did("start %s %s", name, withoutDigest(c.Image))
		if d, ok := s.dies[c.Image]; ok {
			time.AfterFunc(d, func() {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.exit(c)
			})
		}
		s.event()
		return nil
	})
}

func (s *session) Stop(_ context.Context, id string, _ time.Duration) error {
	s.mu.Lock()
	var hang chan struct{}
	if c := s.containers[id]; c != nil {
		hang = s.stopHangs[c.Labels[labelComponent]]
	}
	if hang != nil {
		s.stopsHeld++
	}
	s.mu.Unlock()
	if hang != nil {
		<-hang
	}
	return s.change(func() error {
		c := s.containers[id]
		if c == nil {
			return notFound("container")
		}
		if c.foreign || c.job {
			s.bad("stopped %s, which is not ours", c.Name)
		}
		if s.noStop != "" {
			return errors.New(s.noStop)
		}
		if c.Running() {
			s.did("stop %s drained=%t", c.Labels[labelComponent], c.drained)
		}
		c.State = "exited"
		s.event()
		return nil
	})
}

func (s *session) Remove(_ context.Context, id string) error {
	return s.change(func() error {
		c := s.containers[id]
		if c == nil {
			return nil
		}
		if c.foreign {
			s.bad("removed %s, which is not ours", c.Name)
		}
		if c.job && s.noRemove {
			return errors.New("device is busy")
		}
		if c.job {
			s.did("remove job")
		}
		delete(s.containers, id)
		return nil
	})
}

func (s *session) Exec(_ context.Context, id string, cmd []string) (code int, out string, err error) {
	var hang chan struct{}
	err = s.change(func() error {
		c := s.containers[id]
		if c == nil || !c.Running() {
			return &docker.Error{Status: http.StatusConflict, Message: "not running"}
		}
		name := c.Labels[labelComponent]
		s.execs = append(s.execs, name+": "+strings.Join(cmd, " "))
		switch cmd[0] {
		case "drain":
			c.drained = true
		case "idle":
			if !c.drained {
				s.bad("%s was asked whether it is idle before it was drained", name)
			}
			if s.stuck[c.Image] || s.jobs() > 0 {
				code = 1
			}
		case "report":
			s.reports++
			s.did("report %s", name)
			out, hang = s.reportOut, s.reportHangs
			if out == "" {
				out = fmt.Sprintf("CpusBusy = %d\nJobsDone = %d\n", s.jobs(), s.reports)
			}
		case "reload":
			if s.noReload {
				code, out = 1, "it did not work\n"
			}
		}
		return nil
	})
	if hang != nil {
		<-hang
	}
	return code, out, err
}

func (s *session) Logs(_ context.Context, _ string, _ int, _ bool, w io.Writer) error {
	_, err := io.WriteString(w, "starting\nbad setting\n")
	return err
}

// say makes a component write a line.
func (f *fakeDocker) say(name, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.running(name)
	at := time.Now()
	if n := len(c.lines); n > 0 && !at.After(c.lines[n-1].Time) {
		at = c.lines[n-1].Time.Add(1)
	}
	c.lines = append(c.lines, docker.LogLine{Time: at, Text: text})
	close(f.spoke)
	f.spoke = make(chan struct{})
}

func (s *session) Follow(ctx context.Context, id string, since time.Time, f func(docker.LogLine)) error {
	for {
		s.mu.Lock()
		c, spoke := s.containers[id], s.spoke
		var lines []docker.LogLine
		over, running := s.down || s.isDead(), false
		if c != nil {
			running = c.Running()
			for _, l := range c.lines {
				if !l.Time.Before(since) {
					lines = append(lines, l)
					since = l.Time.Add(1)
				}
			}
		}
		s.mu.Unlock()
		switch {
		case over:
			return errors.New("connection lost")
		case c == nil:
			return notFound("container")
		}
		if len(lines) > 0 {
			time.Sleep(s.readTime)
			s.mu.Lock()
			c = s.containers[id]
			s.mu.Unlock()
			if c == nil {
				return notFound("container")
			}
		}
		if len(lines) > 0 {
			s.maybePanic("follow")
		}
		for _, l := range lines {
			f(l)
		}
		if !running {
			return nil
		}
		select {
		case <-spoke:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *session) Networks(_ context.Context, label string) (out []docker.Network, err error) {
	return out, s.look(func() error {
		for _, name := range slices.Sorted(maps.Keys(s.networks)) {
			if n := s.networks[name]; n.Labels[label] != "" {
				out = append(out, n)
			}
		}
		return nil
	})
}

func (s *session) CreateNetwork(_ context.Context, cfg *docker.NetworkConfig) error {
	s.mu.Lock()
	hang := s.netCreateHangs
	if hang != nil {
		s.netCreating++
	}
	s.mu.Unlock()
	if hang != nil {
		<-hang
	}
	return s.change(func() error {
		if s.noNetwork != "" {
			return errors.New(s.noNetwork)
		}
		if s.networks[cfg.Name].ID != "" {
			return &docker.Error{Status: http.StatusConflict, Message: "network exists"}
		}
		if a := cfg.Labels[labelAfter]; a != "" && s.running(a) == nil {
			s.bad("network %s created without %s", cfg.Name, a)
		}
		s.did("network %s", cfg.Name)
		s.networks[cfg.Name] = docker.Network{ID: "id-" + cfg.Name, Name: cfg.Name, Labels: cfg.Labels}
		if b := cfg.Options["com.docker.network.bridge.name"]; b != "" {
			s.bridges[cfg.Name] = b
		}
		return nil
	})
}

func (s *session) RemoveNetwork(_ context.Context, id string) error {
	s.mu.Lock()
	hang := s.netRemoveHangs
	if hang != nil {
		s.netRemoving++
	}
	s.mu.Unlock()
	if hang != nil {
		<-hang
	}
	return s.change(func() error {
		name := strings.TrimPrefix(id, "id-")
		n := s.networks[name]
		for _, c := range s.containers {
			var m meta
			if err := jsonUnmarshal(c.Labels[labelMeta], &m); err == nil && slices.Contains(m.Networks, name) {
				s.bad("removed network %s, which %s is made with", name, c.Labels[labelComponent])
			}
		}
		if n.ID != "" && n.Labels[labelNetwork] == "" {
			s.bad("removed network %s, which is not ours", name)
		}
		if a := n.Labels[labelAfter]; a != "" && s.running(a) == nil {
			s.bad("network %s removed without %s", name, a)
		}
		s.did("remove network %s", name)
		delete(s.networks, name)
		delete(s.bridges, name)
		return nil
	})
}

func (s *session) Volumes(_ context.Context, label string) (out []docker.Volume, err error) {
	return out, s.look(func() error {
		key, value, exact := strings.Cut(label, "=")
		for _, name := range slices.Sorted(maps.Keys(s.volumes)) {
			v := s.volumes[name]
			if got, ok := v.Labels[key]; ok && (!exact || got == value) {
				out = append(out, v)
			}
		}
		return nil
	})
}

func (s *session) CreateVolume(_ context.Context, in docker.Volume) (v docker.Volume, err error) {
	return v, s.change(func() error {
		if _, ok := s.volumes[in.Name]; !ok {
			in.Driver = cmp.Or(in.Driver, "local")
			s.volumes[in.Name] = in
		}
		v = s.volumes[in.Name]
		return nil
	})
}

func (s *session) RemoveVolume(_ context.Context, name string) error {
	return s.change(func() error {
		if s.volumes[name].Labels[labelVolume] == "" {
			s.bad("removed volume %s, which is not ours", name)
		}
		if s.volumeUsed(name) {
			return &docker.Error{Status: http.StatusConflict, Message: "volume is in use"}
		}
		delete(s.volumes, name)
		return nil
	})
}

// volumeUsed reports whether a container mounts the volume.
func (s *session) volumeUsed(name string) bool {
	for _, c := range s.containers {
		if c.cfg == nil {
			continue
		}
		for _, m := range c.cfg.HostConfig.Mounts {
			if m.Type == "volume" && m.Source == name {
				return true
			}
		}
	}
	return false
}

func (s *session) Watch(ctx context.Context, _ string, f func(docker.Event)) error {
	s.maybePanic("watch")
	s.mu.Lock()
	s.n++
	id := s.n
	s.watchers[id] = f
	s.mu.Unlock()
	f(docker.Event{})
	<-ctx.Done()
	s.mu.Lock()
	delete(s.watchers, id)
	s.mu.Unlock()
	return ctx.Err()
}
