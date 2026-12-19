package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htc-fleet/internal/docker"
)

// An agent that keeps ending without exiting cleanly, as when it panics or is
// killed, stops the components that run jobs at its next start, before
// anything else, and starts them again once it has run for a while and the
// isolation is in place.
const (
	crashLimit  = 3                // ends without a clean exit...
	crashWindow = 10 * time.Minute // ...within this
	calmFor     = 5 * time.Minute  // a run that lasts this long has recovered
	stopJobsFor = time.Minute      // the most that stopping the jobs takes, within systemd's TimeoutStopSec
)

// runs is what the agent knows of its own runs, in the state directory's
// file "runs". stop-jobs writes it too; both hold the lock.
type runs struct {
	// Running is set while an agent runs. One that the next start finds was
	// left by an agent that did not exit cleanly.
	Running *runMark `json:"running,omitempty"`
	// Unclean are when recent runs of boot Boot were found to have ended so.
	Unclean []time.Time `json:"unclean,omitempty"`
	Boot    string      `json:"boot,omitempty"`
	// Held is set while the components that run jobs are kept stopped.
	Held *held `json:"held,omitempty"`
	// Stopped is what stop-jobs did, until an agent has reported it.
	Stopped *stopped `json:"stopped,omitempty"`
}

type runMark struct {
	Boot  string    `json:"boot"` // the boot it began in
	Since time.Time `json:"since"`
	// Trial is an update that has yet to prove itself. Its end does not
	// count: the guard takes it back if it fails.
	Trial bool `json:"trial,omitempty"`
}

type held struct {
	Since  time.Time `json:"since"`
	Reason string    `json:"reason"`
}

type stopped struct {
	At         time.Time `json:"at"`
	Why        string    `json:"why"`
	Components []string  `json:"components,omitempty"`
	Error      string    `json:"error,omitempty"`
}

func runsFile(stateDir string) string { return filepath.Join(stateDir, "runs") }

func readRuns(stateDir string) (runs, error) {
	var r runs
	err := readJSON(runsFile(stateDir), &r)
	return r, err
}

// beginRun notes that an agent starts, and whether the one before it ended
// without a clean exit in the same boot. It returns what is known: Held is
// set if the components that run jobs are to stay stopped. The lock is held.
func beginRun(stateDir, boot string, trial bool, now time.Time) (runs, error) {
	return endRun(stateDir, boot, now, &runMark{Boot: boot, Since: now, Trial: trial})
}

// endRun counts the end of the run that the file says is running, if it did
// not exit cleanly, and sets Held if that makes crashLimit in crashWindow.
// next is the run that begins now, if any. stop-jobs counts the end when
// systemd tells it of one; otherwise the next start does. The lock is held.
func endRun(stateDir, boot string, now time.Time, next *runMark) (runs, error) {
	r, err := readRuns(stateDir)
	if err != nil {
		// What cannot be read says nothing; it is written anew.
		r = runs{}
	}
	if r.Boot != boot {
		r.Unclean, r.Boot = nil, boot
	}
	if m := r.Running; m != nil && !m.Trial && m.Boot == boot {
		r.Unclean = append(r.Unclean, now)
	}
	r.Unclean = slices.DeleteFunc(r.Unclean, func(t time.Time) bool { return now.Sub(t) > crashWindow || t.After(now) })
	if len(r.Unclean) >= crashLimit && r.Held == nil {
		r.Held = &held{Since: now, Reason: fmt.Sprintf(
			"htc-zygote ended without exiting cleanly %d times in %s", len(r.Unclean), crashWindow)}
	}
	r.Running = next
	return r, errors.Join(err, writeJSON(runsFile(stateDir), &r))
}

// changeRuns changes the file. The lock is held.
func changeRuns(stateDir string, f func(*runs)) error {
	r, err := readRuns(stateDir)
	if err != nil {
		r = runs{}
	}
	f(&r)
	return writeJSON(runsFile(stateDir), &r)
}

// bootID tells one boot of the machine from another: an ID that it keeps in
// the run directory, which every boot empties, also that of a machine in a
// container. Without it, the kernel's. If it cannot tell, it is empty, and
// every end counts. The lock is held.
func bootID(runDir string) string {
	path := filepath.Join(runDir, "boot")
	if id, err := os.ReadFile(path); err == nil && len(id) > 0 { //nolint:gosec // our own directory
		return string(id)
	}
	id := rand.Text()
	if os.MkdirAll(runDir, 0o755) == nil && os.WriteFile(path, []byte(id), 0o644) == nil { //nolint:gosec // not a secret
		return id
	}
	if id, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		return strings.TrimSpace(string(id))
	}
	return machineBoot()
}

// Ended notes that this run of the agent ends cleanly: what it runs goes on,
// or it stopped it, as it meant to. The lock must still be held.
func (a *Agent) Ended() {
	if err := changeRuns(a.cfg.stateDir, func(r *runs) { r.Running = nil }); err != nil {
		a.log.Error("could not note that the agent ends cleanly", "error", err)
	}
}

// runsJobs reports whether a component starts jobs: it has a job label, or it
// is a process, as HTCondor on a Mac.
func runsJobs(m *meta, processes bool) bool { return m.JobLabel != "" || processes }

// stopJobs stops the components that run jobs, and removes their jobs'
// containers, without an agent. Whatever else runs, as the isolation's
// guard, goes on. It notes in each record that the exit was not the
// component's doing, and returns the components it stopped. The lock is held.
func stopJobs(ctx context.Context, cfg *Config, d dockerAPI) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, stopJobsFor)
	defer cancel()
	list, err := d.Containers(ctx, labelComponent)
	if err != nil {
		return nil, err
	}
	_, processes := d.(*processHost)
	files := &shared{state: cfg.stateDir}
	var labels, names []string
	var errs []error
	for _, c := range list {
		var m meta
		_ = json.Unmarshal([]byte(c.Labels[labelMeta]), &m)
		if !runsJobs(&m, processes) {
			continue
		}
		name := c.Labels[labelComponent]
		if m.JobLabel != "" {
			labels = append(labels, m.JobLabel)
		}
		rec := files.record(name)
		if rec.Container != c.ID {
			rec = &record{Container: c.ID}
		}
		if !rec.Stopped {
			rec.Stopped = true
			errs = append(errs, files.saveRecord(name, rec))
		}
		if !c.Running() {
			continue
		}
		if err := d.Stop(ctx, c.ID, promptStop); err != nil && !docker.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		names = append(names, name)
	}
	// Also those of components that are gone, as far as the state says.
	if st, err := openStore(cfg.stateDir); err == nil {
		labels = append(labels, st.get().JobLabels...)
	}
	slices.Sort(labels)
	for _, label := range slices.Compact(labels) {
		_, err := removeLabelled(ctx, d, label)
		errs = append(errs, err)
	}
	return names, errors.Join(errs...)
}

// StopJobs is htc-zygote stop-jobs. It stops the components that run jobs,
// as stopJobs does, unless an agent runs; why is noted for the next agent to
// report. crashed says that systemd runs it because the agent ended without a
// clean exit: then the end is counted, and the components stop only if that
// makes a crash loop. One end or two leave everything running for the next
// agent to adopt. It reports whether it stopped them.
func StopJobs(ctx context.Context, cfg *Config, why string, crashed bool) (bool, error) {
	return stopJobsNow(ctx, cfg, NewRuntime(cfg), why, crashed, func() string { return bootID(cfg.runDir) }, time.Now())
}

func stopJobsNow(ctx context.Context, cfg *Config, d dockerAPI, why string, crashed bool, boot func() string, now time.Time) (bool, error) {
	unlock, err := lock(cfg.stateDir)
	if errors.Is(err, ErrRunning) {
		return false, nil // it looks after them
	}
	if err != nil {
		return false, err
	}
	defer unlock()
	if crashed {
		r, err := endRun(cfg.stateDir, boot(), now, nil)
		if r.Held == nil {
			return false, err
		}
		why = r.Held.Reason + "; the last: " + why
	}
	names, err := stopJobs(ctx, cfg, d)
	s := &stopped{At: now.UTC(), Why: why, Components: names}
	if err != nil {
		s.Error = err.Error()
	}
	return true, errors.Join(err, changeRuns(cfg.stateDir, func(r *runs) { r.Stopped = s }))
}

// WhyStopJobs says, from what systemd tells ExecStopPost, how the agent
// ended, or that stop-jobs has nothing to do: the agent exited cleanly.
// Without any of it, somebody asked.
func WhyStopJobs(result, code, status string) (string, bool) {
	switch result {
	case "success":
		return "", false
	case "":
		return "htc-zygote stop-jobs was run", true
	}
	why := "htc-zygote ended without exiting cleanly (" + result
	if code != "" {
		why += ": " + strings.TrimSpace(code+" "+status)
	}
	return why + ")", true
}

// heldBack starts the agent's run as beginRun says. If the components that
// run jobs are to stay stopped, it stops them now, before anything else. It
// returns what to hold, if anything, and what stop-jobs did since the last
// run.
func heldBack(cfg *Config, d dockerAPI, boot string, trial bool, log func(msg string, args ...any)) (*held, *stopped) {
	r, err := beginRun(cfg.stateDir, boot, trial, time.Now())
	if err != nil {
		log("could not note the start of this run", "error", err)
	}
	if r.Held == nil {
		return nil, r.Stopped
	}
	log("the components that run jobs stay stopped", "why", r.Held.Reason)
	if _, err := stopJobs(context.Background(), cfg, d); err != nil {
		log("could not stop the components that run jobs; the agent goes on trying", "error", err)
	}
	return r.Held, r.Stopped
}

// holds reports whether a component that runs jobs is kept stopped.
func (e *engine) holds(m *meta) bool {
	_, processes := e.docker.(*processHost)
	return e.held != nil && runsJobs(m, processes)
}

// release ends the hold once this run has lasted calmFor and the isolation of
// what runs is in place. Until then it says why the components wait.
func (e *engine) release(v *view) string {
	if e.held == nil {
		return ""
	}
	left := calmFor - time.Since(e.began)
	isolated, _ := e.isolated()
	if left <= 0 && isolated {
		e.log.Info("htc-zygote has run cleanly for a while; the components that run jobs start again", "held_since", e.held.Since)
		e.trail.record(auditJobsResumed, audit.AppEvent{Subject: "agent", Reason: e.held.Reason})
		e.held = nil
		if err := changeRuns(e.cfg.stateDir, func(r *runs) { r.Held, r.Unclean = nil, nil }); err != nil {
			e.log.Error("could not note that the components that run jobs may start", "error", err)
		}
		return ""
	}
	why := e.held.Reason + "; the components that run jobs stay stopped until it has run for " + calmFor.String()
	if left > 0 {
		v.again(left)
	} else {
		why += " and the isolation is in place"
	}
	return why
}
