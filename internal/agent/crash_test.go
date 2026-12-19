package agent

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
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
				if stopped, err = stopJobsNow(t.Context(), w.cfg, d, why, true, func() string { return strconv.Itoa(w.boots) }, time.Now()); err != nil {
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
		if r, err := readRuns(w.cfg.stateDir); err != nil || len(r.Unclean) != 2 || r.Held != nil {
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
		r, err := readRuns(w.cfg.stateDir)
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
		if stopped, err := stopJobsNow(t.Context(), w.cfg, d, why, false, func() string { return strconv.Itoa(w.boots) }, time.Now()); err != nil || !stopped {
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
		if r, err := readRuns(w.cfg.stateDir); err != nil || r.Stopped != nil {
			t.Errorf("%+v, %v", r, err)
		}
	})
}

// stop-jobs leaves alone what a running agent looks after.
func TestStopJobsBesideAnAgent(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		d := &session{fakeDocker: w.docker, dead: make(chan struct{})}
		if _, err := stopJobsNow(t.Context(), w.cfg, d, "test", false, nil, time.Now()); err != nil {
			t.Fatal(err)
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
	now := time.Now()
	begin := func(boot string, trial bool) runs {
		t.Helper()
		r, err := beginRun(dir, boot, trial, now)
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
	if r, err := beginRun(dir, "c", false, now); err == nil || r.Running == nil || r.Held != nil {
		t.Errorf("%+v, %v", r, err)
	}
	if r, err := readRuns(dir); err != nil || r.Running == nil {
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
