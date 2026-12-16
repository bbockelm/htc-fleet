// Package agent keeps the containers on a host as the fleet service asks,
// within what the host's administrator allows.
package agent

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"syscall"
	"time"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/internal/docker"
)

// Agent is the running program.
type Agent struct {
	cfg     *Config
	log     *slog.Logger
	fleet   *fleet
	store   *store
	offline *offline
	files   *runDir
	engine  *engine

	kick     chan struct{} // makes the sync loop try now
	changed  chan struct{} // the status is worth reporting
	enrolled sync.Mutex    // held during an interactive enrollment

	mu      sync.Mutex
	last    report
	contact time.Time
	trouble string // why the service cannot be used
}

// Options are the parts of an Agent that tests replace.
type Options struct {
	Docker    dockerAPI
	Transport http.RoundTripper
	Clock     func() time.Duration // for the offline limit; never goes back
	Log       *slog.Logger
	// Program allows updates of the running program; nil forbids them.
	Program *Program
}

// ErrRunning means that another agent has the state directory.
var ErrRunning = errors.New("htc-zygote is already running")

// New opens the state. The caller calls Run next, or Close.
func New(cfg *Config, opts Options) (*Agent, func(), error) {
	if err := makeDir(cfg.StateDir, 0o700); err != nil {
		return nil, nil, err
	}
	unlock, err := lock(cfg.StateDir)
	if err != nil {
		return nil, nil, err
	}
	a, err := open(cfg, opts)
	if err != nil {
		unlock()
		return nil, nil, err
	}
	return a, unlock, nil
}

func open(cfg *Config, opts Options) (*Agent, error) {
	if opts.Docker == nil {
		opts.Docker = docker.New(cfg.DockerSocket)
	}
	if opts.Clock == nil {
		opts.Clock = sinceBoot
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	key, err := loadHostKey(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	a := &Agent{
		cfg: cfg, log: opts.Log, fleet: newFleet(cfg.Service, opts.Transport, key),
		kick: make(chan struct{}, 1), changed: make(chan struct{}, 1),
	}
	if a.store, err = openStore(cfg.StateDir); err != nil {
		return nil, err
	}
	if a.offline, err = openOffline(cfg.StateDir, opts.Clock); err != nil {
		return nil, err
	}
	if a.files, err = openRunDir(cfg.RunDir); err != nil {
		return nil, err
	}
	a.engine = newEngine(cfg, opts.Docker, a.fleet, a.store, a.offline, a.files, a.log)
	a.engine.loadProfile = appArmor(filepath.Join(cfg.StateDir, "apparmor"))
	a.engine.publish = a.publish
	if opts.Program != nil {
		a.engine.program = opts.Program
		if err := opts.Program.open(context.Background()); err != nil {
			return nil, err
		}
	}
	return a, a.files.setOwner(a.store.get().Paused)
}

// lock keeps two agents from using one state directory.
func lock(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // our own directory
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // a small number
		return nil, errors.Join(ErrRunning, f.Close())
	}
	return func() { _ = f.Close() }, nil
}

// Run works until ctx ends and then stops all components. If leave is closed, or
// this program has been replaced, it returns at once, and the components go on
// until an agent runs again.
func (a *Agent) Run(ctx context.Context, leave <-chan struct{}) {
	side, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { a.sync(side) })
	wg.Go(func() { a.reportLoop(side) })
	wg.Go(func() { a.judgeUpdate(side) })
	a.engine.run(ctx, leave)
	cancel()
	wg.Wait()
}

func (a *Agent) publish(r report) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !reflect.DeepEqual(a.last.status, r.status) {
		notify(a.changed)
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
		began := time.Now()
		d, err := a.fleet.desired(ctx, generation)
		if ctx.Err() != nil {
			return
		}
		a.note(err)
		if err != nil {
			a.refusedBy(err)
			a.log.Warn("could not ask the service", "error", err)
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
		if err := a.offline.contact(); err != nil {
			a.log.Error("could not save the time of contact", "error", err)
		}
		a.accept(d)
		if d != nil {
			generation = d.Generation
		}
		// Whatever the service does, do not ask in a tight loop.
		if rest := time.Second - time.Since(began); rest > 0 {
			sleep(ctx, rest)
		}
	}
}

// accept stores what the service wants; nil means nothing new.
func (a *Agent) accept(d *api.Desired) {
	a.fleet.mu.Lock()
	id := a.fleet.hostID
	a.fleet.mu.Unlock()
	s := a.store.get()
	if d == nil && !s.Revoked && s.HostID == id {
		return
	}
	if d != nil && s.Desired != nil && reflect.DeepEqual(*d, *s.Desired) {
		d = nil
	}
	if d == nil && !s.Revoked && s.HostID == id {
		return
	}
	a.update(func(s *State) {
		s.HostID, s.Revoked = id, false
		if d == nil {
			return
		}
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
	notify(a.changed)
	if d != nil {
		a.log.Info("new instructions", "generation", d.Generation, "suspended", d.Suspended)
	}
}

// refusedBy stops everything if the service has removed this host.
func (a *Agent) refusedBy(err error) {
	if !isRevoked(err) || a.store.get().Revoked {
		return
	}
	a.log.Error("the service has removed this machine")
	a.fleet.signOut()
	a.update(func(s *State) {
		s.Revoked, s.HostID, s.Applied = true, "", ""
		s.Desired, s.Good, s.Trial, s.Failed = nil, nil, nil, nil
	})
}

func (a *Agent) update(f func(*State)) {
	if err := a.store.update(f); err != nil {
		a.log.Error("could not save the state", "error", err)
	}
	a.engine.wake()
}

// setPaused is the owner's switch.
func (a *Agent) setPaused(paused bool) error {
	err := a.store.update(func(s *State) {
		s.Paused = paused
		if !paused {
			s.Failed = nil // worth another try
		}
	})
	err = errors.Join(err, a.files.setOwner(paused))
	a.engine.wake()
	a.log.Info("the owner changed the switch", "paused", paused)
	return err
}

// reportLoop sends the status when it changes, and every five minutes.
func (a *Agent) reportLoop(ctx context.Context) {
	var b backoff
	machine := describeMachine()
	for {
		wait := 5 * time.Minute
		if s := a.store.get(); s.HostID != "" && !s.Revoked {
			a.mu.Lock()
			st := a.last.status
			a.mu.Unlock()
			st.Machine, st.Time = machine, time.Now().UTC()
			if st.Components == nil {
				st.Components = []api.ComponentStatus{}
			}
			if err := a.fleet.report(ctx, &st); err != nil {
				a.refusedBy(err)
				wait = b.next()
			} else {
				b = backoff{}
			}
		}
		// Changes come in bursts.
		if !sleep(ctx, time.Second) {
			return
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-a.changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// PublicKey returns this host's public key and its thumbprint, making the key
// if there is none.
func PublicKey(cfg *Config) (pub []byte, thumbprint string, err error) {
	if err := makeDir(cfg.StateDir, 0o700); err != nil {
		return nil, "", err
	}
	key, err := loadHostKey(cfg.StateDir)
	if err != nil {
		return nil, "", err
	}
	f := newFleet(cfg.Service, nil, key)
	return key.Public().(ed25519.PublicKey), f.thumbprint(), nil
}

// StopAll removes every container, network and, if purge is set, volume, image
// and profile that this program has made, without an agent running. It also
// removes what components left behind.
func StopAll(ctx context.Context, cfg *Config, d dockerAPI, purge bool) error {
	st, err := openStore(cfg.StateDir)
	if err != nil {
		return err
	}
	s := st.get()
	var errs []error
	list, err := d.Containers(ctx, labelComponent)
	errs = append(errs, err)
	for _, c := range list {
		if c.Running() {
			errs = append(errs, d.Stop(ctx, c.ID, promptStop))
		}
		errs = append(errs, d.Remove(ctx, c.ID))
	}
	for _, label := range s.JobLabels {
		_, err := removeLabelled(ctx, d, label)
		errs = append(errs, err)
	}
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
	errs = append(errs, unloadProfiles(ctx, filepath.Join(cfg.StateDir, "apparmor")))
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return st.update(func(s *State) { s.JobLabels, s.Pulled, s.Profiles = nil, nil, nil })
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
func PauseStopped(ctx context.Context, cfg *Config) error {
	unlock, err := lock(cfg.StateDir)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := openStore(cfg.StateDir)
	if err != nil {
		return err
	}
	if err := st.update(func(s *State) { s.Paused = true }); err != nil {
		return fmt.Errorf("could not save the pause: %w", err)
	}
	return StopAll(ctx, cfg, docker.New(cfg.DockerSocket), false)
}

// WaitForLock waits until no agent is running, and keeps it so.
func WaitForLock(ctx context.Context, cfg *Config, limit time.Duration) (func(), error) {
	if err := makeDir(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	for end := time.Now().Add(limit); ; {
		unlock, err := lock(cfg.StateDir)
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
func FindComponent(ctx context.Context, d dockerAPI, name string) (names []string, id string, err error) {
	list, err := d.Containers(ctx, labelComponent)
	for _, c := range list {
		names = append(names, c.Labels[labelComponent])
		if c.Labels[labelComponent] == name {
			id = c.ID
		}
	}
	return names, id, err
}
