package agent

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/release"
)

const (
	// reportEvery is how often a component's report command runs.
	reportEvery = 30 * time.Second
	reportLimit = 20 * time.Second
	// promptReport limits the last report when components must stop soon.
	promptReport = 5 * time.Second
	// reportFresh is how old a report may be and still say what happens now.
	reportFresh = 2*reportEvery + reportLimit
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
// and what it means to people. Any other category is a problem.
var blockedBy = map[string]struct{ state, why string }{
	"owner":    {StateOwner, "the owner is using the machine"},
	"memory":   {StateOwner, "too little memory is free"},
	"disk":     {StateOwner, "too little disk space is free"},
	"load":     {StateOwner, "other programs keep the processors busy"},
	"draining": {StateUpdating, "no more jobs start before the update"},
	"fault":    {StateProblem, "something is wrong with the machine"},
	"unseen":   {StateProblem, "whether the owner is using the machine cannot be seen"},
	"selftest": {StateProblem, "the machine has not passed its self-test"},
	"vpn":      {StateProblem, "the VPN is not ready"},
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
// once every reportEvery.
func (e *engine) reports(ctx context.Context, v *view) {
	for _, b := range v.boxes {
		about := "report " + b.name
		if !b.Running() || len(b.meta.Report) == 0 || e.busy[about] != nil {
			continue
		}
		rec := e.record(b)
		if rec.Leaving {
			continue // its last report comes as it stops
		}
		if wait := time.Until(rec.reportTried.Add(reportEvery)); wait > 0 {
			v.again(wait)
			continue
		}
		rec.reportTried = time.Now()
		v.again(reportEvery)
		var got release.Report
		e.start(ctx, about, "report", reportLimit, func(ctx context.Context) (err error) {
			got, err = e.report(ctx, b)
			return err
		}, func(err error) { e.reported(b, rec, got, err) })
	}
}

// report runs a container's report command once.
func (e *engine) report(ctx context.Context, b *box) (release.Report, error) {
	code, out, err := e.docker.Exec(ctx, b.ID, b.meta.Report)
	if err != nil {
		return release.Report{}, err
	}
	if code != 0 {
		return release.Report{}, fmt.Errorf("%s exited with status %d%s", b.meta.Report[0], code, lastLine(out))
	}
	return release.ParseReport(out)
}

// reported keeps what a report said, or why there was none. The last report
// of a container is kept with it until it goes, also when this program
// restarts.
func (e *engine) reported(b *box, rec *record, got release.Report, err error) {
	if err != nil {
		if rec.reportErr != err.Error() {
			e.log.Warn("the report failed", "component", b.name, "error", err)
		}
		rec.reportErr = err.Error()
		return
	}
	rec.reportErr = ""
	changed := rec.Report == nil || !reflect.DeepEqual(*rec.Report, got)
	rec.Report, rec.ReportAt = &got, time.Now()
	if changed && !rec.Leaving { // the files of one that goes are deleted
		if err := e.files.saveRecord(b.name, rec); err != nil {
			e.log.Error("could not save a report", "component", b.name, "error", err)
		}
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
	a.State, a.Why = classify(e.facts(s, r), fresh)
	return a
}

// facts are what the agent knows of the machine's state apart from the
// reports. Each is empty, or says why it holds.
type facts struct {
	paused, problem, updating string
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
		f.problem = "the container runtime cannot be used: " + r.docker
	case r.isolation != "":
		f.problem = "the isolation of the release's networks is not in place: " + r.isolation
	case g.plan == nil && strings.HasPrefix(g.key, "nothing before "):
		f.updating = g.why
	case g.plan == nil:
		f.problem = g.why
	}
	for _, c := range r.status.Components {
		switch c.State {
		case "failed":
			if f.problem == "" {
				f.problem = strings.TrimSuffix(c.Name+" failed: "+c.Error, ": ")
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
	var blocked []string
	reason := ""
	for _, r := range reports {
		cpus += r.CpusBusy
		gpus += r.GpusBusy
		for _, c := range r.JobsBlockedBy {
			blocked = addOnce(blocked, c)
		}
		if len(r.JobsBlockedBy) > 0 && reason == "" {
			reason = r.JobsReason
		}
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
	state, why = StateReady, "jobs may start; none is running"
	rank := []string{StateProblem, StateUpdating, StateOwner, StateReady}
	for _, c := range blocked {
		b, ok := blockedBy[c]
		if !ok {
			b.state, b.why = StateProblem, "jobs may not start: "+c
		}
		if slices.Index(rank, b.state) < slices.Index(rank, state) {
			state, why = b.state, b.why
		}
	}
	if state != StateReady && reason != "" {
		why = reason
	}
	return state, why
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
