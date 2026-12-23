package agent

import (
	"context"
	"io"
	"log/slog"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/agent/isolatechild"
	"github.com/htcondor/htc-fleet/internal/isolation"
	"github.com/htcondor/htc-fleet/internal/panics"
)

// recovered checks that the agent logged a panic of a part, with its stack,
// and, if sent, that the service has that line.
func (w *world) recovered(part string, sent bool) {
	w.t.Helper()
	want := "part=" + part + " "
	if strings.Contains(part, " ") {
		want = "part=" + strconv.Quote(part)
	}
	if !strings.Contains(w.log(), want) || !strings.Contains(w.log(), "stack=") {
		w.t.Errorf("no panic of %s was logged:\n%s", part, w.log())
	}
	if !sent {
		return
	}
	time.Sleep(10 * time.Second) // for the logs to go
	if !slices.ContainsFunc(w.sentLogs(agentSource), func(l string) bool { return strings.Contains(l, want) }) {
		w.t.Errorf("the service was not told of the panic of %s", part)
	}
}

// A panic while a container is made is a failure of that component, which is
// tried again.
func TestPanicInWorkFailsIt(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		w.docker.panics["create"] = 1
		g := w.want(sample("1"))
		w.start(0)
		w.until("a failure", time.Minute, func() bool {
			c := w.component("vpn")
			return c.State == "failed" && strings.Contains(c.Error, "working on vpn panicked: the fake Docker panics in create")
		})
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.recovered("working on vpn", true)
	})
}

// One while Docker's events are followed is a lost connection.
func TestPanicFollowingDocker(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.docker.panics["watch"] = 1
		running(w)
		w.recovered("following Docker's events", true)
		if !strings.Contains(w.log(), "lost the connection to Docker") {
			t.Error("not taken as a lost connection")
		}
		w.docker.mu.Lock()
		watching := len(w.docker.watchers)
		w.docker.mu.Unlock()
		if watching != 1 {
			t.Errorf("%d watchers", watching)
		}
	})
}

// One while the service is asked what to run is a failed request.
func TestPanicAskingTheService(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		w.panics[api.DesiredPath] = 2
		running(w)
		w.recovered("asking the service", true)
	})
}

// One while the status is sent: the next one comes.
func TestPanicReporting(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		running(w)
		before := w.fleet.Reports()
		w.mu.Lock()
		w.panics[api.StatusPath] = 1
		w.mu.Unlock()
		w.docker.mu.Lock()
		w.docker.exit(w.docker.running("ep")) // something to report
		w.docker.mu.Unlock()
		w.until("another report", 10*time.Minute, func() bool { return w.fleet.Reports() > before && w.runs("ep", "1") })
		w.recovered("reporting", true)
	})
}

// One while the audit trail is sent is a failure to send, which the owner and
// the service are told of, and it is tried again.
func TestPanicSending(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.mu.Lock()
		w.panics[api.AuditPath] = 1
		w.mu.Unlock()
		w.docker.mu.Lock()
		w.docker.exit(w.docker.running("ep")) // something to record
		w.docker.mu.Unlock()
		w.until("the problem", 10*time.Minute, func() bool {
			return strings.Contains(w.log(), `could not send the audit trail or logs" error="sending panicked: the network panics at `+api.AuditPath)
		})
		w.recovered("sending", false) // its own log is not sent
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		w.allSent()
		if _, _, p := w.agent.sender.state(); p != "" {
			t.Errorf("problem %q", p)
		}
	})
}

// One while a component's log is read loses the connection to it, which is
// made again, and no line is lost.
func TestPanicReadingALog(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.docker.mu.Lock()
		w.docker.panics["follow"] = 1
		w.docker.mu.Unlock()
		w.docker.say("ep", "hello")
		w.docker.say("ep", "again")
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := w.sentLogs("ep"); !slices.Equal(got, []string{"hello", "again"}) {
			t.Errorf("sent %q", got)
		}
		w.recovered("reading a log", false)
	})
}

// A panic in a pass of the isolation fails the pass: the report is withdrawn,
// the service is told, and the next pass that works puts it back.
func TestPanicInIsolation(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		w.want(isolatedSample("1"))
		w.start(0)
		report := filepath.Join(w.cfg.runDir, "host", "isolation")
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && fileExists(report) })
		w.docker.mu.Lock()
		w.host.rules, w.host.panics = nil, true
		w.docker.mu.Unlock()
		w.until("the report withdrawn", 3*time.Minute, func() bool {
			return !fileExists(report) && strings.Contains(w.fleet.Status().IsolationProblem, "a pass of the isolation panicked")
		})
		w.docker.mu.Lock()
		w.host.panics = false
		w.docker.mu.Unlock()
		w.until("the report back", 3*time.Minute, func() bool { return fileExists(report) && w.fleet.Status().IsolationProblem == "" })
		w.recovered("a pass of the isolation", true)
	})
}

// panickyNews panics between the passes while it is told to.
type panickyNews struct{ panics atomic.Bool }

func (n *panickyNews) Changes() <-chan struct{} {
	if n.panics.Load() {
		panic("the news panics")
	}
	return nil
}
func (*panickyNews) Err() error { return nil }
func (*panickyNews) Close()     {}

// A panic that ends the Keeper withdraws the report and is the problem, until
// a Keeper runs again.
func TestPanicOfTheKeeper(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		news := &panickyNews{}
		w.host.news = news
		w.want(isolatedSample("1"))
		w.start(0)
		report := filepath.Join(w.cfg.runDir, "host", "isolation")
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && fileExists(report) })
		news.panics.Store(true)
		w.until("the report withdrawn", 3*time.Minute, func() bool {
			return !fileExists(report) && strings.Contains(w.fleet.Status().IsolationProblem, "the isolation keeper panicked")
		})
		news.panics.Store(false)
		w.until("the report back", 3*time.Minute, func() bool { return fileExists(report) && w.fleet.Status().IsolationProblem == "" })
		w.recovered("the isolation keeper", true)
	})
}

// One in what the agent does with the word of the process that keeps the
// isolation ends the process, whose failure it is, and a new one takes over.
func TestPanicFollowingTheIsolation(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		var panicking atomic.Bool
		w.uptime = func() time.Duration {
			if panicking.Load() {
				panic("there is no clock")
			}
			return time.Since(w.boot)
		}
		w.want(isolatedSample("1"))
		w.start(0)
		report := filepath.Join(w.cfg.runDir, "host", "isolation")
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && fileExists(report) })
		panicking.Store(true)
		w.until("the report withdrawn", 3*time.Minute, func() bool {
			return !fileExists(report) && strings.Contains(w.fleet.Status().IsolationProblem, "could not be followed: following the isolation's process panicked")
		})
		w.docker.mu.Lock()
		if !w.runs("ep", "1") || w.host.rules == nil || w.host.removes != nil {
			t.Errorf("ep runs %t, rules %v, deletions %v", w.runs("ep", "1"), w.host.rules, w.host.removes)
		}
		w.docker.mu.Unlock()
		panicking.Store(false)
		w.until("the report back", 3*time.Minute, func() bool { return fileExists(report) && w.fleet.Status().IsolationProblem == "" })
		w.recovered("following the isolation's process", true)
	})
}

// A new release whose isolation panics fails after its trial.
func TestPanicInIsolationFailsTheTrial(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		running(w)
		w.docker.mu.Lock()
		w.host.panics = true
		w.docker.mu.Unlock()
		w.want(isolatedSample("2"))
		w.until("a rollback", 10*time.Minute, func() bool {
			st := w.fleet.Status()
			return st.RolledBack && strings.Contains(st.Refused, "panicked")
		})
		w.until("version 1 again", 10*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

// A lookup that panics gives no address, as one that fails.
func TestPanicInALookup(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		w.host.panicLookups = 1
		w.host.names["cm.test"] = []netip.Addr{netip.MustParseAddr("10.0.0.5")}
		w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool {
			return w.runs("ep", "1") && strings.Contains(isolation.Text(w.host.rules), "10.0.0.5")
		})
		w.recovered("looking up a zone's host", true)
	})
}

// A panic that ends the isolation's own goroutine is its problem until it
// works again, as when the table that is no longer wanted cannot be deleted.
func TestPanicDeletingTheTable(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") })
		w.docker.mu.Lock()
		w.host.panics = true
		w.docker.mu.Unlock()
		w.fleet.Want(api.Desired{})
		w.until("the problem", 5*time.Minute, func() bool {
			st := w.fleet.Status()
			return len(w.docker.containers) == 0 && strings.Contains(st.IsolationProblem, "the isolation panicked")
		})
		w.docker.mu.Lock()
		w.host.panics = false
		w.docker.mu.Unlock()
		w.until("the table gone", 5*time.Minute, func() bool {
			return w.host.rules == nil && w.fleet.Status().IsolationProblem == "" && !fileExists(tableMarker(w.cfg.stateDir))
		})
		w.recovered("the isolation", true)
	})
}

// The goroutines of the isolation that run the Keeper start again after a
// panic, which withdraws the report and counts as a pass that failed.
func TestIsolatorAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		i := newIsolator(slog.New(slog.DiscardHandler), func() {})
		i.want, i.ready, i.passes, i.shown = &isolated{}, "key", 3, &isolatechild.Report{}
		runs := 0
		i.again(t.Context(), "a part", func(context.Context) error {
			runs++
			if runs == 1 {
				panic("once")
			}
			return nil
		}, i.broke)
		st := i.status()
		if runs != 2 || st.Report != nil || !st.Withdrawn || st.Ready != "" || st.Passes != 4 || !strings.Contains(st.Problem, "a part panicked: once") {
			t.Errorf("%d runs, status %+v", runs, st)
		}
	})
}

// A change of the state that panics changes nothing.
func TestStoreUpdateThatPanics(t *testing.T) {
	st, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.update(func(s *State) { s.JobLabels, s.HostID = []string{"a", "b"}, "h" }); err != nil {
		t.Fatal(err)
	}
	err = panics.Catch("update", func() error {
		return st.update(func(s *State) {
			s.HostID = "changed"
			s.JobLabels = slices.DeleteFunc(s.JobLabels, func(l string) bool { return l == "a" })
			panic("half way")
		})
	})
	if s := st.get(); panics.As(err) == nil || s.HostID != "h" || !slices.Equal(s.JobLabels, []string{"a", "b"}) {
		t.Errorf("%v: %+v", err, s)
	}
}

// A release whose reading panics is refused, and what ran before goes on.
func TestPanicReadingARelease(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.mu.Lock()
		w.panics["plan"] = 1
		w.mu.Unlock()
		w.want(sample("2"))
		w.until("a refusal", 5*time.Minute, func() bool {
			return strings.Contains(w.fleet.Status().Refused, "reading a release panicked: cannot make a plan")
		})
		if !w.runs("ep", "1") {
			t.Error("version 1 stopped")
		}
		w.recovered("reading a release", true)
	})
}

// A family whose lookup panics passes the panic to the caller, whose
// goroutine catches it.
func TestPanicInLookupFamilies(t *testing.T) {
	err := panics.Catch("caller", func() error {
		lookupFamilies(t.Context(), panickyResolver{}, "cm.test")
		return nil
	})
	if p := panics.As(err); p == nil || p.What != "a lookup" || !strings.Contains(p.Stack, "LookupNetIP") {
		t.Errorf("got %v", err)
	}
}

type panickyResolver struct{}

func (panickyResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	panic("a resolver that panics")
}

// The collector's own goroutine starts again after a panic.
func TestPanicKeepingTheAgentsLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out strings.Builder
		var mu sync.Mutex
		log := slog.New(slog.NewTextHandler(lockedWriter{&mu, &out}, nil))
		cfg := &Config{stateDir: t.TempDir(), LogBufferMB: 64}
		// Without its secrets, it panics at each line.
		c, err := newCollector(cfg, nil, nil, nil, log, func() {})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write([]byte("one\n"))
		synctest.Wait()
		time.Sleep(quietAfter)
		_, _ = c.Write([]byte("two\n"))
		synctest.Wait()
		mu.Lock()
		got := out.String()
		mu.Unlock()
		if strings.Count(got, "keeping the agent's log") != 1 || len(c.own) != 0 {
			t.Errorf("%d lines left; logged:\n%s", len(c.own), got)
		}
		c.cancel()
		c.wg.Wait()
	})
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

// The sender's goroutine that waits for the audit trail may panic, and the
// sender goes on.
func TestPanicWaitingForTheAuditTrail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out strings.Builder
		var mu sync.Mutex
		// Without a trail, the wait panics.
		s := &sender{log: slog.New(slog.NewTextHandler(lockedWriter{&mu, &out}, nil)), admitted: func() bool { return false },
			awake: make(chan struct{}, 1), ending: make(chan struct{})}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			s.run(ctx)
			close(done)
		}()
		synctest.Wait()
		mu.Lock()
		got := out.String()
		mu.Unlock()
		if !strings.Contains(got, `part="waiting for the audit trail"`) {
			t.Errorf("logged:\n%s", got)
		}
		cancel()
		<-done
	})
}
