package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/agent/dockerproxy"
	"github.com/htcondor/htc-fleet/internal/docker"
	"github.com/htcondor/htc-fleet/internal/panics"
	"github.com/htcondor/htc-fleet/release"
)

const (
	// healthyAfter is how long every component of a new release must run
	// without exiting before the release counts as good. A broken image or
	// configuration makes a daemon exit within seconds.
	healthyAfter = time.Minute
	// maxFailures of one component during that time condemn the release. One
	// failure may be chance.
	maxFailures = 3
	// pauseGrace is the longest the owner waits for jobs to leave.
	pauseGrace = time.Minute
	// promptStop is the longest a component may take to exit when the owner,
	// or the system shutting down, is waiting.
	promptStop = 10 * time.Second

	idlePoll  = 5 * time.Second
	execLimit = time.Minute
	stepLimit = 30 * time.Second // between looks when nothing happens
)

// dockerAPI is what the engine needs of Docker.
type dockerAPI interface {
	Info(ctx context.Context) (docker.Info, error)
	HasImage(ctx context.Context, ref string) (bool, error)
	Pull(ctx context.Context, ref string) error
	RemoveImage(ctx context.Context, ref string) error
	Containers(ctx context.Context, label string) ([]docker.Container, error)
	Create(ctx context.Context, name string, cfg *docker.ContainerConfig) (string, error)
	Start(ctx context.Context, id string) error
	Stop(ctx context.Context, id string, timeout time.Duration) error
	Remove(ctx context.Context, id string) error
	Exec(ctx context.Context, id string, cmd []string) (int, string, error)
	Logs(ctx context.Context, id string, lines int, follow bool, w io.Writer) error
	Networks(ctx context.Context, label string) ([]docker.Network, error)
	CreateNetwork(ctx context.Context, cfg *docker.NetworkConfig) error
	RemoveNetwork(ctx context.Context, id string) error
	Volumes(ctx context.Context, label string) ([]docker.Volume, error)
	CreateVolume(ctx context.Context, v docker.Volume) (docker.Volume, error)
	RemoveVolume(ctx context.Context, name string) error
	Follow(ctx context.Context, id string, since time.Time, f func(docker.LogLine)) error
	Watch(ctx context.Context, label string, f func(docker.Event)) error
}

// goal is what the engine works toward at the moment.
type goal struct {
	key  string // a change cancels work in progress
	plan *plan  // nil to run nothing
	// trial says that plan has not proven itself yet.
	trial bool
	// grace limits how long to wait for components to drain, from the moment
	// the goal was set. Negative means their own limits alone.
	grace time.Duration
	// prompt shortens the time that components get to exit.
	prompt bool
	why    string // for people: why nothing runs
}

// box is a container of ours.
type box struct {
	docker.Container
	name string // the component
	spec string
	meta meta
}

// record is what is known of a container beyond what Docker says. It is kept
// in a file, so that a restart of this program changes nothing.
type record struct {
	Container string     `json:"container"`
	Files     string     `json:"files,omitempty"` // hash of the reloadable files it has
	Token     string     `json:"token,omitempty"` // hash of the pool token it has
	Drain     *time.Time `json:"drain,omitempty"` // when draining began
	Drained   bool       `json:"drained,omitempty"`
	Leaving   bool       `json:"leaving,omitempty"` // this program is removing it
	// NoGPUs: the component asks for the GPUs, and was made without them, as
	// the host had none.
	NoGPUs bool `json:"no_gpus,omitempty"`
	// NoDockerJobs: the component has docker_jobs, and was made without its
	// socket for jobs, as Docker was older than jobsDocker.
	NoDockerJobs bool `json:"no_docker_jobs,omitempty"`
	// Stopped: htc-zygote stop-jobs stopped it, so its exit is not its
	// failure.
	Stopped bool `json:"stopped,omitempty"`

	// Report is the last report of the container, from ReportAt.
	Report   *release.Report `json:"report,omitempty"`
	ReportAt time.Time       `json:"report_at,omitzero"`

	reportErr   string    // why the last report failed
	reportTried time.Time // when the last report began
	name        string    // the component's, once it reports
	unsaved     bool      // a report since the record was last saved
	savedAt     time.Time // when it was last saved for a report
	seen        time.Time // running since, as far as this program saw
	counted     bool      // its exit is
	box         *box      // as last seen, once this program is done making it
}

// trouble counts failures of one component or network.
type trouble struct {
	n    int
	next time.Time
	err  string
}

// work is something slow that goes on while the engine looks after the rest.
type work struct {
	what      string
	cancel    context.CancelFunc
	abandoned bool // the goal has changed since
	// driver is the component that provides the driver of a network being
	// made, if that is the work.
	driver string
}

// engine makes Docker match what is wanted. Each step compares the two and
// starts whatever is needed next, so that it does not matter whether the step
// before was finished, cancelled or cut off by a crash.
type engine struct {
	cfg     *Config
	docker  dockerAPI
	fleet   *fleet
	store   *store
	offline *offline
	files   *shared
	log     *slog.Logger
	trail   *trail
	// collector reads the logs of the components, unless the owner forbids it.
	collector *collector
	// iso keeps the isolation of the releases that have it.
	iso *isoGuard
	// jobs serves the Docker sockets of components with docker_jobs.
	jobs    jobSockets
	program *Program
	// loadProfile loads an AppArmor profile and returns its name.
	loadProfile func(ctx context.Context, component, text string) (string, error)
	// hasGPU says whether components that ask for the GPUs get them; gpus is
	// what it said at the start of the step.
	hasGPU  func() bool
	gpus    bool
	publish func(report)
	// heard is told of each report of a container.
	heard func(*box, *release.Report)
	// panics spaces out the reports of panics in the engine's other
	// goroutines.
	panics panics.Limiter
	// held keeps the components that run jobs stopped, since the agent kept
	// ending without a clean exit; holdWhy says so. began is when this run
	// began.
	held    *held
	holdWhy string
	began   time.Time
	// makePlan is makePlan, or what tests have in its place.
	makePlan func(d *api.Desired, trust *release.Trust, allow *Policy, epochs map[string]int, platform, kind string) (*plan, error)

	// keys is what the machine trusts to sign releases.
	keys *keyring

	wakeup  chan struct{}
	results chan func()
	ended   chan struct{}

	// The rest belongs to the goroutine in run.
	// trust is what keys trusted at the last step; effect says what it
	// accepted, and learned are the desired states whose endorsements keys
	// has taken.
	trust     *release.Trust
	effect    string
	learned   map[*api.Desired]bool
	plans     map[*api.Desired]planned
	goal      goal
	goalAt    time.Time
	stopping  bool
	busy      map[string]*work // by what it is about
	records   map[string]*record
	leaving   map[string]time.Time // containers that this program stopped or removed
	looked    bool                 // at Docker, at least once
	troubles  map[string]*trouble
	since     map[string]api.ComponentStatus // last reported, for Since
	prepared  string                         // key of the plan whose images and token are here
	prepare   trouble
	preparing string // key of the plan that prepare is about
	info      *docker.Info
	tokens    tokenKeeper
	replaced  bool // a new version of this program is in place
	// isolating are the plans whose isolation is kept, the goal's first.
	isolating []*plan
}

type planned struct {
	plan *plan
	err  error
}

// report is the engine's view after a step.
type report struct {
	status api.Status
	goal   goal
	docker string // why Docker cannot be used
	// isolation is why the isolation of the release's networks is not in
	// place.
	isolation string
	limit     time.Duration
	empty     bool // nothing of ours runs
	activity  Activity
}

func newEngine(cfg *Config, d dockerAPI, f *fleet, st *store, off *offline, files *shared, log *slog.Logger, trail *trail) *engine {
	e := &engine{
		cfg: cfg, docker: d, fleet: f, store: st, offline: off, files: files, log: log, trail: trail,
		program: &Program{mode: api.SelfUpdateOff}, loadProfile: noProfiles, hasGPU: hostHasGPU, publish: func(report) {}, heard: func(*box, *release.Report) {},
		wakeup: make(chan struct{}, 1), results: make(chan func()), ended: make(chan struct{}),
		plans: map[*api.Desired]planned{}, busy: map[string]*work{}, records: map[string]*record{},
		leaving:  map[string]time.Time{},
		troubles: map[string]*trouble{}, since: map[string]api.ComponentStatus{},
		tokens: openTokens(cfg.stateDir), makePlan: makePlan, keys: openKeyring(cfg, log), learned: map[*api.Desired]bool{},
	}
	e.jobs = dockerproxy.New(DockerSocket, filepath.Join(cfg.runDir, "docker"), log, nil)
	e.iso = newIsoGuard(files, log, e.wake)
	return e
}

// do runs f on the engine's goroutine.
func (e *engine) do(ctx context.Context, f func()) {
	select {
	case e.results <- f:
	case <-ctx.Done():
	case <-e.ended:
	}
}

// wake makes the engine look again soon.
func (e *engine) wake() {
	select {
	case e.wakeup <- struct{}{}:
	default:
	}
}

// run works until ctx ends, then stops every component before it returns. If
// leave is closed instead, it returns at once and leaves them running.
func (e *engine) run(ctx context.Context, leave <-chan struct{}) {
	work, cancel := context.WithCancel(context.WithoutCancel(ctx))
	isolating := make(chan struct{})
	defer func() {
		cancel()
		<-isolating // nothing of the isolation changes once this returns
	}()
	defer close(e.ended)
	e.began = time.Now()
	defer e.saveReports()
	e.countStart()
	go e.watch(work)
	go func() {
		defer close(isolating)
		e.iso.run(work)
	}()
	ending := ctx.Done()
	var giveUp <-chan time.Time
	for {
		next, r := e.step(work)
		e.publish(r)
		if e.stopping && r.empty {
			return
		}
		timer := time.NewTimer(next)
		select {
		case <-ending:
			e.log.Info("stopping everything")
			e.stopping, ending = true, nil
			giveUp = time.After(45 * time.Second)
		case <-leave:
			return
		case <-giveUp:
			e.log.Error("gave up waiting for containers to stop")
			return
		case <-e.wakeup:
		case f := <-e.results:
			f()
			if e.replaced {
				return // before anything else is begun
			}
		case <-timer.C:
		}
		timer.Stop()
	}
}

// countStart condemns a release during whose trial this program keeps dying,
// which happens if the release brings the machine down.
func (e *engine) countStart() {
	s := e.store.get()
	if s.Trial == nil {
		return
	}
	e.save(func(s *State) {
		t := *s.Trial
		t.Starts++
		s.Trial = &t
	})
	if s.Trial.Starts+1 >= maxFailures && s.Good != nil {
		e.giveUpOn(s.Trial.Key, "this machine or its agent restarted repeatedly while starting the release")
	}
}

// watch follows Docker's events. A panic is a lost connection.
func (e *engine) watch(ctx context.Context) {
	for {
		err := panics.Catch("following Docker's events", func() error {
			return e.docker.Watch(ctx, labelComponent, func(ev docker.Event) {
				switch ev.Action {
				case "", "start", "die", "destroy":
					e.wake()
				default:
					e.do(ctx, func() { e.noticed(ev) })
				}
			})
		})
		if ctx.Err() != nil {
			return
		}
		e.panics.Log(e.log, err)
		e.log.Warn("lost the connection to Docker", "error", err)
		e.do(ctx, e.forgetDocker)
		e.wake()
		if !sleep(ctx, 5*time.Second) {
			return
		}
	}
}

// noticed records what somebody else did to a container of ours.
func (e *engine) noticed(ev docker.Event) {
	rec := e.records[ev.ID]
	if rec == nil || rec.box == nil {
		return
	}
	if what := e.altered(ev, rec.box); what != "" {
		e.log.Warn("somebody else changed a container", "component", rec.box.name, "what", what)
		e.trail.component(auditComponentAltered, rec.box, what)
	}
}

func (e *engine) save(f func(*State)) {
	if err := e.store.update(f); err != nil {
		e.log.Error("could not save the state", "error", err)
	}
}

// planFor verifies a desired state once and remembers the outcome.
func (e *engine) planFor(d *api.Desired, s *State) (*plan, error) {
	if known, ok := e.plans[d]; ok {
		return known.plan, known.err
	}
	var p *plan
	// A release that this program cannot read is refused, even if it panics.
	err := panics.Catch("reading a release", func() (err error) {
		p, err = e.makePlan(d, e.trust, e.cfg.Allow, s.Epochs, e.cfg.hostPlatform(), e.cfg.hostKind())
		return err
	})
	e.panics.Log(e.log, err)
	for old := range e.plans {
		if old != s.Desired && old != s.Good {
			delete(e.plans, old)
		}
	}
	e.plans[d] = planned{p, err}
	if err != nil {
		e.log.Error("release refused", "generation", d.Generation, "error", err)
	}
	if d == s.Desired {
		e.trail.verdict(d, p, err)
	}
	return p, err
}

// learn takes the endorsements that the service sent, and forgets the
// verdicts on releases if what the machine trusts has changed, also by the
// passing of time.
func (e *engine) learn(s *State) {
	now := time.Now()
	for _, d := range []*api.Desired{s.Desired, s.Good} {
		if d == nil || e.learned[d] {
			continue
		}
		e.learned[d] = true
		changed, err := e.keys.take(d.Endorsements, now)
		if err != nil {
			e.log.Warn("some endorsements of release keys were not taken", "generation", d.Generation, "error", err)
		}
		for _, en := range changed {
			e.trail.endorsement(en)
		}
	}
	for d := range e.learned {
		if d != s.Desired && d != s.Good {
			delete(e.learned, d)
		}
	}
	e.trust = e.keys.at(now)
	if effect := e.trust.Effect(); effect != e.effect {
		e.effect = effect
		clear(e.plans)
	}
}

// decision is what the stored state leads to.
type decision struct {
	goal       goal
	active     bool   // something runs or is about to
	want       *plan  // what the service asks for, if it may run
	fallback   *plan  // what ran well before
	refused    string // why want is not it
	rolledBack bool
	limit      time.Duration
}

func (e *engine) decide(s *State) (d decision) {
	e.learn(s)
	if s.Desired != nil && s.Desired.Release != nil {
		var err error
		if d.want, err = e.planFor(s.Desired, s); err != nil {
			d.refused = err.Error()
		}
	}
	if s.Good != nil && s.Good.Release != nil {
		d.fallback, _ = e.planFor(s.Good, s)
	}
	run := d.want
	if run == nil {
		run = d.fallback
	}
	if run != nil {
		d.limit = run.offlineLimit()
	}
	away, err := e.offline.time()
	if err != nil {
		e.log.Error("could not save the time offline", "error", err)
	}
	stop := func(key, why string, grace time.Duration, prompt bool) decision {
		d.goal = goal{key: key, why: why, grace: grace, prompt: prompt}
		return d
	}
	switch {
	case e.stopping:
		return stop("stopping", "the agent is stopping", 0, true)
	case s.Revoked:
		return stop("revoked", "the service has removed this machine", 0, true)
	case s.Paused:
		return stop("paused", "paused by the owner", pauseGrace, true)
	case s.Desired == nil || s.Desired.Release == nil:
		return stop("nothing", "nothing has been assigned to this machine", -1, false)
	case s.Desired.Suspended:
		return stop("suspended", "suspended by the service", -1, false)
	case run == nil:
		return stop("refused", "the assigned release cannot be used", -1, false)
	case away > d.limit:
		return stop("offline", "the service has been out of reach for too long", -1, false)
	}
	d.active = true
	switch known := d.fallback != nil; {
	case d.want == nil:
		d.goal = goal{key: run.key, plan: run, grace: -1}
	case known && d.want.key == d.fallback.key:
		d.goal = goal{key: run.key, plan: run, grace: -1}
	case s.Failed != nil && s.Failed.Key == d.want.key && known:
		d.refused, d.rolledBack = s.Failed.Reason, true
		// Jobs that the failed release took in its few minutes get one more.
		d.goal = goal{key: "back to " + d.fallback.key, plan: d.fallback, grace: time.Minute}
	case s.Trial != nil && s.Trial.Key == d.want.key:
		d.goal = goal{key: run.key, plan: run, trial: true, grace: -1}
	case known:
		d.goal = goal{key: d.fallback.key, plan: d.fallback, grace: -1}
	default:
		d.goal = goal{key: "nothing before " + d.want.key, why: "getting the release ready", grace: -1}
	}
	return d
}

func (e *engine) setGoal(g goal) {
	if g.key != e.goal.key {
		e.log.Info("new goal", "run", g.plan != nil, "why", g.why, "trial", g.trial)
		for _, w := range e.busy {
			w.abandoned = true
			w.cancel()
		}
		e.troubles = map[string]*trouble{}
		e.goalAt = time.Now()
	}
	e.goal = g
}

// working reports whether anything is busy apart from reports, which may hang
// for as long as their container runs and change nothing.
func (e *engine) working() bool {
	for _, w := range e.busy {
		if w.what != "report" {
			return true
		}
	}
	return false
}

// start runs f on the side. Until it is done and its outcome dealt with, about
// counts as busy. If f panics, that is its error.
func (e *engine) start(ctx context.Context, about, what string, limit time.Duration, f func(context.Context) error, done func(error)) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	w := &work{what: what, cancel: cancel}
	if what == "stop" || what == "update" || what == "report" {
		w.cancel = func() {} // wanted whatever the goal; Docker would not stop a report
	}
	e.busy[about] = w
	go func() {
		err := panics.Catch("working on "+about, func() error { return f(ctx) })
		e.panics.Log(e.log, err)
		cancelled := errors.Is(ctx.Err(), context.Canceled)
		cancel()
		select {
		case e.results <- func() {
			delete(e.busy, about)
			if !cancelled {
				done(err)
			}
		}:
		case <-e.ended:
		}
	}()
}

// step looks at everything once and returns how long to wait before the next
// look if nothing else happens.
func (e *engine) step(ctx context.Context) (time.Duration, report) {
	s := e.store.get()
	d := e.decide(&s)
	e.setGoal(d.goal)
	e.gpus = e.hasGPU()
	r := report{goal: d.goal, limit: d.limit}
	r.isolation, _ = e.iso.trouble()
	r.status = api.Status{
		Generation: s.Applied, Refused: d.refused, RolledBack: d.rolledBack, OwnerPaused: s.Paused,
		SelfUpdate: e.selfUpdate(&s), UpdateError: e.program.err, SendsLogs: e.cfg.sendsLogs(), ReleaseFormats: release.Formats,
		ReleaseFeatures: release.Features, InstallProblem: e.program.Notice, Updated: s.Updated,
		PackageUpdates: e.program.Installer != nil,
	}
	if e.program.err != "" {
		r.status.UpdateDigest = e.program.about
	}
	look := &view{next: stepLimit}
	if s.Revoked && e.tokens.current != nil {
		if err := e.tokens.forget(); err != nil {
			e.log.Error("could not delete the pool token", "error", err)
		}
	}
	e.keepToken(ctx, &d, look)
	boxes, nets, err := e.observe(ctx)
	if err != nil {
		r.docker = err.Error()
		r.status.Components = e.statuses(&d, look, r.docker)
		r.activity = e.activity(&s, &r, look)
		return 5 * time.Second, r
	}
	look.boxes, look.nets = boxes, nets
	e.serveJobs(boxes)
	e.collector.watch(boxes)
	e.removeOrphans(ctx, &s, look)
	e.retire(ctx, look)
	if msg := e.getReady(ctx, &d, look); msg != "" {
		r.status.Refused = msg
	}
	e.isolate(&d, look)
	e.holdWhy = e.release(look)
	if e.goal.plan != nil {
		e.ensure(ctx, look)
		e.judge(ctx, &d, &s, look)
	} else if len(boxes) == 0 && s.Desired != nil && d.refused == "" && !s.Paused && !e.stopping &&
		(s.Desired.Release == nil || s.Desired.Suspended) {
		e.applied(&s)
		if s.Desired.Release == nil && s.Good != nil {
			e.save(func(s *State) { s.Good = nil })
		}
	}
	r.status.UpdateError = e.keepCurrent(ctx, &d, &s, look)
	r.status.UpdateDigest = ""
	if r.status.UpdateError != "" {
		r.status.UpdateDigest = s.Desired.Update.Digest()
	}
	for _, b := range boxes {
		if b.Running() && e.goal.plan != nil {
			r.status.ReleaseDigest = e.goal.plan.digest
		}
	}
	r.empty = len(boxes) == 0 && len(look.orphans) == 0 && !e.working()
	if r.empty {
		if err := e.files.clear(); err != nil {
			e.log.Error("could not delete the files of components", "error", err)
		}
	}
	r.status.Components = e.statuses(&d, look, "")
	e.reports(ctx, look)
	r.activity = e.activity(&s, &r, look)
	return look.next, r
}

// view is what one step sees.
type view struct {
	boxes   []*box
	nets    []docker.Network
	orphans map[string]string // job label: why its containers are still there
	states  map[string]api.ComponentStatus
	next    time.Duration
}

// again asks for another look no later than after d.
func (v *view) again(d time.Duration) { v.next = min(v.next, max(d, 10*time.Millisecond)) }

func (v *view) box(name string) *box {
	i := slices.IndexFunc(v.boxes, func(b *box) bool { return b.name == name })
	if i < 0 {
		return nil
	}
	return v.boxes[i]
}

func (v *view) net(name string) *docker.Network {
	i := slices.IndexFunc(v.nets, func(n docker.Network) bool { return n.Name == name })
	if i < 0 {
		return nil
	}
	return &v.nets[i]
}

func (v *view) set(name, state, problem string) {
	if v.states == nil {
		v.states = map[string]api.ComponentStatus{}
	}
	v.states[name] = api.ComponentStatus{Name: name, State: state, Error: problem}
}

func (e *engine) observe(ctx context.Context) ([]*box, []docker.Network, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if e.info == nil {
		info, err := e.docker.Info(ctx)
		if err != nil {
			return nil, nil, err
		}
		e.info = &info
	}
	jobLabels, _ := e.jobLabelsAndNames()
	list, err := componentContainers(ctx, e.docker, jobLabels, e.log)
	if err != nil {
		e.forgetDocker()
		return nil, nil, err
	}
	nets, err := e.docker.Networks(ctx, labelNetwork)
	if err != nil {
		return nil, nil, err
	}
	var boxes []*box
	exists := map[string]bool{}
	for _, c := range list {
		b := &box{Container: c, name: c.Labels[labelComponent], spec: c.Labels[labelSpec]}
		if err := json.Unmarshal([]byte(c.Labels[labelMeta]), &b.meta); err != nil {
			e.log.Warn("a container's label cannot be read", "container", c.Name, "error", err)
		}
		boxes = append(boxes, b)
		exists[c.ID] = true
		rec := e.record(b)
		if b.Running() && rec.seen.IsZero() {
			// Launchd starts a process again by itself, and that run's end
			// counts again.
			rec.seen, rec.counted = time.Now(), false
		}
		if w := e.busy[b.name]; w == nil || w.what != "start" {
			rec.box = b
		}
	}
	for id, rec := range e.records {
		if !exists[id] {
			if _, ours := e.leaving[id]; !ours && rec.box != nil {
				e.lost(rec.box, "while the agent ran")
			}
			delete(e.records, id)
		}
	}
	if !e.looked {
		e.looked = true
		for name, rec := range e.files.records() {
			if !exists[rec.Container] && !rec.Leaving {
				e.lost(&box{Container: docker.Container{ID: rec.Container}, name: name}, "while the agent did not run")
			}
		}
	}
	for id, at := range e.leaving {
		if time.Since(at) > time.Hour { // Docker has long since told everything about it
			delete(e.leaving, id)
		}
	}
	return boxes, nets, nil
}

func (e *engine) lost(b *box, when string) {
	e.log.Warn("somebody else removed a container", "component", b.name)
	e.trail.component(auditComponentRemoved, b, "somebody else removed it "+when)
}

// leave notes that this program is about to stop or remove a container.
func (e *engine) leave(b *box) {
	e.leaving[b.ID] = time.Now()
	if !release.ValidName(b.name) {
		return // it has no record
	}
	rec := e.record(b)
	rec.Leaving = true
	if err := e.files.saveRecord(b.name, rec); err != nil {
		e.log.Error("could not save that a container goes", "component", b.name, "error", err)
	}
}

// record returns what is known about a container.
func (e *engine) record(b *box) *record {
	rec := e.records[b.ID]
	if rec == nil {
		rec = e.files.record(b.name)
		if rec.Container != b.ID {
			rec = &record{Container: b.ID}
		}
		rec.counted = rec.Stopped // stop-jobs did it
		e.records[b.ID] = rec
	}
	return rec
}

// removeOrphans removes the containers that a component started, whenever that
// component is not running. Nothing else would: they go on without it.
func (e *engine) removeOrphans(ctx context.Context, s *State, v *view) {
	v.orphans = map[string]string{}
	for _, label := range s.JobLabels {
		if e.startingOwner(label) {
			continue // what it starts now is not left over
		}
		owned := slices.ContainsFunc(v.boxes, func(b *box) bool { return b.Running() && b.meta.JobLabel == label })
		if owned {
			continue
		}
		n, err := removeLabelled(ctx, e.docker, label)
		if n > 0 {
			e.log.Info("removed containers left by jobs", "label", label, "count", n)
			e.trail.record(auditJobsRemoved, audit.AppEvent{Subject: label, Details: map[string]any{"Count": n}})
		}
		if err != nil {
			e.log.Error("could not remove containers left by jobs", "label", label, "error", err)
			v.orphans[label] = err.Error()
			v.again(5 * time.Second)
			continue
		}
		// Nothing is left with a label that the goal does not use either. A
		// component that uses it again records it before it starts.
		if !e.plansLabel(label) {
			if err := removeBindVolumes(ctx, e.docker, label, nil); err != nil {
				e.log.Error("could not remove the volumes of binds for jobs", "label", label, "error", err)
				v.again(5 * time.Second)
				continue
			}
			if err := e.store.update(func(s *State) {
				s.JobLabels = slices.DeleteFunc(s.JobLabels, func(l string) bool { return l == label })
			}); err != nil {
				e.log.Error("could not forget a job label", "label", label, "error", err)
			}
		}
	}
}

// plansLabel reports whether a component of the goal uses a job label.
func (e *engine) plansLabel(label string) bool {
	if e.goal.plan == nil {
		return false
	}
	for _, p := range e.goal.plan.parts {
		if p.c.JobLabel == label {
			return true
		}
	}
	return false
}

// startingOwner reports whether the component that uses a job label is being
// started. That is only done when nothing is left over.
func (e *engine) startingOwner(label string) bool {
	if e.goal.plan == nil {
		return false
	}
	for name, p := range e.goal.plan.parts {
		if w := e.busy[name]; p.c.JobLabel == label && w != nil && w.what == "start" {
			return true
		}
	}
	return false
}

// removeLabelled removes every container with a label, except our own. A
// container with a label of KEY=VALUE is a job's, whatever else its labels
// say, as Docker gives a container the labels of its image.
func removeLabelled(ctx context.Context, d dockerAPI, label string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	list, err := d.Containers(ctx, label)
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, c := range list {
		if c.Labels[labelComponent] != "" && !isJob(c.Labels, []string{label}) {
			continue
		}
		if err := d.Remove(ctx, c.ID); err != nil {
			errs = append(errs, err)
		} else {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// keep reports whether a container is as the goal wants it.
func (e *engine) keep(b *box) bool {
	if e.goal.plan == nil {
		return false
	}
	p := e.goal.plan.parts[b.name]
	// A component that was told to drain takes no more work, so it is replaced
	// even if it is wanted again.
	return p != nil && p.hash == b.spec && e.record(b).Drain == nil && !e.lacksGPUs(b) && !e.otherDockerJobs(b, p) && !e.holds(&b.meta)
}

// otherDockerJobs reports whether a container of a component with
// docker_jobs was made without its socket for jobs, which Docker can serve
// now, as after Docker was updated, or with it, which Docker can no longer
// serve, as after it was downgraded.
func (e *engine) otherDockerJobs(b *box, p *part) bool {
	return e.info != nil && p.c.DockerJobs != nil && e.info.AtLeast(jobsDocker) == e.record(b).NoDockerJobs
}

// forgetDocker forgets what Docker is, as after the connection to it was
// lost: it may come back as another version.
func (e *engine) forgetDocker() {
	e.info = nil
	if e.jobs != nil {
		e.jobs.Recheck()
	}
}

// lacksGPUs reports whether a container was made without the GPUs it asks
// for, which the host has now, as after its driver loaded late.
func (e *engine) lacksGPUs(b *box) bool {
	return e.gpus && e.record(b).NoGPUs
}

// retire removes the containers and networks that are not wanted as they are,
// each after whatever depends on it.
func (e *engine) retire(ctx context.Context, v *view) {
	for _, n := range v.nets {
		if e.goal.plan != nil && e.goal.plan.networks[n.Name] == n.Labels[labelNetwork] {
			continue
		}
		about := "network " + n.Name
		used := e.abandoning() || slices.ContainsFunc(v.boxes, func(b *box) bool { return slices.Contains(b.meta.Networks, n.Name) })
		t := e.troubles["removing "+about]
		if used || e.busy[about] != nil || t != nil && time.Now().Before(t.next) || e.driverComing(n, v) {
			continue
		}
		e.log.Info("removing network", "network", n.Name)
		e.start(ctx, about, "remove", time.Minute, func(ctx context.Context) error {
			return e.docker.RemoveNetwork(ctx, n.ID)
		}, func(err error) { e.failed("removing "+about, err) })
	}
	for _, b := range v.boxes {
		if e.keep(b) {
			continue
		}
		t := e.troubles["removing "+b.name]
		switch w := e.busy[b.name]; {
		case w != nil && w.what == "stop":
			v.set(b.name, "draining", "")
			continue
		case w != nil:
			v.set(b.name, "draining", "")
			e.watchDeadline(b, v)
			continue
		case t != nil && time.Now().Before(t.next):
			v.set(b.name, "draining", t.err)
			v.again(time.Until(t.next))
			continue
		case !b.Running():
			e.remove(ctx, b)
			continue
		case e.needed(b, v):
			v.set(b.name, "draining", "")
			v.again(idlePoll)
			continue
		}
		v.set(b.name, "draining", "")
		e.drain(ctx, b, v)
	}
}

// driverComing reports whether the component that provides a network's driver
// is not running but the goal will start it. The network waits for it: Docker
// needs the driver to remove the network. It waits only if the goal's network
// of that name, if any, comes after the same component: a component that
// needed the new network would otherwise wait for the old one to go.
func (e *engine) driverComing(n docker.Network, v *view) bool {
	a := n.Labels[labelAfter]
	if a == "" || e.goal.plan == nil || e.goal.plan.parts[a] == nil {
		return false
	}
	for _, g := range e.goal.plan.rel.Networks {
		if g.Name == n.Name && g.After != a {
			return false
		}
	}
	b := v.box(a)
	return b == nil || !b.Running()
}

// abandoning reports whether a start that the goal no longer wants has yet to
// end. Its container may not be there to be seen, and needs what it needs.
func (e *engine) abandoning() bool {
	for _, w := range e.busy {
		if w.what == "start" && w.abandoned {
			return true
		}
	}
	return false
}

// needed reports whether something that depends on b still has to go first.
func (e *engine) needed(b *box, v *view) bool {
	if e.abandoning() {
		return true
	}
	for _, other := range v.boxes {
		if other != b && slices.Contains(other.meta.After, b.name) {
			return true
		}
	}
	// A network being made is not there to be seen yet, but Docker needs its
	// driver to make it and to remove it.
	for _, w := range e.busy {
		if w.driver != "" && w.driver == b.name {
			return true
		}
	}
	for _, n := range v.nets {
		if n.Labels[labelAfter] != b.name {
			continue
		}
		// A driver that cannot remove its network must not stay for ever.
		if t := e.troubles["removing network "+n.Name]; t == nil || t.n < maxFailures {
			return true
		}
	}
	return false
}

func (e *engine) remove(ctx context.Context, b *box) {
	e.log.Info("removing container", "component", b.name, "state", b.State)
	e.leave(b)
	why := fmt.Sprintf("it had exited with status %d", b.ExitCode)
	e.start(ctx, b.name, "stop", time.Minute, func(ctx context.Context) error {
		return e.discard(ctx, b, why)
	}, func(err error) { e.failed("removing "+b.name, err) })
}

// drainLeft returns how much longer a container may take to drain.
func (e *engine) drainLeft(b *box) time.Duration {
	left := time.Duration(b.meta.DrainLimit) * time.Second
	if rec := e.record(b); rec.Drain != nil {
		left -= time.Since(*rec.Drain)
	}
	return min(left, e.graceLeft())
}

// graceLeft returns how much longer anything at all may take to drain.
func (e *engine) graceLeft() time.Duration {
	if e.goal.grace < 0 {
		return 1000 * time.Hour
	}
	return e.goal.grace - time.Since(e.goalAt)
}

// watchDeadline cuts short a command that runs past the time to drain.
func (e *engine) watchDeadline(b *box, v *view) {
	if left := e.graceLeft(); left > 0 {
		v.again(left)
	} else {
		e.busy[b.name].cancel()
	}
}

// drain takes the next step in stopping a container: its drain command, then
// waiting until it is idle, then the stop itself.
func (e *engine) drain(ctx context.Context, b *box, v *view) {
	rec := e.record(b)
	drains := len(b.meta.Drain) > 0 || len(b.meta.Idle) > 0
	left := e.drainLeft(b)
	if !drains || e.holds(&b.meta) || left <= 0 && (rec.Drain != nil || e.goal.grace == 0) {
		e.stop(ctx, b)
		return
	}
	if rec.Drain == nil {
		now := time.Now()
		rec.Drain = &now
		if err := e.files.saveRecord(b.name, rec); err != nil {
			e.log.Error("could not save the drain time", "component", b.name, "error", err)
		}
		e.log.Info("draining", "component", b.name)
		e.trail.draining(b, e.why(), left)
	}
	if len(b.meta.Drain) > 0 && !rec.Drained {
		e.start(ctx, b.name, "drain", execLimit, func(ctx context.Context) error {
			return e.exec(ctx, b, b.meta.Drain)
		}, func(err error) {
			if err != nil {
				e.log.Warn("the drain command failed", "component", b.name, "error", err)
			}
			rec.Drained = true
		})
		return
	}
	if len(b.meta.Idle) == 0 {
		e.stop(ctx, b)
		return
	}
	left = e.drainLeft(b)
	about := "idle " + b.name
	if t := e.troubles[about]; t != nil && time.Now().Before(t.next) {
		v.again(min(time.Until(t.next), left))
		return
	}
	e.start(ctx, b.name, "idle", min(execLimit, max(left, time.Second)), func(ctx context.Context) error {
		return e.exec(ctx, b, b.meta.Idle)
	}, func(err error) {
		if err == nil {
			e.log.Info("idle", "component", b.name)
			e.lastReport(ctx, b)
			return
		}
		e.troubles[about] = &trouble{next: time.Now().Add(idlePoll)}
	})
}

func (e *engine) stop(ctx context.Context, b *box) {
	timeout := b.meta.stopTimeout()
	if e.goal.prompt {
		timeout = min(timeout, promptStop)
	}
	e.log.Info("stopping", "component", b.name)
	e.leave(b)
	why := e.why()
	e.start(ctx, b.name, "stop", timeout+time.Minute, func(ctx context.Context) error {
		if err := e.docker.Stop(ctx, b.ID, timeout); err != nil && !docker.IsNotFound(err) {
			e.log.Warn("could not stop a container; removing it", "component", b.name, "error", err)
		}
		return e.discard(ctx, b, why)
	}, func(err error) { e.failed("removing "+b.name, err) })
}

// why says why the goal stops containers.
func (e *engine) why() string { return cmp.Or(e.goal.why, "to be replaced, or no longer needed") }

// discard removes a container and the files it was given.
func (e *engine) discard(ctx context.Context, b *box, why string) error {
	e.collector.finish(ctx, b)
	ignored, err := releaseDirs(ctx, e.docker, b, e.cfg.Allow)
	for _, dir := range ignored {
		e.log.Warn("not deleting a directory that this machine's settings do not let a process own", "component", b.name, "dir", dir)
	}
	if err != nil {
		return err
	}
	if err := e.docker.Remove(ctx, b.ID); err != nil {
		return err
	}
	if b.State != "created" {
		e.trail.component(auditComponentStopped, b, why)
	}
	return os.RemoveAll(e.files.component(b.name))
}

// exec runs a command in a container, and fails if the command does.
func (e *engine) exec(ctx context.Context, b *box, cmd []string) error {
	code, out, err := e.docker.Exec(ctx, b.ID, cmd)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("%s exited with status %d%s", cmd[0], code, lastLine(out))
	}
	return nil
}

// failed counts a failure, or clears the count if err is nil.
func (e *engine) failed(about string, err error) {
	if err == nil {
		delete(e.troubles, about)
		return
	}
	t := e.troubles[about]
	if t == nil {
		t = &trouble{}
		e.troubles[about] = t
	}
	t.n++
	t.err = err.Error()
	t.next = time.Now().Add(min(5*time.Second<<min(t.n-1, 10), 5*time.Minute))
	e.log.Warn("failed", "what", about, "times", t.n, "error", err)
	e.trail.record(auditComponentFailed, audit.AppEvent{Subject: about, Error: t.err, Details: map[string]any{"Times": t.n}})
}

// getReady downloads what a new release needs while the present one runs on.
// It returns why that has not worked.
func (e *engine) getReady(ctx context.Context, d *decision, v *view) string {
	w := e.busy["prepare"]
	wanted := d.active && d.want != nil && d.goal.plan != d.want && !d.rolledBack
	if !wanted {
		if w != nil {
			w.cancel()
		}
		return ""
	}
	p := d.want
	if e.preparing != p.key {
		e.preparing, e.prepared, e.prepare = p.key, "", trouble{}
	}
	if e.prepared == p.key && (!p.token || e.tokens.ready()) && e.busy["update"] == nil {
		e.log.Info("switching", "release", p.rel.Name, "version", p.rel.Version)
		e.trail.record(auditReleaseSwitched, audit.AppEvent{Subject: p.digest, Details: p.details()})
		e.save(func(s *State) { s.Trial = &Trial{Key: p.key} })
		v.again(0)
		return ""
	}
	problem := func() string {
		if e.prepare.err != "" {
			return "not yet: " + e.prepare.err
		}
		if e.prepared == p.key {
			return e.tokens.problem()
		}
		return ""
	}
	if w != nil && w.what != p.key {
		w.cancel() // for something no longer wanted
		return ""
	}
	if w != nil || e.prepared == p.key || e.busy["update"] != nil {
		return problem()
	}
	if wait := time.Until(e.prepare.next); wait > 0 {
		v.again(wait)
		return problem()
	}
	e.start(ctx, "prepare", p.key, 6*time.Hour, func(ctx context.Context) error {
		for _, image := range p.images {
			if err := e.pull(ctx, image); err != nil {
				return err
			}
		}
		return nil
	}, func(err error) {
		if err == nil {
			e.prepared, e.prepare = p.key, trouble{}
			return
		}
		e.prepare.n++
		e.prepare.err = err.Error()
		e.prepare.next = time.Now().Add((&backoff{n: e.prepare.n + 3, max: 10 * time.Minute}).next())
		e.log.Warn("could not get a release ready", "error", err)
	})
	return problem()
}

func (e *engine) pull(ctx context.Context, image string) error {
	ok, err := e.docker.HasImage(ctx, image)
	if ok || err != nil {
		return err
	}
	e.log.Info("downloading", "image", image)
	e.save(func(s *State) { s.Pulled = addOnce(s.Pulled, image) })
	if err := e.docker.Pull(ctx, image); err != nil {
		return fmt.Errorf("could not download %s: %w", image, err)
	}
	return nil
}

// isolate tells the isolator what to isolate: the isolation of the goal, and
// that of every other release whose containers still run, so that what drains
// keeps it. A running container belongs to the goal if the goal keeps it, and
// otherwise to each known plan that has it. If one belongs to none, or the
// containers of jobs could not all be removed, what was isolated stays so.
// The tables that the goal supersedes go only once nothing else runs.
func (e *engine) isolate(d *decision, v *view) {
	g := e.goal.plan
	var known []*plan
	for _, p := range append([]*plan{g, d.want, d.fallback}, e.isolating...) {
		if p != nil && !slices.ContainsFunc(known, func(q *plan) bool { return q.key == p.key }) {
			known = append(known, p)
		}
	}
	runs := map[string]bool{}
	unknown := len(v.orphans) > 0
	supersede := !unknown
	for _, b := range v.boxes {
		kept := e.keep(b)
		supersede = supersede && kept
		if !b.Running() {
			continue
		}
		if kept {
			runs[g.key] = true
			continue
		}
		found := false
		for _, p := range known {
			if part := p.parts[b.name]; part != nil && part.hash == b.spec {
				runs[p.key], found = true, true
			}
		}
		unknown = unknown || !found
	}
	var union []*plan
	for _, p := range known {
		if p.rel.Isolation != nil && (p == g || runs[p.key]) {
			union = append(union, p)
		}
	}
	if unknown {
		for _, p := range e.isolating {
			if !slices.ContainsFunc(union, func(q *plan) bool { return q.key == p.key }) {
				union = append(union, p)
			}
		}
	}
	e.isolating = union
	if len(union) == 0 {
		if !unknown {
			e.iso.set(nil)
		}
		return
	}
	want := &isolated{}
	if g != nil && g.rel.Isolation != nil {
		want.key, want.supersede = g.key, supersede
	}
	for _, p := range union {
		want.releases = append(want.releases, isolatedRelease{key: p.key, rel: p.rel})
	}
	for _, n := range e.cfg.Allow.Isolation.OpenNets {
		if prefix, err := netip.ParsePrefix(n); err == nil { // the policy was validated
			want.openNets = append(want.openNets, prefix)
		}
	}
	e.iso.set(want)
}

// isolated says whether the goal's networks may be used: the release has no
// isolation, or the kernel has rules with its zones. If not, it says why.
func (e *engine) isolated() (bool, string) {
	p := e.goal.plan
	if p == nil || p.rel.Isolation == nil {
		return true, ""
	}
	return e.iso.inEffect(p.key)
}

// isolationFailed says why the isolation of a new release has failed, if it
// has: it is not in effect, and something has been wrong without a break for
// isolationTrial since the release was tried, or this host cannot isolate at
// all.
func (e *engine) isolationFailed(v *view) string {
	if ok, _ := e.isolated(); ok {
		return ""
	}
	problem, impossible := e.iso.trouble()
	if problem == "" {
		return ""
	}
	from := e.goalAt
	if since := e.iso.troubledSince(); since.After(from) {
		from = since
	}
	if left := isolationTrial - time.Since(from); left > 0 && !impossible {
		v.again(left)
		return ""
	}
	return problem
}

// ensure moves every component of the goal one step closer to running.
func (e *engine) ensure(ctx context.Context, v *view) {
	p := e.goal.plan
	for _, n := range p.rel.Networks {
		e.ensureNetwork(ctx, &n, v)
	}
	for i := range p.rel.Components {
		e.ensureComponent(ctx, p.parts[p.rel.Components[i].Name], v)
	}
}

func (e *engine) ensureNetwork(ctx context.Context, n *release.Network, v *view) {
	about := "network " + n.Name
	if v.net(n.Name) != nil || e.busy[about] != nil {
		return
	}
	if ok, _ := e.isolated(); !ok {
		return
	}
	if n.After != "" && !e.serves(n.After, v) {
		return
	}
	if t := e.troubles[about]; t != nil && time.Now().Before(t.next) {
		v.again(time.Until(t.next))
		return
	}
	cfg := networkConfig(n, e.goal.plan.networks[n.Name])
	e.log.Info("creating network", "network", n.Name)
	e.start(ctx, about, "create", 2*time.Minute, func(ctx context.Context) error {
		// Docker would take over a bridge that exists.
		if bridge := n.Options["com.docker.network.bridge.name"]; bridge != "" {
			if _, err := net.InterfaceByName(bridge); err == nil {
				return fmt.Errorf("this machine has a network interface named %s already", bridge)
			}
		}
		err := e.docker.CreateNetwork(ctx, cfg)
		if docker.IsConflict(err) {
			err = fmt.Errorf("another network in Docker is named %s, and was not made by htc-zygote", n.Name)
		}
		return err
	}, func(err error) { e.failed(about, err) })
	e.busy[about].driver = n.After
}

func (e *engine) ensureComponent(ctx context.Context, p *part, v *view) {
	name := p.c.Name
	b := v.box(name)
	if b != nil && !e.keep(b) {
		return // on its way out, and reported so
	}
	if e.holds(&p.meta) {
		v.set(name, "waiting", e.holdWhy)
		return
	}
	if w := e.busy[name]; w != nil {
		state := "starting"
		if w.what == "reload" {
			state = "running"
		}
		v.set(name, state, "")
		return
	}
	t := e.troubles[name]
	problem, waiting := "", false
	if t != nil {
		problem, waiting = t.err, time.Now().Before(t.next)
	}
	if waiting {
		v.again(time.Until(t.next))
	}
	if b != nil && b.Running() {
		if !waiting {
			problem = "" // it has recovered
		}
		v.set(name, "running", problem)
		if !waiting {
			e.ensureFiles(ctx, p, b, v)
		}
		return
	}
	if b != nil && b.State != "created" && !e.record(b).counted {
		v.set(name, "failed", problem)
		e.countExit(ctx, b)
		return
	}
	if waiting {
		v.set(name, "failed", problem)
		return
	}
	if reason := e.waitsFor(p, v); reason != "" {
		v.set(name, "waiting", reason)
		return
	}
	v.set(name, "starting", "")
	e.log.Info("starting", "component", name, "image", p.c.Image)
	if p.c.GPUs && !e.gpus {
		e.log.Warn("starting without the GPUs: this machine has none", "component", name)
	}
	if label := p.c.JobLabel; label != "" && !slices.Contains(e.store.get().JobLabels, label) {
		// On disk before there can be anything to clean up.
		if err := e.store.update(func(s *State) { s.JobLabels = addOnce(s.JobLabels, label) }); err != nil {
			e.failed(name, err)
			return
		}
	}
	m := e.newMaker(p)
	if b != nil {
		e.leave(b)
	}
	e.start(ctx, name, "start", 6*time.Hour, func(ctx context.Context) error {
		id, err := m.start(ctx, b)
		if err == nil {
			e.trail.component(auditComponentStarted, &box{Container: docker.Container{ID: id, Image: cmp.Or(p.c.Image, p.c.Program)}, name: name}, "")
		}
		return err
	}, func(err error) {
		if err != nil {
			e.failed(name, err)
		}
	})
}

// serves reports whether a component runs as the goal wants it and is not
// being stopped. A stop begun for an earlier goal goes on when the goal wants
// the container again.
func (e *engine) serves(name string, v *view) bool {
	b := v.box(name)
	if b == nil || !b.Running() || !e.keep(b) {
		return false
	}
	w := e.busy[name]
	return w == nil || w.what != "stop"
}

// waitsFor says what keeps a component from starting.
func (e *engine) waitsFor(p *part, v *view) string {
	if ok, why := e.isolated(); !ok {
		return why
	}
	for _, a := range p.c.After {
		if !e.serves(a, v) {
			return "waiting for " + a
		}
	}
	// A container on its way out runs after what it was made with. If one of
	// those stops, a different one does not start under it until it has gone.
	for _, other := range v.boxes {
		if other.name != p.c.Name && other.Running() && !e.keep(other) &&
			slices.Contains(other.meta.After, p.c.Name) && other.meta.AfterSpecs[p.c.Name] != p.hash {
			return "waiting for the old " + other.name + " to stop"
		}
	}
	for _, other := range v.boxes {
		if other.name != p.c.Name && overlaps(other.meta.Dirs, p.meta.Dirs) {
			return "waiting for " + other.name + " to stop, which uses " + strings.Join(other.meta.Dirs, " and ")
		}
	}
	for _, n := range e.goal.plan.needs[p.c.Name] {
		net := v.net(n)
		// A network being removed is as good as gone.
		if net == nil || net.Labels[labelNetwork] != e.goal.plan.networks[n] || e.busy["network "+n] != nil {
			if t := e.troubles["network "+n]; t != nil {
				return t.err
			}
			if t := e.troubles["removing network "+n]; t != nil {
				return t.err
			}
			return "waiting for network " + n
		}
	}
	if problem, ok := v.orphans[p.c.JobLabel]; ok {
		return "containers left by jobs could not be removed: " + problem
	}
	if p.c.TokenFile != "" && !e.tokens.ready() {
		return e.tokens.problem()
	}
	return ""
}

// countExit notes that a component exited by itself, and why.
func (e *engine) countExit(ctx context.Context, b *box) {
	rec := e.record(b)
	if !rec.seen.IsZero() && time.Since(rec.seen) > 10*healthyAfter {
		delete(e.troubles, b.name) // an earlier failure has nothing to do with it
	}
	var out strings.Builder
	e.start(ctx, b.name, "examine", 10*time.Second, func(ctx context.Context) error {
		return e.docker.Logs(ctx, b.ID, 20, false, &out)
	}, func(error) {
		rec.counted, rec.seen = true, time.Time{}
		why := fmt.Sprintf("exited with status %d", b.ExitCode)
		if b.OOMKilled {
			why = "ran out of memory"
		}
		if out.Len() > 0 {
			e.log.Info("last output", "component", b.name, "output", out.String())
		}
		e.failed(b.name, errors.New(why+lastLine(out.String())))
	})
}

// ensureFiles brings the files that can change under a running component up to
// date, and has it read them.
func (e *engine) ensureFiles(ctx context.Context, p *part, b *box, v *view) {
	rec := e.record(b)
	files, token := reloadHash(p.c), rec.Token
	if p.c.TokenFile != "" && e.tokens.valid() {
		token = hash(e.tokens.current.Token)
	}
	if rec.Files == files && rec.Token == token {
		return
	}
	e.log.Info("reloading", "component", b.name)
	v.set(b.name, "running", "")
	m := e.newMaker(p)
	e.start(ctx, b.name, "reload", 2*execLimit, func(ctx context.Context) error {
		if err := m.writeFiles(true); err != nil {
			return err
		}
		if len(p.c.Reload) == 0 {
			return nil
		}
		if err := e.exec(ctx, b, p.c.Reload); err != nil {
			return fmt.Errorf("could not reload: %w", err)
		}
		return nil
	}, func(err error) {
		if err != nil {
			e.failed(b.name, err)
			return
		}
		rec.Files, rec.Token, rec.seen = files, token, time.Now()
		if err := e.files.saveRecord(b.name, rec); err != nil {
			e.log.Error("could not save what was reloaded", "component", b.name, "error", err)
		}
	})
}

// judge decides whether the goal has been reached, and whether a new release
// works.
func (e *engine) judge(ctx context.Context, d *decision, s *State, v *view) {
	p := e.goal.plan
	if e.goal.trial && d.fallback != nil {
		if problem := e.isolationFailed(v); problem != "" {
			e.giveUpOn(p.key, fmt.Sprintf("release %s %s did not work: the isolation of its networks: %s", p.rel.Name, p.rel.Version, problem))
			v.again(0)
			return
		}
		for about, t := range e.troubles {
			name := strings.TrimPrefix(about, "network ")
			name, removing := strings.CutPrefix(name, "removing network ")
			limit := maxFailures
			if removing {
				limit *= 2 // some of them before its driver was replaced
			}
			if t.n >= limit && (p.parts[name] != nil || p.networks[name] != "") {
				e.giveUpOn(p.key, fmt.Sprintf("release %s %s did not work: %s: %s", p.rel.Name, p.rel.Version, about, t.err))
				v.again(0)
				return
			}
		}
	}
	left := time.Duration(0)
	for name, part := range p.parts {
		b := v.box(name)
		if b == nil || !b.Running() || !e.keep(b) || e.busy[name] != nil {
			return
		}
		rec := e.record(b)
		if rec.Files != reloadHash(part.c) {
			return
		}
		left = max(left, healthyAfter-time.Since(rec.seen))
	}
	for name, h := range p.networks {
		if n := v.net(name); n == nil || n.Labels[labelNetwork] != h {
			return
		}
	}
	if d.want != p {
		return // the previous release, back or still
	}
	if e.goal.trial {
		if left > 0 {
			v.again(left)
			return
		}
		e.log.Info("release works", "release", p.rel.Name, "version", p.rel.Version)
		e.trail.record(auditReleaseProven, audit.AppEvent{Subject: p.digest, Details: p.details()})
		good := s.Desired
		e.save(func(s *State) {
			s.Good, s.Trial, s.Failed = good, nil, nil
			s.Epochs = epochRan(s.Epochs, p.rel.Name, p.rel.Epoch)
			if !p.endorsed {
				s.MaxEpoch = max(s.MaxEpoch, p.rel.Epoch)
			}
		})
		v.again(0)
	}
	e.applied(s)
	if !e.working() && !e.goal.trial {
		e.prune(ctx, p, s)
	}
}

func (e *engine) applied(s *State) {
	if g := s.Desired.Generation; s.Applied != g {
		e.log.Info("in effect", "generation", g)
		e.save(func(s *State) { s.Applied = g })
		e.wake()
	}
}

func (e *engine) giveUpOn(key, reason string) {
	e.log.Error("going back to the previous release", "why", reason)
	digest, _, _ := strings.Cut(key, "+")
	e.trail.record(auditReleaseBack, audit.AppEvent{Subject: digest, Error: reason})
	e.save(func(s *State) { s.Failed, s.Trial = &Failed{Key: key, Reason: reason}, nil })
}

// prune removes the images of earlier releases, if this program fetched them.
func (e *engine) prune(ctx context.Context, p *plan, s *State) {
	var old []string
	for _, image := range s.Pulled {
		if !slices.Contains(p.images, image) {
			old = append(old, image)
		}
	}
	if len(old) == 0 {
		return
	}
	e.prepared, e.preparing = "", "" // it may be one of these
	e.start(ctx, "prune", "prune", time.Minute, func(ctx context.Context) error {
		for _, image := range old {
			err := e.docker.RemoveImage(ctx, image)
			if err != nil && !docker.IsNotFound(err) {
				e.log.Warn("could not remove an old image", "image", image, "error", err)
			}
		}
		return nil
	}, func(error) {
		// One that is in use is somebody's now.
		e.save(func(s *State) {
			s.Pulled = slices.DeleteFunc(slices.Clone(s.Pulled), func(i string) bool { return slices.Contains(old, i) })
		})
	})
}

// statuses describes the components for the service and the owner.
func (e *engine) statuses(d *decision, v *view, problem string) []api.ComponentStatus {
	p := d.goal.plan
	if p == nil {
		if p = d.want; p == nil {
			p = d.fallback
		}
	}
	images := map[string]string{} // or programs
	var names []string
	if p != nil {
		for _, c := range p.rel.Components {
			names = append(names, c.Name)
			images[c.Name] = cmp.Or(c.Image, c.Program)
		}
	}
	for _, b := range v.boxes {
		names = addOnce(names, b.name)
		if !e.keep(b) {
			images[b.name] = b.Image
		}
	}
	out := []api.ComponentStatus{}
	seen := map[string]api.ComponentStatus{}
	for _, name := range names {
		st, ok := v.states[name]
		if !ok {
			st = api.ComponentStatus{Name: name, State: "stopped"}
			if d.active {
				st.State = "waiting"
			}
			if problem != "" {
				st.State, st.Error = "failed", problem
			}
		}
		if b := v.box(name); b != nil && b.Running() && e.lacksGPUs(b) && st.Error == "" {
			st.Error = name + " started without the GPUs"
		}
		if b := v.box(name); b != nil && b.Running() && e.record(b).NoDockerJobs && st.Error == "" {
			st.Error = noDockerJobs
		}
		st.Image = images[name]
		st.Since = time.Now().UTC().Truncate(time.Second)
		if _, processes := e.docker.(*processHost); processes {
			st.Image, st.Program = "", st.Image
		}
		if last, ok := e.since[name]; ok && last.State == st.State && last.Image == st.Image && last.Program == st.Program {
			st.Since = last.Since
		}
		seen[name] = st
		out = append(out, st)
	}
	e.since = seen
	return out
}

// lastLine returns the last line of some output, as an addition to a message.
func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	line := strings.TrimSpace(strings.ToValidUTF8(lines[len(lines)-1], "?"))
	if line == "" {
		return ""
	}
	if len(line) > 200 {
		line = strings.ToValidUTF8(line[:200], "") + "..."
	}
	return ": " + line
}
