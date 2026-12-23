package agent

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/release"
)

// reporting is the sample release, with a component that reports.
func reporting() *release.Release {
	r := sample("1")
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
		g := w.want(reporting())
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
		// A stop does not wait for a report.
		w.docker.mu.Lock()
		before := w.docker.reports
		w.docker.mu.Unlock()
		w.end()
		w.docker.mu.Lock()
		after := w.docker.reports
		w.docker.mu.Unlock()
		if after != before {
			t.Errorf("%d reports as it stopped", after-before)
		}
		w.notRecorded("component.altered")
	})
}

// A pause is its own state, also while the components stop.
func TestActivityPaused(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(reporting())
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
		{"metered", facts{}, []release.Report{{JobsBlockedBy: []string{"metered"}}}, StateOwner, "the network is metered"},
		{"outside the lending hours", facts{}, []release.Report{{JobsBlockedBy: []string{"schedule"}}}, StatePaused, "outside the hours this machine is lent"},
		{"the hours before the owner", facts{}, []release.Report{{JobsBlockedBy: []string{"owner", "schedule"}, JobsReason: "outside the hours this machine is lent, until Mon 18:00"}},
			StatePaused, "outside the hours this machine is lent, until Mon 18:00"},
		{"a problem before the hours", facts{}, []release.Report{{JobsBlockedBy: []string{"schedule", "fault"}}}, StateProblem, "something is wrong with the machine"},
		{"other", facts{}, []release.Report{{JobsBlockedBy: []string{release.OtherBlock}}}, StateProblem, "jobs may not start"},
		{"unknown", facts{}, []release.Report{{JobsBlockedBy: []string{"gremlins"}}}, StateProblem, "jobs may not start"},
		{"starting", facts{}, []release.Report{ready, {JobsBlockedBy: []string{"starting"}}}, StateUpdating, "the machine is getting ready for jobs"},
		{"the reason of the worst", facts{}, []release.Report{
			{JobsBlockedBy: []string{"owner"}, JobsReason: "the keyboard was used"},
			{JobsBlockedBy: []string{"fault"}, JobsReason: "there is no network chtc-jobs"},
			{JobsBlockedBy: []string{"memory"}, JobsReason: "only 1 GB is free"},
		}, StateProblem, "there is no network chtc-jobs"},
		{"the worst without a reason", facts{}, []release.Report{
			{JobsBlockedBy: []string{"owner"}, JobsReason: "the keyboard was used"}, {JobsBlockedBy: []string{"vpn"}},
		}, StateProblem, "the VPN is not ready"},
		{"too many cores", facts{}, []release.Report{{CpusBusy: math.MaxInt64}, {CpusBusy: math.MaxInt64}}, StateWorking,
			fmt.Sprintf("jobs have %d cores", int64(math.MaxInt64))},
	} {
		state, why := classify(c.f, c.reports)
		if state != c.state || why != c.why {
			t.Errorf("%s: %s, %q; want %s, %q", c.name, state, why, c.state, c.why)
		}
	}
}

// A report that hangs is not run again until it ends.
func TestActivityReportHangs(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.activity(StateReady)
		hang := make(chan struct{})
		w.docker.mu.Lock()
		w.docker.reportHangs = hang
		before := w.docker.reports
		w.docker.mu.Unlock()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		w.docker.mu.Lock()
		ran := w.docker.reports - before
		w.docker.reportHangs = nil
		w.docker.mu.Unlock()
		if a := w.agent.overview().Activity; ran != 1 || a == nil || len(a.Reports) != 1 || !strings.Contains(a.Reports[0].Error, "has not ended") {
			t.Errorf("%d reports ran; %+v", ran, a)
		}
		close(hang)
		time.Sleep(time.Minute)
		synctest.Wait()
		if a := w.agent.overview().Activity; a == nil || a.State != StateReady || a.Reports[0].Error != "" {
			t.Errorf("after it ended: %+v", a)
		}
	})
}

// Reports are saved with the record at most once a minute, and as the agent
// leaves; never over the record of another container.
func TestActivitySaved(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.activity(StateReady)
		saved := func() *record {
			var rec record
			if err := readJSON(filepath.Join(w.cfg.stateDir, "components", "ep", "record"), &rec); err != nil {
				t.Fatal(err)
			}
			return &rec
		}
		// Each report differs, as JobsDone counts them.
		first := saved()
		if first.Report == nil {
			t.Fatal("the first report was not saved")
		}
		time.Sleep(reportEvery + time.Second)
		synctest.Wait()
		if got := saved(); got.Report.JobsDone != first.Report.JobsDone {
			t.Errorf("saved again after %v", reportEvery)
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if got := saved(); got.Report.JobsDone == first.Report.JobsDone {
			t.Error("not saved after a minute")
		}
		time.Sleep(reportEvery + time.Second)
		synctest.Wait()
		latest := w.agent.overview().Activity.Reports[0].JobsDone
		w.kill()
		if got := saved(); got.Report.JobsDone != latest {
			t.Errorf("as it left: %d, not %d", got.Report.JobsDone, latest)
		}

		// One that is not the component's record is not saved over.
		w.start(0)
		w.activity(StateReady)
		rec := saved()
		rec.Container = "another"
		if err := writeJSON(filepath.Join(w.cfg.stateDir, "components", "ep", "record"), rec); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if got := saved(); got.Container != "another" {
			t.Errorf("saved over: %+v", got)
		}
	})
}

// Each category that a report may give has a state.
func TestEveryCategoryHasAState(t *testing.T) {
	for _, c := range append(release.BlockedBy, release.OtherBlock) {
		if _, ok := blockedBy[c]; !ok {
			t.Errorf("%s has no state", c)
		}
	}
	if len(blockedBy) != len(release.BlockedBy)+1 {
		t.Errorf("%d states for %d categories", len(blockedBy), len(release.BlockedBy)+1)
	}
}

// A report that hangs does not hold up stopping.
func TestStopWhileAReportHangs(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.activity(StateReady)
		hang := make(chan struct{})
		defer close(hang)
		w.docker.mu.Lock()
		w.docker.reportHangs = hang
		w.docker.mu.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()
		start := time.Now()
		w.end()
		if took := time.Since(start); took > 30*time.Second {
			t.Errorf("stopping took %v", took)
		}
	})
}
