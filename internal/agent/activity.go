package agent

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/bbockelm/htc-fleet/internal/docker"
	"github.com/bbockelm/htc-fleet/release"
)

const (
	// reportEvery is how often a component's report command runs.
	reportEvery = 30 * time.Second
	// A report that takes longer than reportLimit hangs. A process's is
	// killed then; Docker cannot stop a command that it runs in a container,
	// so no other report starts until it ends, or until reportHang.
	reportLimit = 20 * time.Second
	reportHang  = 24 * time.Hour
	// reportFresh is how old a report may be and still say what happens now.
	reportFresh = 2*reportEvery + reportLimit
	// saveReports is how often a container's record is saved for its
	// reports at most.
	saveReports = time.Minute
)

// The states of a machine. When more than one holds, the first wins: a job
// that still runs while the machine is paused or drains is work.
const (
	StateWorking  = "working"
	StatePaused   = "paused"
	StateProblem  = "problem"
	StateUpdating = "updating"
	StateOwner    = "owner"
	StateReady    = "ready"
)

// What each category of JobsBlockedBy makes of a machine with no job running,
// and what it means to people. release.ParseReport makes any other category
// release.OtherBlock, a problem.
var blockedBy = map[string]struct{ state, why string }{
	"owner":            {StateOwner, "the owner is using the machine"},
	"memory":           {StateOwner, "too little memory is free"},
	"disk":             {StateOwner, "too little disk space is free"},
	"load":             {StateOwner, "other programs keep the processors busy"},
	"metered":          {StateOwner, "the network is metered"},
	"schedule":         {StatePaused, "outside the hours this machine is lent"},
	"draining":         {StateUpdating, "no more jobs start before the update"},
	"starting":         {StateUpdating, "the machine is getting ready for jobs"},
	"fault":            {StateProblem, "something is wrong with the machine"},
	"unseen":           {StateProblem, "whether the owner is using the machine cannot be seen"},
	"selftest":         {StateProblem, "the machine has not passed its self-test"},
	"vpn":              {StateProblem, "the VPN is not ready"},
	release.OtherBlock: {StateProblem, "jobs may not start"},
}

// Activity is what the machine does at the moment.
type Activity struct {
	// State is one of the State constants. Empty: no component reports, and
	// nothing else says.
	State string `json:"state,omitempty"`
	Why   string `json:"why,omitempty"`
	// Reports are the last reports of the running components that have a
	// report command.
	Reports []ComponentReport `json:"reports,omitempty"`

	doing doing // what the service is told
	at    time.Time
}

// ComponentReport is the last report from a component's container. The
// counters are totals since the container started.
type ComponentReport struct {
	Component string    `json:"component"`
	Container string    `json:"container"`
	At        time.Time `json:"at,omitzero"` // zero if none has come
	Error     string    `json:"error,omitempty"`
	release.Report
}

// reports runs the report command of each running container that has one,
// once every reportEvery, and saves what the reports said now and then.
func (e *engine) reports(ctx context.Context, v *view) {
	for _, b := range v.boxes {
		about := "report " + b.name
		if !b.Running() || len(b.meta.Report) == 0 {
			continue
		}
		rec := e.record(b)
		if rec.Leaving {
			continue
		}
		if rec.unsaved && time.Since(rec.savedAt) >= saveReports {
			e.saveReport(b.name, rec)
		} else if rec.unsaved {
			v.again(time.Until(rec.savedAt.Add(saveReports)))
		}
		if e.busy[about] != nil {
			if hung := "the report has not ended after " + reportLimit.String(); time.Since(rec.reportTried) >= reportLimit && rec.reportErr != hung {
				e.log.Warn("a report hangs; no other starts until it ends", "component", b.name)
				rec.reportErr = hung
			}
			continue
		}
		if wait := time.Until(rec.reportTried.Add(reportEvery)); wait > 0 {
			v.again(wait)
			continue
		}
		rec.reportTried = time.Now()
		v.again(min(reportEvery, reportLimit))
		limit := reportHang
		if k, ok := e.docker.(interface{ killsExecs() bool }); ok && k.killsExecs() {
			limit = reportLimit
		}
		var got release.Report
		e.start(ctx, about, "report", limit, func(ctx context.Context) (err error) {
			got, err = e.report(ctx, b)
			return err
		}, func(err error) { e.reported(b, rec, got, err) })
	}
}

// saveReport saves the record of a container for what its reports said,
// unless it is no longer the component's.
func (e *engine) saveReport(name string, rec *record) {
	rec.unsaved = false
	if rec.Leaving {
		return // the files of one that goes are deleted
	}
	rec.savedAt = time.Now()
	if _, err := e.files.updateRecord(name, rec); err != nil {
		e.log.Error("could not save a report", "component", name, "error", err)
	}
}

// saveReports saves the reports that are not saved yet.
func (e *engine) saveReports() {
	for _, rec := range e.records {
		if rec.unsaved {
			e.saveReport(rec.name, rec)
		}
	}
}

// report runs a container's report command once.
func (e *engine) report(ctx context.Context, b *box) (release.Report, error) {
	code, out, err := e.docker.Exec(docker.CutOutput(ctx), b.ID, b.meta.Report)
	if err != nil {
		return release.Report{}, err
	}
	if code != 0 {
		return release.Report{}, fmt.Errorf("%s exited with status %d%s", b.meta.Report[0], code, lastLine(out))
	}
	if len(out) >= min(release.MaxReport, docker.MaxExecOutput) {
		return release.Report{}, fmt.Errorf("the report has %d bytes or more, too many to read", len(out))
	}
	return release.ParseReport(out)
}

// reported keeps what a report said, or why there was none. The last report
// of a container is kept with it until it goes, also when this program
// restarts.
func (e *engine) reported(b *box, rec *record, got release.Report, err error) {
	if err != nil {
		// What the command printed is in the error, and goes to terminals.
		why := strings.Map(func(c rune) rune {
			if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) {
				return -1
			}
			return c
		}, err.Error())
		if rec.reportErr != why {
			e.log.Warn("the report failed", "component", b.name, "error", why)
		}
		rec.reportErr = why
		return
	}
	rec.reportErr, rec.name = "", b.name
	if rec.Report == nil || !reflect.DeepEqual(*rec.Report, got) {
		rec.unsaved = true
	}
	rec.Report, rec.ReportAt = &got, time.Now()
	e.heard(b, &got)
	if rec.unsaved && time.Since(rec.savedAt) >= saveReports {
		e.saveReport(b.name, rec)
	}
}

// activity says what the machine does at the moment.
func (e *engine) activity(s *State, r *report, v *view) Activity {
	var a Activity
	var fresh []release.Report
	for _, b := range v.boxes {
		if !b.Running() || len(b.meta.Report) == 0 {
			continue
		}
		rec := e.record(b)
		cr := ComponentReport{Component: b.name, Container: b.ID, Error: rec.reportErr}
		if rec.Report != nil {
			cr.Report, cr.At = *rec.Report, rec.ReportAt
			if time.Since(rec.ReportAt) < reportFresh {
				fresh = append(fresh, *rec.Report)
			}
		}
		a.Reports = append(a.Reports, cr)
	}
	f := e.facts(s, r)
	a.State, a.Why = classify(f, fresh)
	a.doing, a.at = f.doing(fresh), time.Now()
	if e.stopping && a.doing.state != StateWorking {
		a.doing = doing{} // it is about to be off
	}
	return a
}

// lastReport takes a container's report once more before it is stopped, for
// the jobs that ended since the one before.
func (e *engine) lastReport(ctx context.Context, b *box) {
	if len(b.meta.Report) == 0 || e.goal.prompt || e.busy["report "+b.name] != nil {
		e.stop(ctx, b)
		return
	}
	rec := e.record(b)
	var got release.Report
	e.start(ctx, b.name, "last report", reportLimit, func(ctx context.Context) (err error) {
		got, err = e.report(ctx, b)
		return err
	}, func(err error) {
		e.reported(b, rec, got, err)
		e.stop(ctx, b)
	})
}

// facts are what the agent knows of the machine's state apart from the
// reports. Each is empty, or says why it holds.
type facts struct {
	paused, problem, updating string
	// plain is problem without what programs said of it, which may be
	// anything.
	plain string
}

func (e *engine) facts(s *State, r *report) (f facts) {
	g := r.goal
	switch {
	case s.Paused:
		f.paused = "paused by the owner"
	case s.Desired != nil && s.Desired.Suspended:
		f.paused = "suspended by the service"
	}
	switch {
	case r.docker != "":
		f.plain = "the container runtime cannot be used"
		f.problem = f.plain + ": " + r.docker
	case r.isolation != "":
		f.plain = "the isolation of the release's networks is not in place"
		f.problem = f.plain + ": " + r.isolation
	case g.plan == nil && strings.HasPrefix(g.key, "nothing before "):
		f.updating = g.why
	case g.plan == nil:
		f.problem, f.plain = g.why, g.why
	}
	for _, c := range r.status.Components {
		switch c.State {
		case "failed":
			if f.problem == "" {
				f.plain = c.Name + " failed"
				f.problem = strings.TrimSuffix(f.plain+": "+c.Error, ": ")
			}
		case "draining", "starting", "waiting":
			if f.updating == "" {
				f.updating = c.Name + " is " + c.State
			}
		}
	}
	switch {
	case f.updating != "":
	case g.trial && g.plan != nil:
		f.updating = "trying " + g.plan.rel.Name + " " + g.plan.rel.Version
	case e.program.trial != nil:
		f.updating = "trying an update of htc-zygote"
	}
	return f
}

// classify decides the state of the machine, and why.
func classify(f facts, reports []release.Report) (state, why string) {
	var cpus, gpus int64
	for _, r := range reports {
		cpus = addUpTo(cpus, r.CpusBusy)
		gpus = addUpTo(gpus, r.GpusBusy)
	}
	switch {
	case cpus > 0 || gpus > 0:
		return StateWorking, busy(cpus, gpus)
	case f.paused != "":
		return StatePaused, f.paused
	case f.problem != "":
		return StateProblem, f.problem
	case f.updating != "":
		return StateUpdating, f.updating
	case len(reports) == 0:
		return "", ""
	}
	// The reason is that of the report whose category decides the state.
	state, why = StateReady, "jobs may start; none is running"
	rank := []string{StateProblem, StateUpdating, StatePaused, StateOwner, StateReady}
	for _, r := range reports {
		for _, c := range r.JobsBlockedBy {
			b, ok := blockedBy[c]
			if !ok {
				b = blockedBy[release.OtherBlock]
			}
			if slices.Index(rank, b.state) < slices.Index(rank, state) {
				state, why = b.state, cmp.Or(r.JobsReason, b.why)
			}
		}
	}
	return state, why
}

// addUpTo adds two counters of zero or more, and stops at the largest.
func addUpTo(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// busy says what running jobs have.
func busy(cpus, gpus int64) string {
	var what []string
	if cpus > 0 {
		what = append(what, plural(cpus, "core"))
	}
	if gpus > 0 {
		what = append(what, plural(gpus, "GPU"))
	}
	return "jobs have " + strings.Join(what, " and ")
}

func plural(n int64, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}
