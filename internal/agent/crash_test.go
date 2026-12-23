package agent

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/api"
)

// crashes ends the agent without a clean exit n times, starting it again
// each time.
func (w *world) crashes(n int) {
	w.t.Helper()
	for range n {
		w.kill()
		time.Sleep(5 * time.Second) // as systemd waits
		w.start(0)
	}
}

// held is whether the service was told that ep waits because the agent kept
// failing.
func (w *world) held() bool {
	c := w.component("ep")
	return c.State == "waiting" && strings.Contains(c.Error, "htc-zygote ended without exiting cleanly")
}

func TestCrashLoopStopsTheJobs(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		// Two are forgiven.
		w.crashes(2)
		time.Sleep(time.Minute)
		w.docker.mu.Lock()
		if w.docker.running("ep") == nil || w.docker.jobs() != 1 {
			t.Error("two crashes stopped the jobs")
		}
		w.docker.mu.Unlock()

		w.crashes(1)
		w.docker.mu.Lock()
		// At once, before the agent does anything else.
		if w.docker.running("ep") != nil || w.docker.jobs() != 0 || w.docker.running("vpn") == nil {
			t.Errorf("after the third: %s", strings.Join(w.docker.log, ", "))
		}
		w.docker.mu.Unlock()
		w.until("the reason", time.Minute, w.held)
		time.Sleep(calmFor - 2*time.Minute)
		if !w.held() || w.runs("ep", "1") {
			t.Error("ep came back too soon")
		}
		w.until("ep again", 5*time.Minute, func() bool { return w.runs("ep", "1") && w.component("ep").State == "running" })
		w.recorded("jobs.held agent", "jobs.resumed agent")
		if c := w.component("ep"); c.Error != "" {
			t.Errorf("ep %+v", c)
		}

		// After that, a crash is forgiven again.
		w.crashes(1)
		time.Sleep(time.Minute)
		if !w.runs("ep", "1") {
			t.Error("one crash after the hold stopped the jobs")
		}
	})
}

// A crash while the jobs are held keeps them so, however long ago the others
// were; a clean stop and start does not end it either.
func TestCrashLoopHoldOutlastsTheWindow(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.crashes(3)
		w.until("the reason", time.Minute, w.held)
		time.Sleep(calmFor - time.Minute)
		w.crashes(1)
		time.Sleep(calmFor - time.Minute)
		w.end()
		w.start(0)
		time.Sleep(calmFor - time.Minute)
		if !w.held() {
			t.Errorf("ep %+v", w.component("ep"))
		}
		w.until("ep again", 2*time.Minute, func() bool { return w.runs("ep", "1") })
		// Crashes that are far apart are no loop.
		for range 3 {
			time.Sleep(crashWindow / 2)
			w.crashes(1)
		}
		time.Sleep(time.Minute)
		if !w.runs("ep", "1") {
			t.Error("crashes far apart stopped the jobs")
		}
	})
}

// Ends of the agent that are clean, or come with a reboot, are no crashes.
func TestCleanEndsAndRebootsAreNoCrashes(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		for range 3 {
			w.reboot()
			w.start(0)
			w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		}
		for range 3 {
			w.end()
			w.start(0)
			w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		}
		if w.held() {
			t.Error("held")
		}
	})
}

// The jobs come back once the isolation is in place too.
func TestCrashLoopWaitsForTheIsolation(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") })
		w.docker.mu.Lock()
		w.host.rules, w.host.noLoad = nil, "the table is gone"
		w.docker.mu.Unlock()
		w.crashes(3)
		time.Sleep(calmFor + time.Minute)
		if c := w.component("ep"); !strings.Contains(c.Error, "and the isolation is in place") || w.runs("ep", "1") {
			t.Errorf("ep %+v", c)
		}
		w.docker.mu.Lock()
		w.host.noLoad = ""
		w.docker.mu.Unlock()
		w.until("ep again", 5*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

// stop-jobs, which systemd runs after a crash, counts it: one or two leave
// everything running for the next agent to adopt, and the third stops what
// runs jobs and removes the jobs. The next start counts none of them again;
// it tells, holds the components and starts them again later.
func TestStopJobsCountsCrashes(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		d := &session{fakeDocker: w.docker, dead: make(chan struct{})}
		why, _ := WhyStopJobs("exit-code", "exited", "2")
		crash := func() bool {
			t.Helper()
			w.kill()
			var stopped bool
			for range 2 { // as often as it is run
				var err error
				if stopped, err = stopJobsNow(t.Context(), w.cfg, d, why, true, w.invocation(), w.bootID, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			return stopped
		}
		for range 2 {
			if crash() {
				t.Error("one crash stopped the jobs")
			}
			w.docker.mu.Lock()
			if w.docker.running("ep") == nil || w.docker.jobs() != 1 {
				t.Errorf("%s", strings.Join(w.docker.log, ", "))
			}
			w.docker.mu.Unlock()
			time.Sleep(5 * time.Second)
			w.start(0)
			time.Sleep(time.Minute)
		}
		if r, err := readRuns(w.cfg); err != nil || len(r.Unclean) != 2 || r.Held != nil {
			t.Errorf("counted twice? %+v, %v", r, err)
		}
		if !crash() {
			t.Error("the third crash did not stop the jobs")
		}
		w.docker.mu.Lock()
		if w.docker.running("ep") != nil || w.docker.jobs() != 0 || w.docker.running("vpn") == nil {
			t.Errorf("%s", strings.Join(w.docker.log, ", "))
		}
		w.docker.mu.Unlock()
		time.Sleep(5 * time.Second)
		w.start(0)
		w.until("the reason", time.Minute, w.held)
		w.recorded("jobs.stopped agent htc-zygote ended without exiting cleanly 3 times in 10m0s; the last: htc-zygote ended without exiting cleanly (exit-code: exited 2)",
			"jobs.held agent")
		w.until("ep again", calmFor+time.Minute, func() bool { return w.runs("ep", "1") })
		if strings.Contains(w.log(), "component.failed") {
			t.Errorf("the stop counted as a failure:\n%s", w.log())
		}
		r, err := readRuns(w.cfg)
		if err != nil || r.Stopped != nil || r.Held != nil || len(r.Unclean) != 0 {
			t.Errorf("%+v, %v", r, err)
		}
	})
}

// stop-jobs run by hand stops what runs jobs at once. The next agent tells,
// and starts them again without counting that as a failure.
func TestStopJobsWhenAsked(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		w.kill()
		d := &session{fakeDocker: w.docker, dead: make(chan struct{})}
		why, _ := WhyStopJobs("", "", "")
		if stopped, err := stopJobsNow(t.Context(), w.cfg, d, why, false, "", w.bootID, time.Now()); err != nil || !stopped {
			t.Fatal(stopped, err)
		}
		w.docker.mu.Lock()
		if w.docker.running("ep") != nil || w.docker.jobs() != 0 || w.docker.running("vpn") == nil {
			t.Errorf("%s", strings.Join(w.docker.log, ", "))
		}
		w.docker.mu.Unlock()
		w.start(0)
		w.until("ep again", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		w.recorded("jobs.stopped agent htc-zygote stop-jobs was run")
		if strings.Contains(w.log(), `what=ep`) || strings.Contains(w.log(), "component.failed") {
			t.Errorf("the stop counted as a failure:\n%s", w.log())
		}
		if r, err := readRuns(w.cfg); err != nil || r.Stopped != nil {
			t.Errorf("%+v, %v", r, err)
		}
	})
}

// stop-jobs leaves alone what a running agent looks after.
func TestStopJobsBesideAnAgent(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		d := &session{fakeDocker: w.docker, dead: make(chan struct{})}
		if stopped, err := stopJobsNow(t.Context(), w.cfg, d, "test", true, "another", w.bootID, time.Now()); err != nil || stopped {
			t.Errorf("run by systemd: %v, %v", stopped, err)
		}
		// Whoever runs it is told that it did nothing, and what does.
		stopped, err := stopJobsNow(t.Context(), w.cfg, d, "test", false, "", w.bootID, time.Now())
		if stopped || !errors.Is(err, ErrRunning) || !strings.Contains(err.Error(), "sudo htc-zygote pause") {
			t.Errorf("run by hand: %v, %v", stopped, err)
		}
		if !w.runs("ep", "1") {
			t.Error("stopped")
		}
	})
}

func TestWhyStopJobs(t *testing.T) {
	for _, c := range []struct {
		result, code, status, want string
		stop                       bool
	}{
		{"success", "exited", "0", "", false},
		{"", "", "", "htc-zygote stop-jobs was run", true},
		{"exit-code", "exited", "2", "htc-zygote ended without exiting cleanly (exit-code: exited 2)", true},
		{"signal", "killed", "KILL", "htc-zygote ended without exiting cleanly (signal: killed KILL)", true},
		{"timeout", "", "", "htc-zygote ended without exiting cleanly (timeout)", true},
		{"oom-kill", "killed", "KILL", "htc-zygote ended without exiting cleanly (oom-kill: killed KILL)", true},
	} {
		why, stop := WhyStopJobs(c.result, c.code, c.status)
		if why != c.want || stop != c.stop {
			t.Errorf("%q %q %q: %q %v", c.result, c.code, c.status, why, stop)
		}
	}
}

// The runs of an update on trial do not count, nor do those of another
// boot; and a file that cannot be read is written anew.
func TestBeginRun(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{stateDir: dir, runDir: filepath.Join(dir, "run")}
	now := time.Now()
	begin := func(boot string, trial bool) runs {
		t.Helper()
		r, err := beginRun(cfg, runMark{Boot: boot, Since: now, Trial: trial})
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
		return r
	}
	begin("a", true)
	begin("a", true)
	if r := begin("a", false); len(r.Unclean) != 0 {
		t.Errorf("trials counted: %+v", r)
	}
	begin("b", false)
	begin("b", false)
	if r := begin("b", false); len(r.Unclean) != 2 {
		t.Errorf("%+v", r)
	}
	// Those of an earlier boot are forgotten.
	begin("c", false)
	if r := begin("c", false); len(r.Unclean) != 1 || r.Held != nil {
		t.Errorf("%+v", r)
	}
	begin("c", false)
	if r := begin("c", false); len(r.Unclean) != 3 || r.Held == nil {
		t.Errorf("%+v", r)
	}
	if err := os.WriteFile(runsFile(dir), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err := beginRun(cfg, runMark{Boot: "c", Since: now}); err == nil || r.Running == nil || r.Held != nil {
		t.Errorf("%+v, %v", r, err)
	}
	if r, err := readRuns(cfg); err != nil || r.Running == nil {
		t.Errorf("not written anew: %+v, %v", r, err)
	}
}

// On a Mac, HTCondor and what it needs are processes, which all stop.
func TestCrashLoopOnAMac(t *testing.T) {
	inMacWorld(t, func(t *testing.T, m *macWorld) {
		macRunning(m)
		m.crashes(3)
		m.docker.mu.Lock()
		if m.mac.running("condor") != nil || m.mac.running("guard") != nil {
			t.Error("still running")
		}
		m.docker.mu.Unlock()
		m.until("the reason", time.Minute, func() bool {
			c := m.component("condor")
			return c.State == "waiting" && strings.Contains(c.Error, "htc-zygote ended without exiting cleanly")
		})
		m.until("condor again", calmFor+time.Minute, func() bool { return m.runs("condor", "1") })
	})
}

// The boot is known by an ID in the run directory, which a reboot empties.
func TestBootID(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	first := bootID(dir)
	if first == "" || bootID(dir) != first {
		t.Fatalf("%q, then %q", first, bootID(dir))
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if next := bootID(dir); next == first || next == "" {
		t.Errorf("after a reboot: %q", next)
	}
}

// stopJobsAfter runs stop-jobs as systemd does when the agent's run ended
// without a clean exit, and says whether it stopped the jobs.
func (w *world) stopJobsAfter() bool {
	w.t.Helper()
	why, _ := WhyStopJobs("exit-code", "exited", "2")
	d := &session{fakeDocker: w.docker, dead: make(chan struct{})}
	stopped, err := stopJobsNow(w.t.Context(), w.cfg, d, why, true, w.invocation(), w.bootID, time.Now())
	if err != nil {
		w.t.Fatal(err)
	}
	return stopped
}

// A program that ends before it notes that it runs, as after a reload with a
// new version that panics while it reads the settings, is counted when systemd
// tells of it, once for each time it ran.
func TestStopJobsCountsEndsBeforeTheRunIsNoted(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		w.leave() // the reload
		<-w.gone
		w.stop()
		w.stop = nil
		for n := range 4 {
			for range 2 {
				if stopped := w.stopJobsAfter(); stopped != (n >= 2) {
					t.Errorf("end %d: stopped %v", n+1, stopped)
				}
			}
			time.Sleep(5 * time.Second)
			w.starts++ // and it ends at once
		}
		w.docker.mu.Lock()
		if w.docker.running("ep") != nil || w.docker.jobs() != 0 || w.docker.running("vpn") == nil {
			t.Errorf("%s", strings.Join(w.docker.log, ", "))
		}
		w.docker.mu.Unlock()
		// What was stopped is not forgotten by the ends after it.
		if r, err := readRuns(w.cfg); err != nil || r.Stopped == nil || !slices.Equal(r.Stopped.Components, []string{"ep"}) {
			t.Errorf("%+v, %v", r.Stopped, err)
		}
		w.start(0)
		w.until("the reason", time.Minute, w.held)
		w.until("ep again", calmFor+time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

func TestEndRun(t *testing.T) {
	for name, c := range map[string]struct {
		mark *runMark
		want int
	}{
		"not noted":                 {nil, 1},
		"noted":                     {&runMark{Boot: "a", Invocation: "2"}, 1},
		"noted by an older version": {&runMark{Boot: "a"}, 1},
		"on trial":                  {&runMark{Boot: "a", Invocation: "2", Trial: true}, 0},
		"after one on trial":        {&runMark{Boot: "a", Invocation: "1", Trial: true}, 1},
		"after one not counted yet": {&runMark{Boot: "a", Invocation: "1"}, 2},
		"after another boot's":      {&runMark{Boot: "b", Invocation: "1"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := &Config{stateDir: dir, runDir: filepath.Join(dir, "run")}
			if err := changeRuns(cfg, func(r *runs) { r.Boot, r.Running = "a", c.mark }); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if r, err := endRun(cfg, "a", "2", time.Now(), nil); err != nil || len(r.Unclean) != c.want || r.Running != nil {
					t.Errorf("%+v, %v; want %d ends", r, err, c.want)
				}
			}
		})
	}
}

// While the file in the state directory cannot be written, the run directory
// has it; once it can, it is the one that counts.
func TestRunsOnADiskThatCannotBeWritten(t *testing.T) {
	t.Run("not at all", func(t *testing.T) {
		dir := t.TempDir()
		cfg := &Config{stateDir: filepath.Join(dir, "state"), runDir: filepath.Join(dir, "run")}
		if err := os.MkdirAll(filepath.Join(runsFile(cfg.stateDir), "in the way"), 0o700); err != nil {
			t.Fatal(err)
		}
		for n := 1; n <= crashLimit; n++ {
			r, err := endRun(cfg, "a", strconv.Itoa(n), time.Now(), nil)
			if err == nil || len(r.Unclean) != n || (r.Held != nil) != (n == crashLimit) {
				t.Errorf("end %d: %+v, %v", n, r, err)
			}
		}
	})
	t.Run("no longer", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root writes anywhere")
		}
		dir := t.TempDir()
		cfg := &Config{stateDir: filepath.Join(dir, "state"), runDir: filepath.Join(dir, "run")}
		if err := os.MkdirAll(cfg.stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		end := func(id string, want int, fails bool) {
			t.Helper()
			if r, err := endRun(cfg, "a", id, time.Now(), nil); len(r.Unclean) != want || (err != nil) != fails {
				t.Errorf("end %s: %+v, %v", id, r, err)
			}
		}
		unlock, err := lock(cfg.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		unlock()
		end("1", 1, false)
		if err := os.Chmod(cfg.stateDir, 0o500); err != nil { //nolint:gosec // less than it had
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(cfg.stateDir, "lock"), 0o400); err != nil {
			t.Fatal(err)
		}
		if unlock, err = lock(cfg.stateDir); err != nil {
			t.Errorf("no lock: %v", err)
		} else {
			unlock()
		}
		end("2", 2, true)
		if err := os.Chmod(cfg.stateDir, 0o700); err != nil { //nolint:gosec // as it was
			t.Fatal(err)
		}
		end("3", 3, false)
		if err := os.RemoveAll(cfg.runDir); err != nil {
			t.Fatal(err)
		}
		if r, err := readRuns(cfg); err != nil || len(r.Unclean) != 3 {
			t.Errorf("%+v, %v", r, err)
		}
	})
}

// uncounted checks that no end counted, and that the jobs go on.
func (w *world) uncounted() {
	w.t.Helper()
	if r, err := readRuns(w.cfg); err != nil || len(r.Unclean) != 0 || r.Held != nil {
		w.t.Errorf("%+v, %v", r, err)
	}
	w.docker.mu.Lock()
	defer w.docker.mu.Unlock()
	if w.docker.running("ep") == nil || w.docker.jobs() != 1 {
		w.t.Errorf("%s", strings.Join(w.docker.log, ", "))
	}
}

func TestReloadsAreNoCrashes(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		running(w)
		w.job()
		for range crashLimit + 1 {
			w.reload()
			time.Sleep(time.Minute)
			w.uncounted()
		}
	})
}

func TestSelfUpdatesAreNoCrashes(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.installed()
		running(w)
		w.job()
		began := time.Now()
		for n := 2; n < 2+crashLimit; n++ {
			v := "v" + strconv.Itoa(n)
			w.updateTo(v, n)
			w.startService()
			w.prove = true
			w.start(0)
			w.prove = false
			time.Sleep(30 * time.Second)
			w.uncounted()
		}
		if took := time.Since(began); took >= crashWindow {
			t.Errorf("the updates took %s, too long to show anything", took)
		}
	})
}

// updateTo offers a version and waits until it is in place.
func (w *world) updateTo(version string, epoch int) {
	w.t.Helper()
	w.fleet.Offer(buildName, []byte(goodProgram+version))
	w.fleet.Want(api.Desired{Release: w.signed(sample("1")), Update: w.update(version, goodProgram+version, epoch)})
	w.replaced(5 * time.Minute)
}

// The ends of an update on trial do not count. Once it has proven itself,
// those of that same run do.
func TestCrashesOfAnUpdate(t *testing.T) {
	t.Run("on trial", func(t *testing.T) {
		inWorld(t, func(t *testing.T, w *world) {
			w.installed()
			running(w)
			w.job()
			w.updateTo("v2", 1)
			for range 2 {
				w.startService()
				w.start(0)
				if !w.agent.OnTrial() {
					t.Error("not on trial")
				}
				w.kill()
			}
			w.startService() // which puts the previous version back
			w.start(0)
			w.uncounted()
			w.kill()
			w.startService()
			w.start(0)
			time.Sleep(time.Minute)
			if r, err := readRuns(w.cfg); err != nil || len(r.Unclean) != 1 || w.held() {
				t.Errorf("%+v, %v", r, err)
			}
		})
	})
	t.Run("proven", func(t *testing.T) {
		inWorld(t, func(_ *testing.T, w *world) {
			w.installed()
			running(w)
			w.updateTo("v2", 1)
			w.startService()
			w.prove = true
			w.start(0)
			w.prove = false
			w.crashes(crashLimit)
			w.until("the reason", time.Minute, w.held)
		})
	})
}

// On a Mac the run is noted before anything else, so ends before New count at
// the next start, and the fourth start stops what runs jobs. New goes on with
// the same run.
func TestStartingOnAMac(t *testing.T) {
	inMacWorld(t, func(t *testing.T, m *macWorld) {
		macRunning(m)
		start := func() {
			starting(m.cfg, newProcessHost(filepath.Join(m.cfg.stateDir, "launchd"), filepath.Join(m.cfg.runDir, "logs"), m.mac), m.bootID, false, slog.Warn)
		}
		start() // beside an agent that runs
		for n := range 2 {
			m.kill()
			start()
			m.start(0)
			if r, err := readRuns(m.cfg); err != nil || len(r.Unclean) != n+1 || r.Running == nil || r.Running.Early {
				t.Errorf("%+v, %v", r, err)
			}
		}
		time.Sleep(crashWindow + time.Minute)
		m.leave() // the reload
		<-m.gone
		m.stop()
		m.stop = nil
		for n := range 4 {
			start()
			m.docker.mu.Lock()
			if on := m.mac.running("condor") != nil; on != (n < 3) {
				t.Errorf("start %d: running %v", n+1, on)
			}
			m.docker.mu.Unlock()
			time.Sleep(5 * time.Second)
		}
		start()
		m.start(0)
		m.until("the reason", time.Minute, func() bool {
			return strings.Contains(m.component("condor").Error, "htc-zygote ended without exiting cleanly")
		})
		m.until("condor again", calmFor+time.Minute, func() bool { return m.runs("condor", "1") })
	})
}

// Settings that cannot be used stop everything, so ends for that reason leave
// nothing to stop, and what runs jobs does not wait once they are right.
func TestRefusedSettingsAreNoCrash(t *testing.T) {
	inWorldAlone(t, func(t *testing.T, w *world) {
		running(w)
		w.end()
		d := &session{fakeDocker: w.docker, dead: make(chan struct{})}
		for range crashLimit + 1 {
			w.starts++
			t.Setenv("INVOCATION_ID", w.invocation())
			if err := RefuseConfig(t.Context(), w.cfg, d, errors.New("bad settings")); err != nil {
				t.Fatal(err)
			}
			if w.stopJobsAfter() {
				t.Error("taken for a crash loop")
			}
			time.Sleep(5 * time.Second)
		}
		w.start(0)
		w.until("version 1", 2*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

// stop-jobs that could note what it did only in the run directory has still
// stopped what runs jobs: it does not fail.
func TestStopJobsNotedInMemory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to any directory")
	}
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.kill()
		if err := os.Chmod(w.cfg.stateDir, 0o500); err != nil { //nolint:gosec // a directory: read and search only
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(w.cfg.stateDir, 0o700) }() //nolint:gosec // a directory, as it was
		d := &session{fakeDocker: w.docker, dead: make(chan struct{})}
		if stopped, err := stopJobsNow(t.Context(), w.cfg, d, "test", false, "", w.bootID, time.Now()); err != nil || !stopped {
			t.Fatal(stopped, err)
		}
		if r, err := readRuns(w.cfg); r.Stopped == nil || r.Stopped.Why != "test" {
			t.Errorf("%+v, %v", r, err)
		}
	})
}

func TestWithoutNotedInRun(t *testing.T) {
	noted := &notedInRun{dir: "/run", err: errors.New("no space left on device")}
	other := errors.New("other")
	var warned []error
	warn := func(err error) { warned = append(warned, err) }
	if err := withoutNotedInRun(errors.Join(errors.Join(nil, noted), other), warn); err == nil || err.Error() != "other" || len(warned) != 1 {
		t.Errorf("%v, %v", err, warned)
	}
	if err := withoutNotedInRun(noted, warn); err != nil || len(warned) != 2 {
		t.Errorf("%v, %v", err, warned)
	}
	if err := withoutNotedInRun(fmt.Errorf("wrapped: %w", other), warn); !errors.Is(err, other) {
		t.Error(err)
	}
	if err := withoutNotedInRun(fmt.Errorf("wrapped: %w", noted), warn); err != nil || len(warned) != 3 {
		t.Errorf("%v, %v", err, warned)
	}
	if err := withoutNotedInRun(fmt.Errorf("wrapped: %w", errors.Join(noted, other)), warn); !errors.Is(err, other) || len(warned) != 3 {
		t.Errorf("%v, %v", err, warned)
	}
}

// On a Mac, an update on trial that ends before New does not count: the
// guard takes it back.
func TestStartingOnTrialOnAMac(t *testing.T) {
	inMacWorld(t, func(t *testing.T, m *macWorld) {
		macRunning(m)
		start := func(trial bool) {
			starting(m.cfg, newProcessHost(filepath.Join(m.cfg.stateDir, "launchd"), filepath.Join(m.cfg.runDir, "logs"), m.mac), m.bootID, trial, slog.Warn)
		}
		m.kill()
		start(true) // the end of the agent counts
		start(true) // the update's does not
		start(false)
		if r, err := readRuns(m.cfg); err != nil || len(r.Unclean) != 1 || r.Running == nil || r.Running.Trial {
			t.Errorf("%+v, %v", r, err)
		}
		start(false) // an end that is not on trial counts
		if r, err := readRuns(m.cfg); err != nil || len(r.Unclean) != 2 {
			t.Errorf("%+v, %v", r, err)
		}
	})
}
