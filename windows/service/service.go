// Package service is the part of the htc-wsl service that does not call
// Windows: it keeps the link to the distribution running, sends it the
// owner's and the host's reports, restarts the distribution when its
// settings changed and no job runs, and answers the people who use htc-wsl.
// Package winsvc gives it Windows.
package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/htcondor/htc-fleet/windows/wsl"
)

// Conn is a running link: its standard input and output.
type Conn interface {
	io.Reader
	io.WriteCloser
	// Wait waits for the link to end, after Close or when it fails.
	Wait() error
}

// Platform is what the service needs from Windows.
type Platform interface {
	// Settings reads the settings.
	Settings() (*wsl.Settings, error)
	// Prepare readies the distribution to start under these settings:
	// htc-fleet, .wslconfig and the registration. It says whether the
	// virtual machine must restart to take up its settings, and passes
	// step what it is doing while that takes long, for "htc-wsl status".
	Prepare(ctx context.Context, s *wsl.Settings, step func(string)) (vmStale bool, err error)
	// Link starts the link. It ends when ctx ends.
	Link(ctx context.Context) (Conn, error)
	// Restart stops the distribution, or the whole virtual machine when
	// vm is true, so that it starts again with its new settings.
	Restart(ctx context.Context, vm bool) error
	// Places are where the settings are.
	Places() wsl.Places
	// Owner is who uses the PC now.
	Owner(s *wsl.Settings) wsl.Owner
	// Input is a session's helper telling how long its user has been idle.
	Input(session uint32, idle time.Duration)
	// Host is Windows' networks.
	Host() (wsl.Host, error)
	// Machine is what Windows knows of the PC.
	Machine() wsl.Machine
	// KeepAwake keeps Windows from sleeping while on is true.
	KeepAwake(on bool)
	// Logs is the end of the service's log.
	Logs() ([]string, error)
	// Unregister has htc-zygote leave the fleet, and removes the
	// distribution and stops WSL's virtual machine. The link does not run.
	Unregister(ctx context.Context, line func(string)) error
}

// Timing of the service. Tests shorten it.
type Timing struct {
	Report      time.Duration // how often the owner's and the host's reports go out
	Reload      time.Duration // how often the settings are read again
	Backoff     time.Duration // the first wait before starting a failed link again
	MaxBackoff  time.Duration
	Steady      time.Duration // a link that spoke for this long resets the wait
	Silent      time.Duration // a link that says nothing for this long is ended
	DistressAt  time.Duration // how long the link must be down before fleetd hears of it
	DistressGap time.Duration // the least time between two reports to fleetd
}

// DefaultTiming is the service's.
var DefaultTiming = Timing{
	Report: 5 * time.Second, Reload: 30 * time.Second,
	Backoff: 5 * time.Second, MaxBackoff: 5 * time.Minute, Steady: 2 * time.Minute, Silent: 5 * time.Minute,
	DistressAt: 15 * time.Minute, DistressGap: 6 * time.Hour,
}

// Service is the htc-wsl service.
type Service struct {
	P      Platform
	Log    *log.Logger
	Timing Timing
	// Distress, if set, tells fleetd when the link stays down.
	Distress func(ctx context.Context, s *wsl.Settings, problem string) error

	poke chan struct{}

	mu        sync.Mutex
	settings  *wsl.Settings
	conn      *linkConn
	state     linkState
	vmStale   bool
	lastErr   string
	advice    string // what to do about lastErr, if someone must
	step      string // what the service does while the distribution does not run
	downSince time.Time
	heard     time.Time // when a link last said something
	reason    string    // why the owner counts as here, as last logged
	known     bool      // whether reason is known yet
	nextID    int
	waiters   map[string]*waiter
	distress  time.Time     // when fleetd may hear of the link again
	sent      chan struct{} // closed when a round of reports has gone out
	backlog   []string      // log lines from while the link was down

	leave   chan leaveRequest // Uninstall, to Run
	leaving *leaveRequest     // what ended the link; Run's alone
}

// leaveRequest is an Uninstall waiting for Run.
type leaveRequest struct {
	line func(string)
	done chan error
}

// maxBacklog is how many log lines wait for the link.
const maxBacklog = 200

// waiter is a command that waits for the link's results.
type waiter struct {
	lines chan string
	exit  chan int
}

// linkState is what the link last said.
type linkState struct {
	known          bool
	jobs           int
	wslConfCurrent bool
	problem        string // why htc-zygote does not run with the settings in use
}

// linkConn is a running link, which several goroutines write to.
type linkConn struct {
	mu   sync.Mutex
	conn Conn
}

func (c *linkConn) send(r *wsl.Report) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return r.Encode(c.conn)
}

// New makes the service.
func New(p Platform, logger *log.Logger) *Service {
	return &Service{P: p, Log: logger, Timing: DefaultTiming, poke: make(chan struct{}, 1),
		waiters: map[string]*waiter{}, sent: make(chan struct{}), leave: make(chan leaveRequest)}
}

// Poke has the service send the owner's and the host's reports now, for
// when a session, the power or a network changed.
func (s *Service) Poke() {
	select {
	case s.poke <- struct{}{}:
	default:
	}
}

// logf logs a line, and passes it on to the distribution's log.
func (s *Service) logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	s.Log.Print(line)
	s.mu.Lock()
	c := s.conn
	if c == nil {
		s.backlog = append(s.backlog, time.Now().UTC().Format(time.RFC3339)+" "+line)
		if len(s.backlog) > maxBacklog {
			s.backlog = s.backlog[len(s.backlog)-maxBacklog:]
		}
	}
	s.mu.Unlock()
	if c != nil {
		_ = c.send(wsl.NewReport(wsl.KindLog).Set("Line", line))
	}
}

// WaitReported waits for two rounds of reports to go out after it is
// called, at most d: after Poke, the owner's report then holds what
// changed before.
func (s *Service) WaitReported(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	for range 2 {
		s.mu.Lock()
		ch := s.sent
		s.mu.Unlock()
		select {
		case <-ch:
		case <-t.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// errRestarted ends a link whose distribution the service restarted.
var errRestarted = errors.New("the distribution is restarting")

// errLeaving ends the link for Uninstall.
var errLeaving = errors.New("the distribution is being removed")

// Run keeps the link running until ctx ends.
func (s *Service) Run(ctx context.Context) {
	wait := s.Timing.Backoff
	for ctx.Err() == nil {
		started := time.Now()
		err := s.runLink(ctx)
		if ctx.Err() != nil {
			return
		}
		if s.leaving != nil {
			s.removed(ctx, *s.leaving)
			return
		}
		s.mu.Lock()
		steady := s.heard.Sub(started) >= s.Timing.Steady
		s.mu.Unlock()
		if steady {
			wait = s.Timing.Backoff
		}
		s.P.KeepAwake(false)
		if !errors.Is(err, errRestarted) {
			if err == nil {
				err = errors.New("the link ended")
			}
			var adv advised
			s.mu.Lock()
			s.lastErr = err.Error()
			s.advice = ""
			if errors.As(err, &adv) {
				s.advice = adv.Advice()
			}
			if steady {
				s.downSince = s.heard
			} else if s.downSince.IsZero() {
				s.downSince = time.Now()
			}
			s.mu.Unlock()
			s.logf("link: %v", err)
			s.maybeDistress(ctx, err)
		}
		s.setStep("trying again at " + time.Now().Add(wait).Format("15:04:05"))
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case req := <-s.leave:
			t.Stop()
			s.removed(ctx, req)
			return
		case <-t.C:
		}
		wait = min(wait*2, s.Timing.MaxBackoff)
	}
}

// removed removes the distribution, with the link stopped, and then answers
// each Uninstall until ctx ends. The link does not start again.
func (s *Service) removed(ctx context.Context, req leaveRequest) {
	s.P.KeepAwake(false)
	s.mu.Lock()
	s.lastErr = "removed, for the uninstall"
	s.mu.Unlock()
	for {
		err := s.P.Unregister(ctx, req.line)
		if err != nil {
			s.logf("removing the distribution: %v", err)
		} else {
			s.logf("the distribution is removed")
		}
		req.done <- err
		select {
		case <-ctx.Done():
			return
		case req = <-s.leave:
		}
	}
}

// uninstall has Run stop the link and remove the distribution, and waits.
func (s *Service) uninstall(ctx context.Context, line func(string)) int {
	req := leaveRequest{line: line, done: make(chan error, 1)}
	select {
	case s.leave <- req:
	case <-ctx.Done():
		return 1
	}
	select {
	case err := <-req.done:
		if err != nil {
			line(err.Error())
			return 1
		}
		return 0
	case <-ctx.Done():
		return 1
	}
}

// maybeDistress tells fleetd that the link stays down, at most once per
// DistressGap, and tries again after DistressAt if it could not.
func (s *Service) maybeDistress(ctx context.Context, err error) {
	s.mu.Lock()
	down, next, settings := s.downSince, s.distress, s.settings
	s.mu.Unlock()
	if s.Distress == nil || settings == nil || time.Since(down) < s.Timing.DistressAt || time.Now().Before(next) {
		return
	}
	problem := fmt.Sprintf("the distribution has not run since %s: %v", down.UTC().Format(time.RFC3339), err)
	wait := s.Timing.DistressGap
	if derr := s.Distress(ctx, settings, problem); derr != nil {
		wait = s.Timing.DistressAt
		s.Log.Printf("could not tell fleetd: %v", derr)
	} else {
		s.Log.Printf("told fleetd: %s", problem)
	}
	s.mu.Lock()
	s.distress = time.Now().Add(wait)
	s.mu.Unlock()
}

// load reads the settings and readies the distribution for them.
func (s *Service) load(ctx context.Context) (*wsl.Settings, *wsl.Report, error) {
	settings, err := s.P.Settings()
	if err != nil {
		return nil, nil, fmt.Errorf("settings: %w", err)
	}
	vmStale, err := s.P.Prepare(ctx, settings, s.setStep)
	if err != nil {
		return nil, nil, err
	}
	zygote, err := wsl.ZygoteFiles(s.P.Places(), settings.Files)
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	s.settings = settings
	s.vmStale = s.vmStale || vmStale
	s.mu.Unlock()
	return settings, wsl.FilesReport(wsl.DistroConf(), zygote, settings.CA), nil
}

// silence waits until the link has said nothing for Timing.Silent, and
// returns false if ctx ends first. Time that the PC slept counts as one part
// of it at most.
func (s *Service) silence(ctx context.Context, heard <-chan struct{}) bool {
	const parts = 10
	t := time.NewTicker(s.Timing.Silent / parts)
	defer t.Stop()
	for n := 0; n < parts; {
		select {
		case <-ctx.Done():
			return false
		case <-heard:
			n = 0
		case <-t.C:
			n++
		}
	}
	return true
}

// advised is an error that says what someone must do about it.
type advised interface{ Advice() string }

// setStep says what the service does while the distribution does not run.
func (s *Service) setStep(step string) {
	s.mu.Lock()
	s.step = step
	s.mu.Unlock()
}

// runLink runs the link once, until it ends.
func (s *Service) runLink(ctx context.Context) (err error) {
	s.setStep("reading the settings and checking the distribution")
	settings, files, err := s.load(ctx)
	if err != nil {
		return err
	}
	s.setStep("starting the distribution")
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, err := s.P.Link(lctx)
	if err != nil {
		return fmt.Errorf("starting the link: %w", err)
	}
	c := &linkConn{conn: conn}
	s.mu.Lock()
	s.conn, s.state = c, linkState{}
	s.mu.Unlock()
	defer s.down(c)

	states := make(chan linkState, 1)
	readErr := make(chan error, 1)
	heard := make(chan struct{}, 1)
	go func() { readErr <- s.read(conn, states, heard) }()
	silent := make(chan struct{})
	go func() {
		if s.silence(lctx, heard) {
			close(silent)
			cancel()
			_ = conn.Close()
		}
	}()
	defer func() {
		select {
		case <-silent:
			err = errors.Join(fmt.Errorf("the distribution said nothing for %v", s.Timing.Silent), err)
		default:
		}
	}()

	sendAll := func(rs ...*wsl.Report) error {
		for _, r := range rs {
			if err := c.send(r); err != nil {
				return err
			}
		}
		return nil
	}
	if err := sendAll(s.P.Machine().Report(), files); err != nil {
		return s.end(conn, cancel, readErr, err)
	}
	s.mu.Lock()
	backlog := s.backlog
	s.backlog = nil
	s.mu.Unlock()
	for _, line := range backlog {
		if err := c.send(wsl.NewReport(wsl.KindLog).Set("Line", "while the distribution was down: "+line)); err != nil {
			return s.end(conn, cancel, readErr, err)
		}
	}
	lastFiles := files.Text()
	report := time.NewTicker(s.Timing.Report)
	defer report.Stop()
	reload := time.NewTicker(s.Timing.Reload)
	defer reload.Stop()
	for {
		if err := sendAll(s.reports(settings)...); err != nil {
			return s.end(conn, cancel, readErr, err)
		}
		s.mu.Lock()
		close(s.sent)
		s.sent = make(chan struct{})
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return s.end(conn, cancel, readErr, nil)
		case err := <-readErr:
			readErr <- err
			return s.end(conn, cancel, readErr, nil)
		case req := <-s.leave:
			s.leaving = &req
			return errors.Join(errLeaving, s.end(conn, cancel, readErr, nil))
		case <-report.C:
		case <-s.poke:
		case st := <-states:
			if s.onState(lctx, settings, st) {
				// What the link still says is about the distribution that was
				// stopped.
				return errors.Join(errRestarted, s.end(conn, cancel, readErr, nil))
			}
		case <-reload.C:
			ns, nf, err := s.load(ctx)
			if err != nil {
				s.logf("keeping the settings in use: %v", err)
				continue
			}
			settings = ns
			if nf.Text() != lastFiles {
				lastFiles = nf.Text()
				if err := c.send(nf); err != nil {
					return s.end(conn, cancel, readErr, err)
				}
			}
		}
	}
}

// reports are the owner's and the host's reports.
func (s *Service) reports(settings *wsl.Settings) []*wsl.Report {
	owner := s.P.Owner(settings)
	s.mu.Lock()
	changed := !s.known || owner.Reason != s.reason
	s.reason, s.known = owner.Reason, true
	s.mu.Unlock()
	if changed {
		if owner.Reason == "" {
			s.logf("the owner is away; jobs may run")
		} else {
			s.logf("the owner is here: %s", owner.Reason)
		}
	}
	out := []*wsl.Report{owner.Report()}
	host, err := s.P.Host()
	if err != nil {
		// Without a host report the guard blocks Windows' gateway; the
		// link ages the last one out.
		s.logf("Windows' networks: %v", err)
		return out
	}
	return append(out, host.Report())
}

// onState acts on the link's state: Windows stays awake while jobs run, and
// the distribution starts again, once none runs, when its settings changed. It
// says whether it stopped the distribution.
func (s *Service) onState(ctx context.Context, settings *wsl.Settings, st linkState) bool {
	s.mu.Lock()
	s.state = st
	vmStale := s.vmStale
	s.mu.Unlock()
	s.P.KeepAwake(settings.KeepAwake && st.jobs > 0)
	if st.jobs > 0 || (!vmStale && st.wslConfCurrent) {
		return false
	}
	what := "the distribution"
	if vmStale {
		what = "WSL's virtual machine"
	}
	s.logf("restarting %s for its new settings", what)
	if err := s.P.Restart(ctx, vmStale); err != nil {
		s.logf("restarting %s: %v", what, err)
		return false
	}
	s.mu.Lock()
	s.vmStale = s.vmStale && !vmStale
	s.mu.Unlock()
	return true
}

// end closes the link and waits for it.
func (s *Service) end(conn Conn, cancel context.CancelFunc, readErr chan error, err error) error {
	_ = conn.Close()
	cancel()
	werr := conn.Wait()
	rerr := <-readErr
	return errors.Join(err, werr, ignoreEOF(rerr))
}

func ignoreEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// down forgets the link, and answers whoever waits on a command.
func (s *Service) down(c *linkConn) {
	s.mu.Lock()
	if s.conn == c {
		s.conn = nil
	}
	waiters := s.waiters
	s.waiters = map[string]*waiter{}
	s.mu.Unlock()
	for _, w := range waiters {
		w.exit <- -1
	}
}

// read reads the link's reports until it ends.
func (s *Service) read(conn Conn, states chan linkState, heard chan<- struct{}) error {
	dec := wsl.NewDecoder(conn)
	for {
		r, err := dec.Decode()
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.heard = time.Now()
		s.mu.Unlock()
		select {
		case heard <- struct{}{}:
		default:
		}
		switch r.Kind {
		case wsl.KindState:
			st := linkState{known: true}
			v, _ := r.Get("JobsRunning")
			if st.jobs, err = strconv.Atoi(v); err != nil {
				return fmt.Errorf("the link's state: JobsRunning = %q", v)
			}
			v, ok := r.Get("WslConfCurrent")
			st.wslConfCurrent = !ok || v == "true"
			st.problem, _ = r.Get("Problem")
			select {
			case <-states:
			default:
			}
			states <- st
		case wsl.KindLog:
			line, _ := r.Get("Line")
			s.Log.Printf("distribution: %s", line)
		case wsl.KindResult:
			id, _ := r.Get("Id")
			s.mu.Lock()
			w := s.waiters[id]
			exit, done := r.Get("Exit")
			if done {
				delete(s.waiters, id)
			}
			s.mu.Unlock()
			if w == nil {
				continue
			}
			if l, ok := r.Get("Line"); ok {
				select {
				case w.lines <- l:
				default: // a client that does not read loses lines, not the link
				}
			}
			if done {
				code, err := strconv.Atoi(exit)
				if err != nil {
					code = -1
				}
				w.exit <- code
			}
		default:
			return fmt.Errorf("the link sent a report of kind %q", r.Kind)
		}
	}
}

// command has the link run a command, and passes on each line it prints.
func (s *Service) command(ctx context.Context, name string, line func(string)) (int, error) {
	w := &waiter{lines: make(chan string, 256), exit: make(chan int, 1)}
	s.mu.Lock()
	c := s.conn
	if c == nil {
		s.mu.Unlock()
		return 0, errors.New("the distribution is not running")
	}
	s.nextID++
	id := strconv.Itoa(s.nextID)
	s.waiters[id] = w
	s.mu.Unlock()
	forget := func() {
		s.mu.Lock()
		delete(s.waiters, id)
		s.mu.Unlock()
	}
	if err := c.send(wsl.NewReport(wsl.KindCommand).Set("Id", id).Set("Command", name)); err != nil {
		forget()
		return 0, err
	}
	for {
		select {
		case l := <-w.lines:
			line(l)
		case code := <-w.exit:
			for {
				select {
				case l := <-w.lines:
					line(l)
				default:
					if code < 0 {
						return code, errors.New("the distribution stopped")
					}
					return code, nil
				}
			}
		case <-ctx.Done():
			forget()
			_ = c.send(wsl.NewReport(wsl.KindCommand).Set("Id", id).Set("Cancel", "true"))
			return 0, ctx.Err()
		}
	}
}
