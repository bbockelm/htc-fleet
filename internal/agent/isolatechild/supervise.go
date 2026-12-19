package isolatechild

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"
)

// HeartbeatEvery is how often the process says it is alive.
const HeartbeatEvery = 5 * time.Second

// The defaults of a Supervisor's limits.
const (
	defaultHello      = 10 * time.Second
	defaultSilence    = 30 * time.Second
	defaultStall      = 5 * time.Minute
	defaultHealthy    = 2 * time.Minute
	defaultBackoff    = time.Second
	defaultMaxBackoff = time.Minute
	// stopLimit is how long a process has to end, once asked or killed.
	stopLimit = 5 * time.Second
	// resend is how often the agent asks Want again without being told
	// that it changed, as after it could not be sent.
	resend = 5 * time.Second
)

// Child is a running process, or a goroutine that stands in for one.
type Child struct {
	In  io.WriteCloser // its input; closing it asks it to end
	Out io.Reader      // its output
	// Kill ends it at once.
	Kill func()
	// Done is closed once it has ended; Err then says how.
	Done <-chan struct{}
	Err  func() error
	// Stderr, if set, gives the end of what it wrote to its standard error.
	Stderr func() string
	Pid    int // of the process; 0 for a goroutine
}

// Launch starts a process.
type Launch func(ctx context.Context) (*Child, error)

// Supervisor runs the process, tells it what is wanted, and starts it again
// when it ends, stops answering, says something that is not a message, or
// makes no progress.
type Supervisor struct {
	Launch Launch
	Log    *slog.Logger
	// Program is this program's version, which the process must have.
	Program string
	// Want gives what the process is to isolate, and whether that has been
	// decided. It is sent to each new process and whenever its Gen changes.
	Want func() (Want, bool)
	// Hello is called when a process has begun; Status with each of its
	// statuses; Down when it has ended or is ended, with why.
	Hello  func()
	Status func(*Status)
	Down   func(why string)

	// HelloLimit is the time a process has to send its Hello; Silence the
	// longest time without a message from it; Stall, while something is to be
	// isolated, the longest time without a pass or a lookup after what is
	// wanted changed. A process that has run for Healthy starts the backoff anew;
	// Backoff is the first wait before a new process, doubled after each
	// to MaxBackoff. The zero value of each is its default.
	HelloLimit, Silence, Stall, Healthy, Backoff, MaxBackoff time.Duration

	changed chan struct{}
}

// NewSupervisor makes a Supervisor; set its other fields before Run.
func NewSupervisor(launch Launch, log *slog.Logger) *Supervisor {
	return &Supervisor{Launch: launch, Log: log, changed: make(chan struct{}, 1),
		Want: func() (Want, bool) { return Want{}, false }, Hello: func() {}, Status: func(*Status) {}, Down: func(string) {}}
}

// Changed says that Want gives something new.
func (s *Supervisor) Changed() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Run keeps a process running until ctx ends. Then it closes the process's
// input, which ends it and leaves the rules in the kernel.
func (s *Supervisor) Run(ctx context.Context) {
	wait := time.Duration(0)
	for {
		began := time.Now()
		why := s.serve(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(began) >= or(s.Healthy, defaultHealthy) {
			wait = 0
		}
		wait = min(max(2*wait, or(s.Backoff, defaultBackoff)), or(s.MaxBackoff, defaultMaxBackoff))
		s.Log.Error("the process that keeps the isolation "+why, "again_in", wait)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// sent is a Want that the writer sent: whether something is isolated.
type sent struct{ isolating bool }

// serve starts a process and serves it until it fails or ctx ends. It says
// why the process failed.
func (s *Supervisor) serve(ctx context.Context) string {
	c, err := s.Launch(ctx)
	if err != nil {
		why := "could not be started: " + err.Error()
		s.Down(why)
		return why
	}
	quit := make(chan struct{})
	defer func() {
		close(quit)
		if closer, ok := c.Out.(io.Closer); ok {
			_ = closer.Close()
		}
	}()
	msgs := make(chan *Message)
	failed := make(chan error, 2)
	go func() {
		r := NewReader(c.Out, MaxMessage)
		for {
			m, err := r.Message()
			if err != nil {
				failed <- err
				return
			}
			select {
			case msgs <- m:
			case <-quit:
				return
			}
		}
	}()
	sends := make(chan sent)
	go s.write(c, quit, sends, failed)

	st := &serving{start: time.Now()}
	st.last, st.progress = st.start, st.start
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		why := ""
		select {
		case <-ctx.Done():
			s.stop(c, false)
			return ""
		case m := <-msgs:
			why = s.take(st, m)
		case w := <-sends:
			if w.isolating {
				st.progress = time.Now()
			}
			st.isolating = w.isolating
		case err := <-failed:
			why = s.broken(c, err)
		case <-c.Done:
			exit, _ := s.exit(c)
			why = "stopped: " + exit
		case <-tick.C:
			why = s.overdue(st, time.Now())
		}
		if why != "" {
			return s.end(c, why)
		}
	}
}

// serving is what a Supervisor knows of the process it serves.
type serving struct {
	start, last, progress time.Time
	greeted, isolating    bool
	passes, lookups       uint64
}

// take handles a message of the process, and says why the process is to end,
// if it is.
func (s *Supervisor) take(st *serving, m *Message) string {
	st.last = time.Now()
	switch {
	case m.Hello != nil && st.greeted, m.Hello == nil && !st.greeted:
		return "said something out of turn"
	case m.Hello != nil:
		if m.Hello.Program != s.Program {
			return fmt.Sprintf("is version %q, not %q", m.Hello.Program, s.Program)
		}
		st.greeted = true
		s.Hello()
	case m.Status != nil:
		if m.Status.Passes != st.passes || m.Status.Lookups != st.lookups {
			st.passes, st.lookups, st.progress = m.Status.Passes, m.Status.Lookups, st.last
		}
		s.Status(m.Status)
	case m.Log != nil:
		s.forward(m.Log)
	}
	return ""
}

// broken says why the process is to end, after its output or input failed.
func (s *Supervisor) broken(c *Child, err error) string {
	if errors.Is(err, ErrTooLong) || errors.Is(err, ErrGarbage) {
		return "said something that is not a message: " + err.Error()
	}
	if exit, ok := s.exit(c); ok || errors.Is(err, io.EOF) {
		return "stopped: " + exit
	}
	return "could not be read or written: " + err.Error()
}

// overdue says why the process is to end, if it has missed a limit.
func (s *Supervisor) overdue(st *serving, now time.Time) string {
	switch {
	case !st.greeted && now.Sub(st.start) > or(s.HelloLimit, defaultHello):
		return "did not start in time"
	case now.Sub(st.last) > or(s.Silence, defaultSilence):
		return "stopped answering"
	case st.isolating && now.Sub(st.progress) > or(s.Stall, defaultStall):
		return "made no progress"
	}
	return ""
}

// write sends Want to the process when it changes, and the first time.
func (s *Supervisor) write(c *Child, quit <-chan struct{}, sends chan<- sent, failed chan<- error) {
	w := NewWriter(c.In, MaxWant)
	tick := time.NewTicker(resend)
	defer tick.Stop()
	first, gen := true, uint64(0)
	for {
		if want, ok := s.Want(); ok && (first || want.Gen != gen) {
			if err := w.Send(want); err != nil {
				select {
				case failed <- err:
				default:
				}
				return
			}
			first, gen = false, want.Gen
			select {
			case sends <- sent{isolating: want.Isolated != nil}:
			case <-quit:
				return
			}
		}
		select {
		case <-quit:
			return
		case <-s.changed:
		case <-tick.C:
		}
	}
}

// exit says how the process ended, and whether it has, within a second.
func (s *Supervisor) exit(c *Child) (string, bool) {
	t := time.NewTimer(time.Second)
	defer t.Stop()
	select {
	case <-c.Done:
	case <-t.C:
		return "its output ended", false
	}
	if err := c.Err(); err != nil {
		return err.Error(), true
	}
	return "it exited", true
}

// end tells Down why the process fails, kills it, and says why.
func (s *Supervisor) end(c *Child, why string) string {
	s.Down(why)
	s.stop(c, true)
	if c.Stderr != nil {
		if tail := c.Stderr(); tail != "" {
			s.Log.Error("the process that keeps the isolation wrote to its standard error", "stderr", tail)
		}
	}
	return why
}

// stop ends the process: at once if kill, otherwise by closing its input,
// and killing it if it does not end within stopLimit. It waits until the
// process has ended.
func (s *Supervisor) stop(c *Child, kill bool) {
	if !kill {
		_ = c.In.Close()
		t := time.NewTimer(stopLimit)
		defer t.Stop()
		select {
		case <-c.Done:
			return
		case <-t.C:
			s.Log.Warn("the process that keeps the isolation did not stop when asked to")
		}
	}
	c.Kill()
	_ = c.In.Close()
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-c.Done:
			return
		case <-t.C:
			s.Log.Error("the process that keeps the isolation has not ended since it was killed")
		}
	}
}

// forward logs a record of the process in the agent's log.
func (s *Supervisor) forward(l *Log) {
	level := min(max(slog.Level(l.Level), slog.LevelDebug), slog.LevelError)
	args := make([]any, 0, len(l.Attrs)/2+1)
	args = append(args, slog.String("process", "isolate"))
	for n := 0; n+1 < len(l.Attrs); n += 2 {
		args = append(args, slog.String(l.Attrs[n], l.Attrs[n+1]))
	}
	s.Log.Log(context.Background(), level, l.Msg, args...)
}
