// Package agent keeps the containers on a host as the fleet service asks,
// within what the host's administrator allows.
package agent

import (
	"cmp"
	"context"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/agent/dockerproxy"
	"github.com/bbockelm/htc-fleet/internal/agent/isolatechild"
	"github.com/bbockelm/htc-fleet/internal/docker"
	"github.com/bbockelm/htc-fleet/internal/isolation"
	"github.com/bbockelm/htc-fleet/internal/panics"
	"github.com/bbockelm/htc-fleet/release"
)

// Agent is the running program.
type Agent struct {
	cfg     *Config
	log     *slog.Logger
	fleet   *fleet
	store   *store
	offline *offline
	files   *shared
	trail   *trail
	secrets *secrets
	sender  *sender
	engine  *engine
	logs    *collector    // nil if the owner forbids it
	sampler *sampler      // nil if it has nowhere to keep anything
	metered meteredSource // nil where the agent does not tell
	// settings are reported with each status. They change only when the
	// agent starts again.
	settings *api.Settings

	kick     chan struct{} // makes the sync loop try now
	changed  chan struct{} // the status is worth reporting
	problems chan struct{} // DockerProblem, SendProblem or IsolationProblem came or went
	enrolled sync.Mutex    // held during an interactive enrollment
	panics   panics.Limiter

	mu      sync.Mutex
	last    report
	contact time.Time
	trouble string        // why the service cannot be used
	updated chan struct{} // closed and replaced when the state changes
	// connecting is the last enrollment that root started for the person
	// at the screen. connectMu is held to start or stop one.
	connecting *connecting
	connectMu  sync.Mutex
}

// Options are the parts of an Agent that tests replace.
type Options struct {
	Docker    dockerAPI
	Transport http.RoundTripper
	Clock     func() time.Duration // for the offline limit; never goes back
	Log       *slog.Logger
	// Program allows updates of the running program; nil forbids them.
	Program *Program
	// DockerHanded are the Docker sockets of components, and their streams,
	// that the run before this one handed over.
	DockerHanded []dockerproxy.Handed

	// IsolationCommand is the program, its name and its arguments, that
	// keeps the isolation, as htc-zygote isolate; nil: a goroutine of this
	// process keeps it.
	IsolationCommand []string

	// jobSockets replaces the Docker sockets of components, for tests.
	jobSockets jobSockets
	// isolationLaunch replaces how the isolation is started, for tests.
	isolationLaunch isolatechild.Launch
	// hasGPU replaces the look for the host's GPUs, for tests.
	hasGPU func() bool
	// metered replaces the question whether the network is metered, for tests.
	metered meteredSource
	// boot replaces bootID, for tests.
	boot func() string
	// invocation replaces systemd's ID of this run of the unit, for tests.
	invocation func() string
	// makePlan replaces makePlan, for tests.
	makePlan func(d *api.Desired, trust *release.Trust, allow *Policy, epochs map[string]int, platform, kind string) (*plan, error)
}

// ErrRunning means that another agent has the state directory.
var ErrRunning = errors.New("htc-zygote is already running")

// New opens the state. The caller calls Run next, and the returned function at
// the end.
func New(cfg *Config, opts Options) (*Agent, func(), error) {
	if err := makeDir(cfg.stateDir, 0o700); err != nil {
		return nil, nil, err
	}
	unlock, err := lock(cfg.stateDir)
	if err != nil {
		return nil, nil, err
	}
	// Before anything that may be what keeps failing.
	if opts.Docker == nil {
		opts.Docker = NewRuntime(cfg)
	}
	if opts.boot == nil {
		opts.boot = func() string { return bootID(cfg.runDir) }
	}
	if opts.invocation == nil {
		opts.invocation = func() string { return os.Getenv("INVOCATION_ID") }
	}
	early := cmp.Or(opts.Log, slog.Default())
	hold, stoppedBy := heldBack(cfg, opts.Docker, runMark{Boot: opts.boot(), Since: time.Now(),
		Trial: opts.Program.onTrial(), Invocation: opts.invocation()}, early.Warn)
	a, err := open(cfg, opts)
	if err != nil {
		unlock()
		return nil, nil, err
	}
	a.engine.held = hold
	a.tell(hold, stoppedBy)
	return a, func() {
		a.logs.close()
		a.trail.close()
		unlock()
	}, nil
}

func open(cfg *Config, opts Options) (*Agent, error) {
	if opts.Docker == nil {
		opts.Docker = NewRuntime(cfg)
	}
	if opts.Clock == nil {
		opts.Clock = sinceBoot
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	key, err := loadHostKey(cfg.stateDir)
	if err != nil {
		return nil, err
	}
	hidden := &secrets{}
	a := &Agent{
		cfg: cfg, log: opts.Log, secrets: hidden, settings: cfg.Report(), metered: opts.metered,
		kick: make(chan struct{}, 1), changed: make(chan struct{}, 1), problems: make(chan struct{}, 1), updated: make(chan struct{}),
	}
	if a.metered == nil {
		a.metered = cfg.defaultMetered()
	}
	transport := opts.Transport
	if transport == nil {
		transport = cfg.transport()
	}
	a.fleet = newFleet(cfg.Service, transport, key, hidden, func() bool { s := a.store.get(); return s.enrolledWith(cfg.Service) })
	if a.store, err = openStore(cfg.stateDir); err != nil {
		return nil, err
	}
	switch s := a.store.get(); {
	case s.Service == "":
		if err := a.store.update(func(s *State) { s.of(cfg.Service) }); err != nil {
			a.log.Error("could not save the state", "error", err)
		}
	case s.Service != cfg.Service && (s.HostID != "" || s.waiting()):
		a.log.Warn("the settings name another service; this machine is enrolled with it once it knows this machine",
			"was", s.Service, "service", cfg.Service, "host", s.HostID)
	case s.Service != cfg.Service:
		if err := a.store.update(func(s *State) { s.of(cfg.Service) }); err != nil {
			a.log.Error("could not save the state", "error", err)
		}
	}
	if a.offline, err = openOffline(cfg.stateDir, opts.Clock); err != nil {
		return nil, err
	}
	if a.files, err = openShared(cfg); err != nil {
		return nil, err
	}
	if a.trail, err = openTrail(cfg, hidden, a.log); err != nil {
		return nil, fmt.Errorf("the audit trail cannot be written: %w", err)
	}
	if err := a.build(opts); err != nil {
		a.logs.close()
		a.trail.close()
		return nil, err
	}
	return a, nil
}

// build makes the engine. The audit trail is open.
func (a *Agent) build(opts Options) error {
	cfg, quiet := a.cfg, a.log // which is not sent anywhere
	var err error
	if a.sender, err = newSender(cfg, a.fleet, a.trail, a.secrets, quiet); err != nil {
		return err
	}
	a.sender.refused = a.refusedBy
	a.sender.changed = func() { notify(a.problems) }
	a.sender.admitted = func() bool {
		s := a.store.get()
		return s.enrolledWith(cfg.Service)
	}
	var logs *collector
	if cfg.sendsLogs() {
		if logs, err = newCollector(cfg, opts.Docker, a.secrets, a.trail, quiet, a.sender.wake); err != nil {
			return fmt.Errorf("the logs cannot be kept: %w", err)
		}
		a.sender.spool = logs.spool
		a.log = tee(quiet, logs)
	} else if err := os.RemoveAll(logsDir(cfg)); err != nil {
		return err
	}
	a.logs = logs
	a.trail.hostKey(a.fleet.thumbprint())
	a.trail.settings(cfg)
	a.engine = newEngine(cfg, opts.Docker, a.fleet, a.store, a.offline, a.files, a.log, a.trail)
	a.engine.collector = logs
	a.engine.jobs = opts.jobSockets
	if a.engine.jobs == nil {
		a.engine.jobs = openJobSockets(cfg, a.log, opts.DockerHanded, a.refusedJob)
	}
	if t := a.engine.tokens.current; t != nil {
		a.secrets.add(t.Token)
	}
	a.engine.loadProfile = appArmor(filepath.Join(cfg.stateDir, "apparmor"))
	a.engine.publish = a.publish
	a.measure(a.log)
	a.engine.iso.uptime = opts.Clock
	switch {
	case opts.isolationLaunch != nil:
		a.engine.iso.sup.Launch = opts.isolationLaunch
	case len(opts.IsolationCommand) > 0:
		a.engine.iso.sup.Launch = isolatechild.Command(opts.IsolationCommand[0], opts.IsolationCommand[1:]...)
	}
	if opts.hasGPU != nil {
		a.engine.hasGPU = opts.hasGPU
	}
	if opts.makePlan != nil {
		a.engine.makePlan = opts.makePlan
	}
	if opts.Program != nil {
		a.engine.program = opts.Program
		if err := opts.Program.open(context.Background()); err != nil {
			return err
		}
	}
	if err := a.files.setLocaltime(); err != nil {
		a.log.Warn("components cannot tell the machine's time zone", "error", err)
	}
	return a.files.setOwner(a.store.get().Paused)
}

// tell reports what happened to the components that run jobs while no agent
// ran, and that they stay stopped, if they do.
func (a *Agent) tell(hold *held, s *stopped) {
	if s != nil {
		a.log.Warn("the components that run jobs were stopped after the agent ended", "why", s.Why,
			"components", strings.Join(s.Components, ","), "error", s.Error)
		a.trail.record(auditJobsStopped, audit.AppEvent{Subject: "agent", Reason: s.Why, Error: s.Error,
			Details: map[string]any{"Components": s.Components, "At": s.At}})
		if err := changeRuns(a.cfg, func(r *runs) { r.Stopped = nil }); err != nil {
			a.log.Error("could not note that the stop was reported", "error", err)
		}
	}
	if hold != nil {
		a.log.Error("the components that run jobs stay stopped until htc-zygote has run cleanly for "+calmFor.String(),
			"why", hold.Reason, "since", hold.Since)
		a.trail.record(auditJobsHeld, audit.AppEvent{Subject: "agent", Reason: hold.Reason})
	}
}

// lock keeps two agents from using one state directory. Opened for reading, it
// also works while the disk is read-only.
func lock(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDONLY, 0o600) //nolint:gosec // our own directory
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // a small number
		return nil, errors.Join(ErrRunning, f.Close())
	}
	return func() {
		// Closing it would not do while a process that is just being started
		// still has it open.
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:gosec // a small number
		_ = f.Close()
	}, nil
}

// Run works until ctx ends and then stops all components. If leave is closed, or
// this program has been replaced, it returns at once, and the components go on
// until an agent runs again. Whichever it is, this run did not crash. The lock
// must be held until it returns.
func (a *Agent) Run(ctx context.Context, leave <-chan struct{}) {
	a.trail.started(a.engine.program.Sum)
	side, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { a.keepUp(side, "asking the service", a.log, a.sync) })
	wg.Go(func() { a.keepUp(side, "reporting", a.log, a.reportLoop) })
	wg.Go(func() { a.keepUp(side, "judging an update", a.log, a.judgeUpdate) })
	wg.Go(func() { a.keepUp(side, "measuring", a.log, a.sampler.run) })
	wg.Go(func() { a.keepUp(side, "watching the network", a.log, a.watchMetered) })
	// Sending goes on while everything is being stopped.
	sending, cancelSending := context.WithCancel(context.WithoutCancel(ctx))
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		// Its own log is not sent, so that it does not feed itself.
		a.keepUp(sending, "sending", a.sender.log, a.sender.run)
	}()
	a.engine.run(ctx, leave)
	a.sampler.finish()
	a.trail.record(auditAgentStopped, audit.AppEvent{Subject: "agent", Reason: a.whyStopped(ctx)})
	a.logs.close()
	if ctx.Err() != nil && !a.engine.replaced {
		// The components are gone, and so are their sockets.
		a.engine.jobs.Close()
		// Whoever comes next may be long in coming.
		flush, done := context.WithTimeout(sending, lastSend)
		if err := a.trail.journal.Flush(flush); err != nil {
			a.log.Error("could not finish the audit trail", "error", err)
		}
		done()
		a.sender.finish(sent)
	}
	cancelSending()
	<-sent
	cancel()
	wg.Wait()
	a.ended()
}

// keepUp runs a part of the agent that goes on until ctx ends. If it panics,
// the panic is logged, with its stack, and the part starts again after a
// pause, as after a failure of its own; one that returns is done.
//
// Only parts whose state stays whole when they stop at any point run so:
// what they share is changed under a lock that a deferred call releases, or
// replaced whole, as State is. The engine is not one of them.
func (a *Agent) keepUp(ctx context.Context, what string, log *slog.Logger, f func(context.Context)) {
	var b backoff
	for ctx.Err() == nil {
		err := panics.Catch(what, func() error {
			f(ctx)
			return nil
		})
		if err == nil {
			return
		}
		a.panics.Log(log, err)
		if !b.wait(ctx) {
			return
		}
	}
}

// Log is the program's log, which goes to the service too if the owner allows
// that.
func (a *Agent) Log() *slog.Logger { return a.log }

func (a *Agent) whyStopped(ctx context.Context) string {
	switch {
	case a.engine.replaced:
		return "to start a new version; containers keep running"
	case ctx.Err() == nil:
		return "to start again; containers keep running"
	}
	return "it was asked to stop, and stopped all containers first"
}

func (a *Agent) publish(r report) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !reflect.DeepEqual(a.last.status, r.status) {
		notify(a.changed)
	}
	// Only whether there is a problem: its text, which may differ with each
	// attempt, goes with the next report.
	if (r.docker != "") != (a.last.docker != "") || (r.isolation != "") != (a.last.isolation != "") {
		notify(a.problems)
	}
	if a.sampler != nil && r.activity.doing != a.last.activity.doing {
		notify(a.sampler.awake)
	}
	a.last = r
}

func notify(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func (a *Agent) note(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.trouble = ""
	if err != nil {
		a.trouble = err.Error()
		return
	}
	a.contact = time.Now()
}

// sync keeps the desired state up to date.
func (a *Agent) sync(ctx context.Context) {
	var b backoff
	generation := "" // the first answer comes at once
	for ctx.Err() == nil {
		s := a.store.get()
		if waits, id := a.fleet.waitsForStaff(); waits && !s.waitingAs(id) && a.startWaiting(id) {
			continue // an enrollment got a token just now
		}
		if s.waiting() {
			a.awaitStaff(ctx)
			generation = ""
			continue
		}
		if s.notApproved() {
			// Until somebody enrolls this machine again.
			select {
			case <-ctx.Done():
			case <-a.kick:
			}
			continue
		}
		began := time.Now()
		d, err := a.fleet.desired(ctx, generation)
		if ctx.Err() != nil {
			return
		}
		if waits, id := a.fleet.waitsForStaff(); waits && errorCode(err) == api.ErrHostAwaiting && a.startWaiting(id) {
			continue // its owner accepted it, and nobody here knew
		}
		a.note(err)
		if err != nil {
			a.refusedBy(err)
			a.unknownHere(err)
			a.log.Warn("could not ask the service", "error", err)
			if s := a.store.get(); s.HostID != "" {
				away, _ := a.offline.time()
				a.trail.service(away, err)
			}
			generation = ""
			wait := time.NewTimer(b.next())
			select {
			case <-ctx.Done():
			case <-a.kick:
				b = backoff{}
			case <-wait.C:
			}
			wait.Stop()
			continue
		}
		b = backoff{}
		away, _ := a.offline.time()
		a.trail.service(away, nil)
		if err := a.offline.contact(); err != nil {
			a.log.Error("could not save the time of contact", "error", err)
		}
		a.accept(d, false)
		if d != nil {
			generation = d.Generation
		}
		// Whatever the service does, do not ask in a tight loop.
		if rest := time.Second - time.Since(began); rest > 0 {
			sleep(ctx, rest)
		}
	}
}

// startWaiting notes that the owner has accepted this machine, and that staff
// have yet to approve it. The service says so, so whatever this machine was
// before is over, and nothing runs meanwhile. It reports whether the machine
// now waits.
func (a *Agent) startWaiting(id string) bool {
	a.update(func(s *State) {
		if s.waitingAs(id) {
			return
		}
		if s.HostID != "" {
			a.log.Warn("the service no longer knows this machine as it was", "was", s.HostID)
		}
		a.log.Info("accepted by its owner; waiting for staff to approve this machine", "host", id)
		a.trail.record(auditAwaiting, audit.AppEvent{Subject: id})
		s.HostID, s.Revoked, s.Applied, s.Service = "", false, "", a.cfg.Service
		s.Desired, s.Good, s.Trial, s.Failed = nil, nil, nil, nil
		s.Awaiting = &Awaiting{HostID: id}
	})
	notify(a.kick)
	s := a.store.get()
	return s.waitingAs(id)
}

// awaitStaff follows where this machine stands with the service while it
// waits for staff, until they approve it, turn it down, or let their time run
// out.
func (a *Agent) awaitStaff(ctx context.Context) {
	var b backoff
	have := "" // the first answer comes at once
	for s := a.store.get(); ctx.Err() == nil && s.waiting(); s = a.store.get() {
		began := time.Now()
		st, err := a.fleet.state(ctx, have)
		if ctx.Err() != nil {
			return
		}
		a.note(err)
		switch code := errorCode(err); {
		case err == nil && st != nil:
			have = st.State
			a.heardFrom()
			a.standing(st)
		case err == nil:
			a.heardFrom()
		case isRevoked(err):
			a.refusedBy(err)
			return
		case a.unknownHere(err):
			return
		case s.Awaiting.lapsed():
			// Staff's time ran out while nobody heard the answer.
			a.notApproved(api.HostLapsed)
			return
		default:
			// Neither the host nor its key may be known any more, which only
			// says that staff did not approve it; or the service has trouble.
			// Only the service's answer or the time tells.
			if code == errInvalidClient || code == errUnauthorized {
				b.max = time.Hour
			}
			a.log.Warn("could not ask the service", "error", err)
			wait := time.NewTimer(b.next())
			select {
			case <-ctx.Done():
			case <-a.kick:
				b = backoff{}
			case <-wait.C:
			}
			wait.Stop()
			continue
		}
		b = backoff{}
		if rest := time.Second - time.Since(began); rest > 0 {
			sleep(ctx, rest)
		}
	}
}

// standing takes what the service says of this machine while it waits.
func (a *Agent) standing(st *api.HostState) {
	switch st.State {
	case api.HostActive:
		a.log.Info("staff approved this machine")
		a.fleet.approved()
		a.accept(nil, true)
		notify(a.kick)
	case api.HostAwaiting:
		until := time.Now().Add(time.Duration(st.ApprovalExpiresIn) * time.Second)
		a.update(func(s *State) {
			if s.waiting() {
				w := *s.Awaiting
				w.Owner, w.Until = st.Owner, until
				s.Awaiting = &w
			}
		})
	case api.HostRefused, api.HostLapsed:
		a.notApproved(st.State)
	default:
		a.log.Warn("the service says something this program does not know", "state", st.State)
	}
}

// notApproved notes that staff did not approve this machine: how is
// api.HostRefused or api.HostLapsed. It asks no more until it is enrolled
// again.
func (a *Agent) notApproved(how string) {
	a.fleet.signOut()
	a.update(func(s *State) {
		if !s.waiting() {
			return
		}
		w := *s.Awaiting
		w.Ended = how
		s.Awaiting = &w
		a.log.Warn("staff did not approve this machine", "how", w.Ended)
		a.trail.record(auditNotApproved, audit.AppEvent{Subject: w.HostID, Reason: w.Ended})
	})
}

// accept stores what the service wants; nil means nothing new. While the
// machine waits for staff, only admitted ends that: the service has said that
// staff approved it. An answer to a request from before the wait, which may
// arrive after it began, does not.
func (a *Agent) accept(d *api.Desired, admitted bool) {
	a.fleet.mu.Lock()
	id := a.fleet.hostID
	a.fleet.mu.Unlock()
	s := a.store.get()
	same := !s.Revoked && s.HostID == id && s.Service == a.cfg.Service
	if same && (d == nil || s.Desired != nil && reflect.DeepEqual(*d, *s.Desired)) {
		return
	}
	waits := false
	a.update(func(s *State) {
		if waits = s.waiting() && !admitted; waits {
			return
		}
		// What another service wanted may be gone now.
		a.confirm(s, id)
		if d != nil && s.Desired != nil && reflect.DeepEqual(*d, *s.Desired) {
			d = nil
		}
		if s.Revoked || s.HostID != id {
			a.trail.record(auditEnrolled, audit.AppEvent{Subject: id})
		}
		s.HostID, s.Revoked, s.Awaiting = id, false, nil
		if d == nil {
			return
		}
		a.trail.instructions(s.Desired, d)
		s.Desired = d
		key := ""
		if d.Release != nil {
			key = planKey(d)
		}
		if s.Failed != nil && s.Failed.Key != key {
			s.Failed = nil
		}
		if s.Trial != nil && s.Trial.Key != key {
			s.Trial = nil
		}
	})
	if waits {
		a.log.Info("instructions from before the wait for staff are left aside")
		return
	}
	a.sender.wake()
	notify(a.changed)
	if d != nil {
		a.log.Info("new instructions", "generation", d.Generation, "suspended", d.Suspended)
	}
}

// confirm makes a state of another service that of the service in the
// settings, which let this machine in as id. What it runs stays if the
// service knows it as it was.
func (a *Agent) confirm(s *State, id string) {
	switch {
	case s.Service == a.cfg.Service:
	case s.HostID == id || s.HostID == "" && s.Awaiting != nil && s.Awaiting.HostID == id:
		a.log.Info("the service in the settings knows this machine", "was", s.Service, "service", a.cfg.Service, "host", id)
		s.Service = a.cfg.Service
	default:
		a.log.Warn("the service in the settings knows this machine as another", "was", s.Service, "host", s.HostID, "now", id)
		s.of(a.cfg.Service)
	}
}

// heardFrom notes that the service in the settings answered this machine.
func (a *Agent) heardFrom() {
	if s := a.store.get(); s.Service == a.cfg.Service {
		return
	}
	a.fleet.mu.Lock()
	id := a.fleet.hostID
	a.fleet.mu.Unlock()
	a.update(func(s *State) { a.confirm(s, id) })
}

// unknownHere drops a state of another service once the service in the
// settings does not know this machine, which then needs enrolling. It
// reports whether it did.
func (a *Agent) unknownHere(err error) bool {
	if code := errorCode(err); code != errInvalidClient && code != errUnauthorized {
		return false
	}
	was := ""
	a.update(func(s *State) {
		if s.Service != a.cfg.Service {
			was = s.of(a.cfg.Service)
		}
	})
	if was != "" {
		a.log.Warn("the service in the settings does not know this machine; enroll it there", "was", was, "service", a.cfg.Service)
	}
	return was != ""
}

// refusedBy stops everything if the service has removed this host.
func (a *Agent) refusedBy(err error) {
	if !isRevoked(err) || a.store.get().Revoked {
		return
	}
	a.fleet.signOut()
	a.update(func(s *State) {
		if !s.Revoked {
			a.log.Error("the service has removed this machine")
			a.trail.record(auditRevoked, audit.AppEvent{Subject: s.HostID})
		}
		s.Revoked, s.HostID, s.Applied, s.Service = true, "", "", a.cfg.Service
		s.Desired, s.Good, s.Trial, s.Failed, s.Awaiting = nil, nil, nil, nil, nil
	})
}

func (a *Agent) update(f func(*State)) {
	if err := a.store.update(f); err != nil {
		a.log.Error("could not save the state", "error", err)
	}
	a.engine.wake()
	a.mu.Lock()
	close(a.updated)
	a.updated = make(chan struct{})
	a.mu.Unlock()
}

// whenUpdated returns a channel that is closed at the next change of the
// state.
func (a *Agent) whenUpdated() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.updated
}

// setPaused is the owner's switch, as root uses it. Who says who used it.
func (a *Agent) setPaused(paused bool, who string) error {
	a.trail.owner(paused, who)
	err := a.store.update(func(s *State) {
		s.Paused, s.ScreenPause = paused, 0
		if !paused {
			s.Failed = nil // worth another try
		}
	})
	err = errors.Join(err, a.files.setOwner(paused))
	a.engine.wake()
	a.log.Info("the owner changed the switch", "paused", paused)
	return err
}

// errPausedByRoot answers a resume from the screen of a pause that root made.
var errPausedByRoot = errors.New("an administrator paused this machine, and only an administrator can resume it")

// pauseFromScreen is the switch of uid, the user at the screen. A pause
// made by root stays root's. A resume lifts only a pause made at the screen,
// by whichever user, and leaves a release that was given up on as it is.
// The switch changes only if the components can be told of it.
func (a *Agent) pauseFromScreen(paused bool, uid int) error {
	refused, changed := false, false
	var told error
	err := a.store.update(func(s *State) {
		switch {
		case paused == s.Paused:
			return
		case !paused && s.ScreenPause == 0:
			refused = true
			return
		}
		if told = a.files.setOwner(paused); told != nil {
			return
		}
		changed = true
		if paused {
			s.Paused, s.ScreenPause = true, uid
		} else {
			s.Paused, s.ScreenPause = false, 0
		}
	})
	switch {
	case refused:
		return errPausedByRoot
	case told != nil:
		return told
	case !changed:
		return err
	}
	a.trail.owner(paused, "uid:"+strconv.Itoa(uid))
	a.engine.wake()
	a.log.Info("the user at the screen changed the switch", "paused", paused, "uid", uid)
	return err
}

// problemsEvery is how often DockerProblem or SendProblem coming or going
// alone may bring a report. Either can come and go with each attempt.
const problemsEvery = time.Minute

// reportLoop sends the status when it changes, and every five minutes. The
// counts of what waits to be sent go with each report, and bring none.
func (a *Agent) reportLoop(ctx context.Context) {
	var b backoff
	machine := describeMachine()
	var problemsAt time.Time // when a change of the problems last brought a report
	for {
		wait := 5 * time.Minute
		if s := a.store.get(); s.enrolledWith(a.cfg.Service) {
			st := a.status(a.cfg.describe(machine))
			if err := a.fleet.report(ctx, &st); err != nil {
				a.refusedBy(err)
				wait = b.next()
			} else {
				b = backoff{}
			}
		}
		// Changes come in bursts.
		if !sleep(ctx, time.Second) || !a.nextReport(ctx, wait, &problemsAt) {
			return
		}
	}
}

// nextReport waits until the next report is due. It returns false when ctx
// ends.
func (a *Agent) nextReport(ctx context.Context, wait time.Duration, problemsAt *time.Time) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var later *time.Timer
	defer func() {
		if later != nil {
			later.Stop()
		}
	}()
	var soon <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return false
		case <-a.changed:
			return true
		case <-timer.C:
			return true
		case <-a.problems:
			if d := problemsEvery - time.Since(*problemsAt); d > 0 {
				if later == nil {
					later = time.NewTimer(d)
					soon = later.C
				}
				continue
			}
		case <-soon:
		}
		*problemsAt = time.Now()
		return true
	}
}

// status is the report to send now.
func (a *Agent) status(machine api.Machine) api.Status {
	a.mu.Lock()
	st, docker, isolation := a.last.status, a.last.docker, a.last.isolation
	a.mu.Unlock()
	st.Machine, st.Time = machine, time.Now().UTC()
	if st.Components == nil {
		st.Components = []api.ComponentStatus{}
	}
	st.DockerProblem, st.IsolationProblem, st.Settings = docker, isolation, a.settings
	st.AuditWaiting, st.LogsWaiting, st.SendProblem = a.sender.state()
	return fitStatus(st)
}

// fitStatus leaves the policy out of a report that would otherwise come near
// the most that the service takes, so that the rest still reaches it.
func fitStatus(st api.Status) api.Status {
	if st.Settings == nil || st.Settings.Allow == nil {
		return st
	}
	if b, err := json.Marshal(st); err == nil && len(b) <= api.MaxStatusBytes/2 {
		return st
	}
	short := *st.Settings
	short.Allow, short.AllowLeftOut = nil, true
	st.Settings = &short
	return st
}

// PublicKey returns this host's public key, making the key if there is none.
func PublicKey(cfg *Config) (*mldsa.PublicKey, error) {
	if err := makeDir(cfg.stateDir, 0o700); err != nil {
		return nil, err
	}
	key, err := loadHostKey(cfg.stateDir)
	if err != nil {
		return nil, err
	}
	return key.PublicKey(), nil
}

// StopAll removes every container, network and, if purge is set, volume, image,
// profile and isolation table that this program has made, without an agent
// running. It also removes what components left behind.
func StopAll(ctx context.Context, cfg *Config, d dockerAPI, purge bool) error {
	return stopAll(ctx, cfg, d, purge, &isolation.NFTables{})
}

func stopAll(ctx context.Context, cfg *Config, d dockerAPI, purge bool, kernel tableKernel) error {
	st, err := openStore(cfg.stateDir)
	if err != nil {
		return err
	}
	s := st.get()
	var errs []error
	list, err := componentContainers(ctx, d, s.JobLabels, slog.Default())
	errs = append(errs, err)
	for _, c := range list {
		if c.Running() {
			errs = append(errs, d.Stop(ctx, c.ID, promptStop))
		}
		b := &box{Container: c}
		_ = json.Unmarshal([]byte(c.Labels[labelMeta]), &b.meta)
		ignored, err := releaseDirs(ctx, d, b, cfg.Allow)
		for _, dir := range ignored {
			slog.Warn("not deleting a directory that this machine's settings do not let a process own",
				"component", c.Labels[labelComponent], "dir", dir)
		}
		errs = append(errs, err)
		err = d.Remove(ctx, c.ID)
		if err == nil { // or the next agent would think that somebody else did it
			err = os.RemoveAll((&shared{state: cfg.stateDir}).component(c.Labels[labelComponent]))
		}
		errs = append(errs, err)
	}
	for _, label := range s.JobLabels {
		_, err := removeLabelled(ctx, d, label)
		if err == nil {
			err = removeBindVolumes(ctx, d, label, nil)
		}
		errs = append(errs, err)
	}
	// The table stays while anything that it isolates may still run.
	stopped := errors.Join(errs...) == nil
	nets, err := d.Networks(ctx, labelNetwork)
	errs = append(errs, err)
	for _, n := range nets {
		errs = append(errs, d.RemoveNetwork(ctx, n.ID))
	}
	if !purge {
		return errors.Join(errs...)
	}
	volumes, err := d.Volumes(ctx, labelVolume)
	errs = append(errs, err)
	for _, v := range volumes {
		errs = append(errs, d.RemoveVolume(ctx, v.Name))
	}
	for _, image := range s.Pulled {
		// One that another container uses is no longer ours to remove.
		if err := d.RemoveImage(ctx, image); err != nil && !docker.IsNotFound(err) && !docker.IsConflict(err) {
			errs = append(errs, err)
		}
	}
	errs = append(errs, unloadProfiles(ctx, filepath.Join(cfg.stateDir, "apparmor")))
	errs = append(errs, removeTable(cfg.stateDir, kernel, stopped))
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return st.update(func(s *State) { s.JobLabels, s.Pulled, s.Profiles = nil, nil, nil })
}

// removeTable deletes the isolation table if it may be in the kernel and
// nothing that it isolates runs.
func removeTable(stateDir string, kernel tableKernel, stopped bool) error {
	marker := tableMarker(stateDir)
	if _, err := os.Stat(marker); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if !stopped {
		return errors.New("the isolation table stays: not every container could be removed")
	}
	if err := kernel.Remove(nil); err != nil {
		return err
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func unloadProfiles(ctx context.Context, dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// One that is not loaded, after a reboot, is an error to the parser.
		if _, err := appArmorParser(ctx, "--remove", filepath.Join(dir, entry.Name())); err != nil {
			slog.Debug("could not unload a profile", "error", err)
		}
	}
	return os.RemoveAll(dir)
}

// PauseStopped does what pause does when no agent is running.
func PauseStopped(ctx context.Context, cfg *Config, who string) error {
	unlock, err := lock(cfg.stateDir)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := openStore(cfg.stateDir)
	if err != nil {
		return err
	}
	if err := st.update(func(s *State) { s.Paused, s.ScreenPause = true, 0 }); err != nil {
		return fmt.Errorf("could not save the pause: %w", err)
	}
	// Without a trail the owner can still pause.
	if t, err := openTrail(cfg, &secrets{}, slog.Default()); err != nil {
		slog.Error("could not record the pause", "error", err)
	} else {
		t.owner(true, who)
		t.close()
	}
	return StopAll(ctx, cfg, NewRuntime(cfg), false)
}

// WaitForLock waits until no agent is running, and keeps it so.
func WaitForLock(ctx context.Context, cfg *Config, limit time.Duration) (func(), error) {
	if err := makeDir(cfg.stateDir, 0o700); err != nil {
		return nil, err
	}
	for end := time.Now().Add(limit); ; {
		unlock, err := lock(cfg.stateDir)
		if !errors.Is(err, ErrRunning) || time.Now().After(end) {
			return unlock, err
		}
		if !sleep(ctx, 200*time.Millisecond) {
			return nil, ctx.Err()
		}
	}
}

// FindComponent returns the container of a component, and the names of all
// components that have one.
func FindComponent(ctx context.Context, cfg *Config, d dockerAPI, name string) (names []string, id string, err error) {
	var jobLabels []string
	if st, err := openStore(cfg.stateDir); err == nil {
		jobLabels = st.get().JobLabels
	}
	list, err := componentContainers(ctx, d, jobLabels, slog.Default())
	for _, c := range list {
		names = append(names, c.Labels[labelComponent])
		if c.Labels[labelComponent] == name {
			id = c.ID
		}
	}
	return names, id, err
}
