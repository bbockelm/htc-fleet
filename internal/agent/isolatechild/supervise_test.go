package isolatechild

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fake is a child in a goroutine. Its script reads what the agent sends with
// wants and writes with send, or raw lines with w.
type fake struct {
	wants *Reader
	w     *Writer
	raw   io.Writer
}

func (f *fake) send(m Message) { _ = f.w.Send(m) }

// launcher starts fakes that run the scripts in turn, the last one again and
// again, and counts them.
type launcher struct {
	mu      sync.Mutex
	scripts []func(ctx context.Context, f *fake)
	started int
}

func (l *launcher) launch(ctx context.Context) (*Child, error) {
	l.mu.Lock()
	script := l.scripts[min(l.started, len(l.scripts)-1)]
	l.started++
	l.mu.Unlock()
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		script(ctx, &fake{wants: NewReader(inR, MaxWant), w: NewWriter(outW, MaxMessage), raw: outW})
		_ = outW.Close()
		_ = inR.Close()
	}()
	return &Child{
		In: inW, Out: outR, Done: done,
		Kill: func() {
			cancel()
			_ = inR.CloseWithError(errors.New("killed"))
			_ = outW.CloseWithError(errors.New("killed"))
		},
		Err: func() error { return errors.New("exit status 2") },
	}, nil
}

func (l *launcher) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.started
}

// healthy says hello, takes every Want, and reports a pass of each, with a
// heartbeat, until its input ends.
func healthy(ctx context.Context, f *fake) {
	f.send(Message{Hello: &Hello{Program: "v1"}})
	wants := make(chan *Want)
	go func() {
		defer close(wants)
		for {
			w, err := f.wants.Want()
			if err != nil {
				return
			}
			select {
			case wants <- w:
			case <-ctx.Done():
				return
			}
		}
	}()
	t := time.NewTicker(HeartbeatEvery)
	defer t.Stop()
	var passes uint64
	for {
		select {
		case <-ctx.Done():
			return
		case w, ok := <-wants:
			if !ok {
				return
			}
			passes++
			st := &Status{Gen: w.Gen, Passes: passes, Table: w.Table}
			if w.Isolated != nil {
				st.Ready, st.Report = w.Isolated.Key, &Report{BlockedNets: "10.0.0.0/8"}
			}
			f.send(Message{Status: st})
		case <-t.C:
			// As the Keeper checks the rules.
			passes++
			f.send(Message{Status: &Status{Gen: 1, Passes: passes, Ready: "k"}})
			f.send(Message{Alive: true})
		}
	}
}

// watcher is what the agent's side sees.
type watcher struct {
	mu    sync.Mutex
	downs []string
	ready string
	hello int
}

func (w *watcher) state() ([]string, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.downs...), w.ready
}

// supervise runs a Supervisor of l's fakes that wants key isolated, until
// the test's function returns.
func supervise(t *testing.T, l *launcher, test func(w *watcher)) {
	superviseWith(t, l.launch, Want{Gen: 1, Table: true, Isolated: &Isolated{Key: "k", Releases: []Release{}}}, test)
}

// superviseWith is supervise, with any launch and Want.
func superviseWith(t *testing.T, launch Launch, want Want, test func(w *watcher)) {
	synctest.Test(t, func(t *testing.T) {
		w := &watcher{}
		s := NewSupervisor(launch, slog.New(slog.NewTextHandler(t.Output(), nil)))
		s.Program = "v1"
		s.Want = func() (Want, bool) { return want, true }
		s.Hello = func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.hello++
		}
		s.Status = func(st *Status) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.ready = st.Ready
		}
		s.Down = func(why string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.downs, w.ready = append(w.downs, why), ""
		}
		ctx, cancel := context.WithCancel(t.Context())
		ran := make(chan struct{})
		go func() {
			defer close(ran)
			s.Run(ctx)
		}()
		test(w)
		cancel()
		<-ran
	})
}

// TestSupervisorFailures: a child that fails in any way is ended, its
// failure is told, and the next, healthy one is served.
func TestSupervisorFailures(t *testing.T) {
	for _, c := range []struct {
		name   string
		script func(ctx context.Context, f *fake)
		why    string
	}{
		{"crashes", func(_ context.Context, f *fake) {
			f.send(Message{Hello: &Hello{Program: "v1"}})
		}, "stopped"},
		{"exits before hello", func(context.Context, *fake) {}, "stopped"},
		{"never says hello", func(ctx context.Context, _ *fake) { <-ctx.Done() }, "did not start in time"},
		{"hangs", func(ctx context.Context, f *fake) {
			f.send(Message{Hello: &Hello{Program: "v1"}})
			<-ctx.Done()
		}, "stopped answering"},
		{"never loads", func(ctx context.Context, f *fake) {
			f.send(Message{Hello: &Hello{Program: "v1"}})
			go func() {
				for {
					if _, err := f.wants.Want(); err != nil {
						return
					}
				}
			}()
			t := time.NewTicker(HeartbeatEvery)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					f.send(Message{Alive: true})
				}
			}
		}, "made no progress"},
		{"garbage", func(ctx context.Context, f *fake) {
			f.send(Message{Hello: &Hello{Program: "v1"}})
			_, _ = io.WriteString(f.raw, "\x00{not json\n")
			<-ctx.Done()
		}, "not a message"},
		{"too long", func(ctx context.Context, f *fake) {
			f.send(Message{Hello: &Hello{Program: "v1"}})
			_, _ = io.WriteString(f.raw, `{"v":1,"log":{"msg":"`+strings.Repeat("x", 2*MaxMessage)+"\"}}\n")
			<-ctx.Done()
		}, "too long"},
		{"another version", func(ctx context.Context, f *fake) {
			f.send(Message{Hello: &Hello{Program: "v0"}})
			<-ctx.Done()
		}, `is version "v0"`},
		{"status before hello", func(ctx context.Context, f *fake) {
			f.send(Message{Status: &Status{Ready: "k", Passes: 1}})
			<-ctx.Done()
		}, "out of turn"},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := &launcher{scripts: []func(context.Context, *fake){c.script, healthy}}
			supervise(t, l, func(w *watcher) {
				time.Sleep(10 * time.Minute)
				synctest.Wait()
				downs, ready := w.state()
				if len(downs) != 1 || !strings.Contains(downs[0], c.why) || ready != "k" || l.count() != 2 {
					t.Errorf("downs %q, ready %q, started %d", downs, ready, l.count())
				}
			})
		})
	}
}

// TestSupervisorBacksOff: a child that keeps failing is started again,
// less and less often, and never faster than every MaxBackoff once there.
func TestSupervisorBacksOff(t *testing.T) {
	l := &launcher{scripts: []func(context.Context, *fake){func(context.Context, *fake) {}}}
	supervise(t, l, func(*watcher) {
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		// 1+2+4+8+16+32 s, then one a minute: 6 in the first 63 s, then 9.
		if n := l.count(); n < 14 || n > 17 {
			t.Errorf("started %d times in 10 minutes", n)
		}
	})
}

// TestSupervisorStopsChildAtEnd: when the agent ends, the child is asked to
// end, by the end of its input, and is not counted as failing.
func TestSupervisorStopsChildAtEnd(t *testing.T) {
	ended := make(chan struct{})
	l := &launcher{scripts: []func(context.Context, *fake){func(ctx context.Context, f *fake) {
		defer close(ended)
		healthy(ctx, f)
		if ctx.Err() != nil {
			t.Error("killed rather than asked")
		}
	}}}
	supervise(t, l, func(*watcher) {
		time.Sleep(time.Minute)
		synctest.Wait()
	})
	<-ended
	if l.count() != 1 {
		t.Errorf("started %d times", l.count())
	}
}

// TestSupervisorReadsToTheEnd: a child that says much while it ends is not
// kept waiting, and its log is kept.
func TestSupervisorReadsToTheEnd(t *testing.T) {
	ended := make(chan struct{})
	l := &launcher{scripts: []func(context.Context, *fake){func(ctx context.Context, f *fake) {
		defer close(ended)
		healthy(ctx, f)
		for range 10 {
			f.send(Message{Status: &Status{Passes: 1}})
			f.send(Message{Log: &Log{Msg: "ending"}})
		}
		if ctx.Err() != nil {
			t.Error("killed rather than asked")
		}
	}}}
	supervise(t, l, func(*watcher) {
		time.Sleep(time.Minute)
		synctest.Wait()
	})
	<-ended
}

// TestSupervisorForwardsLogs: the child's records are in the agent's log,
// at their level, with what they say.
func TestSupervisorForwardsLogs(t *testing.T) {
	var buf strings.Builder
	var mu sync.Mutex
	synctest.Test(t, func(t *testing.T) {
		l := &launcher{scripts: []func(context.Context, *fake){func(ctx context.Context, f *fake) {
			f.send(Message{Hello: &Hello{Program: "v1"}})
			slog.New(NewLogHandler(f.w)).With("a", 1).WithGroup("g").Warn("hello there", "b", "two")
			<-ctx.Done()
		}}}
		s := NewSupervisor(l.launch, slog.New(slog.NewTextHandler(lockedWriter{&mu, &buf}, nil)))
		s.Program = "v1"
		ctx, cancel := context.WithCancel(t.Context())
		ran := make(chan struct{})
		go func() {
			defer close(ran)
			s.Run(ctx)
		}()
		time.Sleep(time.Second)
		synctest.Wait()
		cancel()
		<-ran
	})
	mu.Lock()
	defer mu.Unlock()
	if out := buf.String(); !strings.Contains(out, `level=WARN msg="hello there" process=isolate a=1 g.b=two`) {
		t.Errorf("log %q", out)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// TestSupervisorSurvivesPanics: a panic of the agent's own, as in what
// gives the child's standard error, ends that child and no more: the next
// is served.
func TestSupervisorSurvivesPanics(t *testing.T) {
	l := &launcher{scripts: []func(context.Context, *fake){func(_ context.Context, f *fake) {
		f.send(Message{Hello: &Hello{Program: "v1"}})
	}, healthy}}
	launch := func(ctx context.Context) (*Child, error) {
		c, err := l.launch(ctx)
		if l.count() == 1 {
			c.Stderr = func() string { panic("no standard error") }
		}
		return c, err
	}
	superviseWith(t, launch, Want{Gen: 1, Table: true, Isolated: &Isolated{Key: "k", Releases: []Release{}}}, func(w *watcher) {
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		downs, ready := w.state()
		if len(downs) != 2 || !strings.Contains(downs[1], "no standard error") || ready != "k" || l.count() != 2 {
			t.Errorf("downs %q, ready %q, started %d", downs, ready, l.count())
		}
	})
}

// TestSupervisorLeavesAKilledProcess: a process that has not ended a while
// after it was killed is left, and a new one serves.
func TestSupervisorLeavesAKilledProcess(t *testing.T) {
	// Made in the bubble, in the first launch.
	var mu sync.Mutex
	var stuck, never chan struct{}
	l := &launcher{scripts: []func(context.Context, *fake){func(_ context.Context, f *fake) {
		f.send(Message{Hello: &Hello{Program: "v1"}})
		mu.Lock()
		wait := stuck
		mu.Unlock()
		<-wait // even once killed
	}, healthy}}
	launch := func(ctx context.Context) (*Child, error) {
		mu.Lock()
		first := stuck == nil
		if first {
			stuck, never = make(chan struct{}), make(chan struct{})
		}
		mu.Unlock()
		c, err := l.launch(ctx)
		if first {
			c.Pid, c.Done, c.Kill = 1, never, func() {}
		}
		return c, err
	}
	superviseWith(t, launch, Want{Gen: 1, Table: true, Isolated: &Isolated{Key: "k", Releases: []Release{}}}, func(w *watcher) {
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		downs, ready := w.state()
		if len(downs) != 1 || !strings.Contains(downs[0], "stopped answering") || ready != "k" || l.count() != 2 {
			t.Errorf("downs %q, ready %q, started %d", downs, ready, l.count())
		}
		close(stuck)
		close(never)
	})
}

// TestSupervisorKeepsAChildItCannotTell: a Want too long to send is the
// agent's, not the child's: the child is not ended for it.
func TestSupervisorKeepsAChildItCannotTell(t *testing.T) {
	l := &launcher{scripts: []func(context.Context, *fake){healthy}}
	want := Want{Gen: 1, Isolated: &Isolated{Key: strings.Repeat("k", MaxWant), Releases: []Release{}}}
	superviseWith(t, l.launch, want, func(w *watcher) {
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if downs, _ := w.state(); len(downs) != 0 || l.count() != 1 {
			t.Errorf("downs %q, started %d", downs, l.count())
		}
	})
}
