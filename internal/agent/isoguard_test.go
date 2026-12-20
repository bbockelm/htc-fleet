package agent

import (
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/agent/isolatechild"
)

// TestIsolationProcessCannotStart: while the process that keeps the
// isolation cannot run, nothing of an isolated release starts, the problem
// says why, and without a release to go back to, the agent waits. Once it
// runs, the release does.
func TestIsolationProcessCannotStart(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.host.noStart = "exec format error"
		w.want(isolatedSample("1"))
		w.start(0)
		w.until("a component waiting", 5*time.Minute, func() bool {
			st, c := w.fleet.Status(), w.component("vpn")
			return st != nil && strings.Contains(st.IsolationProblem, "the process that keeps the isolation could not be started: exec format error") &&
				c.State == "waiting"
		})
		time.Sleep(isolationTrial + time.Minute)
		synctest.Wait()
		w.docker.mu.Lock()
		if st := w.fleet.Status(); st.RolledBack || st.Refused != "" {
			t.Errorf("status %+v", st)
		}
		if len(w.docker.containers) != 0 || len(w.docker.networks) != 0 || len(w.host.loads) != 0 {
			t.Errorf("made %s without the process", strings.Join(w.docker.log, ", "))
		}
		w.host.noStart = ""
		w.docker.mu.Unlock()
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.fleet.Status().IsolationProblem == "" })
	})
}

// TestIsolationProcessCrashes: when the process that keeps the isolation
// ends, the report is withdrawn and the problem says so, while what runs
// goes on and the rules stay; a new process takes over.
func TestIsolationProcessCrashes(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(isolatedSample("1"))
		w.start(0)
		report := filepath.Join(w.cfg.runDir, "host", "isolation")
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && fileExists(report) })
		w.docker.mu.Lock()
		w.host.noStart = "out of memory"
		w.host.crash()
		w.docker.mu.Unlock()
		w.until("the report withdrawn", time.Minute, func() bool {
			return !fileExists(report) && strings.Contains(w.fleet.Status().IsolationProblem, "the process that keeps the isolation")
		})
		w.docker.mu.Lock()
		if !w.runs("ep", "1") || w.host.rules == nil || w.host.removes != nil {
			t.Errorf("ep runs %t, rules %v, deletions %v", w.runs("ep", "1"), w.host.rules, w.host.removes)
		}
		started := w.host.started
		w.host.noStart = ""
		w.docker.mu.Unlock()
		w.until("the report back", 3*time.Minute, func() bool {
			return fileExists(report) && w.fleet.Status().IsolationProblem == "" && w.host.started == started+1
		})
	})
}

// TestIsolationProcessHangs: a process that says nothing more, or whose passes
// do not go on though its lookups do, is ended. The report is withdrawn, the
// rules stay, and a new process takes over. Until then the report's time is
// that of the last pass.
func TestIsolationProcessHangs(t *testing.T) {
	for name, c := range map[string]struct {
		hang func(*fakeHost) (undo func())
		why  string
	}{
		"says nothing": {func(h *fakeHost) func() { h.hang(); return func() {} }, "stopped answering"},
		"makes no passes": {func(h *fakeHost) func() {
			hold := make(chan struct{})
			h.holdLoad = hold
			return func() {
				h.holdLoad = nil
				close(hold)
			}
		}, "made no progress"},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.want(isolatedSample("1"))
				w.start(0)
				report := filepath.Join(w.cfg.runDir, "host", "isolation")
				w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && fileExists(report) })
				time.Sleep(time.Minute)
				synctest.Wait()
				w.docker.mu.Lock()
				undo := c.hang(w.host)
				started := w.host.started
				w.docker.mu.Unlock()
				time.Sleep(6 * time.Second) // a pass that was under way
				synctest.Wait()
				before, err := os.ReadFile(report) //nolint:gosec // the test's own
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(15 * time.Second)
				synctest.Wait()
				if now, err := os.ReadFile(report); err != nil || string(now) != string(before) { //nolint:gosec // the test's own
					t.Errorf("the report went on: %s, %v", now, err)
				}
				w.until("the report withdrawn", 2*time.Minute, func() bool {
					return !fileExists(report) && strings.Contains(w.fleet.Status().IsolationProblem, c.why)
				})
				w.docker.mu.Lock()
				if !w.runs("ep", "1") || w.host.rules == nil || w.host.removes != nil {
					t.Errorf("ep runs %t, rules %v, deletions %v", w.runs("ep", "1"), w.host.rules, w.host.removes)
				}
				undo()
				w.docker.mu.Unlock()
				w.until("the report back", 3*time.Minute, func() bool {
					return fileExists(report) && w.fleet.Status().IsolationProblem == "" && w.host.started > started
				})
			})
		})
	}
}

// TestIsolationProcessEndsWithTheAgent: after a reload, an update or a crash
// of the agent, its successor starts a process of its own once the last one
// has ended, and the rules stay throughout. fakeHost notes two at once.
func TestIsolationProcessEndsWithTheAgent(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.installed()
		w.want(isolatedSample("1"))
		w.start(0)
		report := filepath.Join(w.cfg.runDir, "host", "isolation")
		again := func(what string, started int) {
			t.Helper()
			w.until("the rules after "+what, 10*time.Minute, func() bool {
				return w.runs("ep", "1") && fileExists(report) && w.host.started == started && w.fleet.Status().IsolationProblem == ""
			})
			w.docker.mu.Lock()
			defer w.docker.mu.Unlock()
			if len(w.host.loads) != 1 || w.host.removes != nil {
				t.Errorf("after %s: %d loads, deletions %v", what, len(w.host.loads), w.host.removes)
			}
		}
		again("the start", 1)
		w.reload()
		again("a reload", 2)
		w.crashes(1)
		again("a crash", 3)
		w.fleet.Offer(buildName, []byte(goodProgram+"v2"))
		w.fleet.Want(api.Desired{Release: w.signed(isolatedSample("1")), Update: w.update("v2", goodProgram+"v2", 1)})
		w.replaced(5 * time.Minute)
		select {
		case <-w.host.child.Done:
		default:
			t.Error("the process outlived the agent")
		}
		w.startService()
		w.prove = true
		w.start(0)
		w.prove = false
		again("an update", 4)
	})
}

// TestIsolationProcessDownFailsTheTrial: a new release whose isolation
// process keeps failing fails after isolationTrial, as when its rules
// cannot be loaded, however often the process is started again.
func TestIsolationProcessDownFailsTheTrial(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.docker.mu.Lock()
		w.host.noStart = "exec format error"
		w.host.crash()
		w.docker.mu.Unlock()
		lost := time.Now()
		w.want(isolatedTwo())
		w.until("a rollback", 10*time.Minute, func() bool { return w.fleet.Status().RolledBack })
		if d := time.Since(lost); d < isolationTrial || d > isolationTrial+time.Minute {
			t.Errorf("gave up %s after the process failed", d)
		}
		w.docker.mu.Lock()
		w.host.noStart = ""
		w.docker.mu.Unlock()
		w.until("version 1 again", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.fleet.Status().IsolationProblem == "" })
	})
}

// TestIsoGuardNewProcessKeepsTheFailure: the status of a new process that
// has made no pass does not end the failure of the last, nor its time, and
// one that has made a pass does.
func TestIsoGuardNewProcessKeepsTheFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		files := &shared{run: dir, state: dir}
		if err := os.MkdirAll(filepath.Join(dir, "host"), 0o750); err != nil {
			t.Fatal(err)
		}
		g := newIsoGuard(files, slog.New(slog.DiscardHandler), func() {})
		g.set(&isolated{key: "a"})
		if _, ok := g.message(); !ok {
			t.Fatal("nothing to send")
		}
		g.hello()
		g.status(&isolatechild.Status{Gen: 1, Passes: 1, Problem: "netlink: busy"})
		began := time.Now()
		time.Sleep(time.Minute)
		g.failed("stopped: exit status 2")
		time.Sleep(time.Minute)
		g.hello()
		g.status(&isolatechild.Status{Gen: 1}) // waiting, as a new process does
		if problem, _ := g.trouble(); !strings.Contains(problem, "exit status 2") || !g.troubledSince().Equal(began) {
			t.Errorf("problem %q since %v, want since %v", problem, g.troubledSince(), began)
		}
		if ok, _ := g.inEffect("a"); ok {
			t.Error("in effect")
		}
		g.status(&isolatechild.Status{Gen: 1, Passes: 1, Ready: "a", Report: &isolatechild.Report{}})
		if problem, _ := g.trouble(); problem != "" {
			t.Errorf("problem %q after a pass", problem)
		}
		if ok, _ := g.inEffect("a"); !ok {
			t.Error("not in effect after a pass")
		}
		if !fileExists(g.report) {
			t.Error("no report")
		}
	})
}

// TestIsoGuardWantTooLarge: what cannot be sent to the process is not, the
// problem says why, and the process stays; once what is wanted fits, it is
// sent, and the isolation is in effect at the next pass.
func TestIsoGuardWantTooLarge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		files := &shared{run: dir, state: dir}
		if err := os.MkdirAll(filepath.Join(dir, "host"), 0o750); err != nil {
			t.Fatal(err)
		}
		g := newIsoGuard(files, slog.New(slog.DiscardHandler), func() {})
		g.set(&isolated{key: "a"})
		if _, ok := g.message(); !ok {
			t.Fatal("nothing to send")
		}
		g.hello()
		g.status(&isolatechild.Status{Gen: 1, Passes: 1, Ready: "a", Report: &isolatechild.Report{}})
		big := &isolated{key: "a"}
		for n := range 1 << 17 {
			big.openNets = append(big.openNets, netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(n >> 16), byte(n >> 8), byte(n)}), 32))
		}
		g.set(big)
		if _, ok := g.message(); ok {
			t.Fatal("sent")
		}
		if problem, _ := g.trouble(); !strings.Contains(problem, "what is to be isolated is too large") {
			t.Errorf("problem %q", problem)
		}
		// The process is ready with what it had.
		if ok, _ := g.inEffect("a"); ok {
			t.Error("in effect")
		}
		g.set(&isolated{key: "a", openNets: big.openNets[:1]})
		want, ok := g.message()
		if !ok || want.Gen != 3 {
			t.Fatalf("%+v, %v", want, ok)
		}
		g.status(&isolatechild.Status{Gen: 3, Passes: 2, Ready: "a", Report: &isolatechild.Report{}})
		if ok, why := g.inEffect("a"); !ok {
			t.Error(why)
		}
	})
}
