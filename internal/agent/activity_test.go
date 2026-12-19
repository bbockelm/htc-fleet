package agent

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/release"
)

// reporting is the sample release, with a component that reports.
func reporting(version string) *release.Release {
	r := sample(version)
	r.Components[1].Report = []string{"report"}
	return r
}

// activity waits until the machine is in a state, and returns what it does.
func (w *world) activity(state string) Activity {
	w.t.Helper()
	var last *Activity
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(time.Second) {
		synctest.Wait()
		if last = w.agent.overview().Activity; last != nil && last.State == state {
			return *last
		}
	}
	w.t.Fatalf("not %s after a minute: %+v", state, last)
	return Activity{}
}

func TestActivity(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(reporting("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		a := w.activity(StateReady)
		if len(a.Reports) != 1 || a.Reports[0].Component != "ep" || a.Reports[0].JobsDone == 0 {
			t.Errorf("reports %+v", a.Reports)
		}
		w.job()
		if a := w.activity(StateWorking); a.Why != "jobs have 1 core" {
			t.Errorf("working: %q", a.Why)
		}
		w.finishJobs()
		w.docker.mu.Lock()
		w.docker.reportOut = "JobsBlockedBy = owner\nJobsReason = \"the keyboard was used\"\n"
		w.docker.mu.Unlock()
		if a := w.activity(StateOwner); a.Why != "the keyboard was used" {
			t.Errorf("owner: %q", a.Why)
		}
		// One that cannot be read is no news.
		w.docker.mu.Lock()
		w.docker.reportOut = "no news"
		w.docker.mu.Unlock()
		time.Sleep(2 * reportFresh)
		synctest.Wait()
		if a := w.agent.overview().Activity; a == nil || a.State != "" || len(a.Reports) != 1 ||
			!strings.Contains(a.Reports[0].Error, "has no =") || a.Reports[0].JobsReason != "the keyboard was used" {
			t.Errorf("a failed report: %+v", a)
		}
		w.docker.mu.Lock()
		w.docker.reportOut = ""
		w.docker.mu.Unlock()
		w.activity(StateReady)
		// It reports once more as it stops.
		w.end()
		w.docker.mu.Lock()
		log := slices.Clone(w.docker.log)
		w.docker.mu.Unlock()
		i := slices.IndexFunc(log, func(s string) bool { return strings.HasPrefix(s, "stop ep") })
		if i < 1 || log[i-1] != "report ep" {
			t.Errorf("no report just before the stop: %s", strings.Join(log, ", "))
		}
		w.notRecorded("component.altered")
	})
}

// A pause is its own state, also while the components stop.
func TestActivityPaused(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(reporting("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.activity(StateReady)
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		if a := w.activity(StatePaused); a.Why != "paused by the owner" {
			t.Errorf("paused: %q", a.Why)
		}
	})
}

func TestClassify(t *testing.T) {
	ready := release.Report{}
	for _, c := range []struct {
		name    string
		f       facts
		reports []release.Report
		state   string
		why     string
	}{
		{"nothing known", facts{}, nil, "", ""},
		{"ready", facts{}, []release.Report{ready}, StateReady, "jobs may start; none is running"},
		{"work", facts{}, []release.Report{{CpusBusy: 4, GpusBusy: 1}}, StateWorking, "jobs have 4 cores and 1 GPU"},
		{"work in two", facts{}, []release.Report{{CpusBusy: 1}, {CpusBusy: 2}}, StateWorking, "jobs have 3 cores"},
		{"work while paused", facts{paused: "paused by the owner"}, []release.Report{{GpusBusy: 2}}, StateWorking, "jobs have 2 GPUs"},
		{"paused", facts{paused: "paused by the owner", problem: "x"}, []release.Report{ready}, StatePaused, "paused by the owner"},
		{"problem over update", facts{problem: "ep failed", updating: "vpn is starting"}, nil, StateProblem, "ep failed"},
		{"updating", facts{updating: "trying sample 2"}, []release.Report{ready}, StateUpdating, "trying sample 2"},
		{"owner", facts{}, []release.Report{{JobsBlockedBy: []string{"owner"}}}, StateOwner, "the owner is using the machine"},
		{"owner says why", facts{}, []release.Report{{JobsBlockedBy: []string{"memory"}, JobsReason: "only 1 GB is free"}}, StateOwner, "only 1 GB is free"},
		{"worst first", facts{}, []release.Report{{JobsBlockedBy: []string{"owner", "selftest"}}}, StateProblem, "the machine has not passed its self-test"},
		{"draining", facts{}, []release.Report{{JobsBlockedBy: []string{"draining"}}}, StateUpdating, "no more jobs start before the update"},
		{"unknown", facts{}, []release.Report{{JobsBlockedBy: []string{"gremlins"}}}, StateProblem, "jobs may not start: gremlins"},
	} {
		state, why := classify(c.f, c.reports)
		if state != c.state || why != c.why {
			t.Errorf("%s: %s, %q; want %s, %q", c.name, state, why, c.state, c.why)
		}
	}
}
