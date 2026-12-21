package demo

import (
	"context"
	"fmt"
	"hash/fnv"
	"os"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
	"github.com/bbockelm/htc-fleet/release"
	"github.com/htcondor/golang-htcondor/audit"
)

// activityStep is how long a pretend machine stays in one state.
const activityStep = 10 * time.Minute

// activityHistory is how far back the pretend machines' activity goes, for
// the first fullHistory machines; for the others, recentHistory. Made-up
// days of thousands of machines would keep the demo from starting for
// minutes.
const (
	activityHistory = 8 * 24 * time.Hour
	recentHistory   = 2 * time.Hour
	fullHistory     = 20
)

// roll is a number in [0, 1) that is the same for the same machine and time.
func roll(seed string, at time.Time, salt string) float64 {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%s|%d|%s", seed, at.Unix(), salt)
	return float64(h.Sum64()%1_000_000) / 1_000_000
}

// The access points and projects of pretend jobs; a job of "" has none.
var (
	pretendAPs      = []string{"ap1.example.edu", "ap2.example.edu"}
	pretendProjects = []string{"Genomics_Lab", "Climate_Models", ""}
)

// pretendActivity makes up what a machine did from from to to, the same way
// every time: its owner by day, jobs now and then, an update on some days.
// Its hours are counted by source.
func pretendActivity(h *store.Host, from, to time.Time, source string) []api.ActivityRecord {
	var out []api.ActivityRecord
	var hours []*api.ActivityHour
	jobs := map[*api.ActivityHour][]release.Job{}
	paused, failed := false, false
	if h.Status != nil {
		paused = h.Status.OwnerPaused
		for _, c := range h.Status.Components {
			failed = failed || c.State == "failed"
		}
	}
	cores := int64(max(h.Machine.CPUs/2, 1))
	gpu := h.Machine.GPU != ""
	for at := from.Truncate(activityStep); at.Before(to); at = at.Add(activityStep) {
		start, end := maxTime(at, from), minTime(at.Add(activityStep), to)
		if !start.Before(end) {
			continue
		}
		local := at.Local()
		day := local.Hour() >= 9 && local.Hour() < 18 && local.Weekday() != time.Saturday && local.Weekday() != time.Sunday
		iv := api.ActivityInterval{Start: start, End: end, State: api.ActivityReady}
		switch r := roll(h.ID, at.Truncate(time.Hour), "hour"); {
		case paused:
			iv.State, iv.Why = api.ActivityPaused, "paused by the owner"
		case failed:
			iv.State, iv.Why = api.ActivityProblem, "worker failed: exited with status 1 five times"
		case local.Hour() == 3 && roll(h.ID, at.Truncate(24*time.Hour), "update") < 0.2 && local.Minute() < 20:
			iv.State, iv.Why = api.ActivityUpdating, "trying sample 1.1"
		case day && r < 0.7:
			iv.State, iv.Why = api.ActivityOwner, "the keyboard or mouse was used in the last 15 minutes"
		case r < 0.75 || roll(h.ID, at, "job") < 0.3:
			iv.State, iv.Why = api.ActivityWorking, fmt.Sprintf("jobs have %d cores", cores)
			if gpu {
				iv.Why += " and 1 GPU"
			}
		}
		out = append(out, api.ActivityRecord{Interval: &iv})
		if iv.State == api.ActivityWorking {
			seconds := int64(end.Sub(start) / time.Second)
			if n := len(hours); n == 0 || !hours[n-1].Start.Equal(start.Truncate(time.Hour)) {
				hours = append(hours, &api.ActivityHour{Start: start.Truncate(time.Hour), Source: source})
			}
			hr := hours[len(hours)-1]
			hr.CPUCoreSeconds += cores * seconds
			done := int64(roll(h.ID, at, "done") * 3)
			hr.JobsDone += done
			for i := range done {
				pick := func(list []string, salt string) string { return list[int(roll(h.ID, at, salt)*float64(len(list)))] }
				jobs[hr] = append(jobs[hr], release.Job{AP: pick(pretendAPs, "ap"), ID: fmt.Sprintf("%d.%d", 1000+int(roll(h.ID, at, "cluster")*90000), i),
					Project: pick(pretendProjects, "project"), Start: start.Add(-time.Duration(roll(h.ID, at, "took")*4) * time.Hour), End: end,
					Ended: release.JobDone})
			}
			hr.BytesIn += int64(roll(h.ID, at, "in") * 2e9)
			hr.BytesOut += int64(roll(h.ID, at, "out") * 2e8)
			if gpu {
				hr.GPUSeconds += seconds
			}
		}
	}
	for _, hr := range hours {
		out = append(out, api.ActivityRecord{Hour: hr, Jobs: jobs[hr][:min(len(jobs[hr]), api.MaxActivityJobs)]})
	}
	return out
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// pretendActive adds made-up activity to the active machines that are in
// touch, from where each left off, or else from activityHistory ago for the
// first fullHistory of them and recentHistory ago for the rest, until now.
// Those first ones get the records of their updates as well, kept in dir
// while they are sent, and a few of them are favoured's. With most, it stops
// after the first most machines.
func pretendActive(ctx context.Context, db *store.Store, dir, favoured string, now time.Time, most int) error {
	hosts, err := db.Hosts(ctx)
	if err != nil {
		return err
	}
	hosts = favour(hosts, func(h *store.Host) bool { return h.Owner == favoured && inTouch(h, now) }, favouredFirst)
	last, err := db.ActivityNow(ctx, now.Add(-activityHistory))
	if err != nil {
		return err
	}
	lim := store.ActivityLimits{Keep: 90 * 24 * time.Hour, PerHost: 10 << 20}
	touching := 0
	for _, h := range hosts {
		if !inTouch(h, now) {
			continue
		}
		if most > 0 && touching == most {
			break
		}
		history, full := recentHistory, touching < fullHistory
		if full {
			history = activityHistory
		}
		touching++
		from := maxTime(now.Add(-history), h.CreatedAt)
		if iv, ok := last[h.ID]; ok {
			from = iv.End
		}
		stream := fmt.Sprintf("demo-%d", now.UnixNano())
		records := pretendActivity(h, from, now, stream)
		if len(records) == 0 {
			continue
		}
		if _, err := db.TakeActivity(ctx, h.ID, stream, 1, records, lim, func(s string, _ int) string { return s }); err != nil {
			return fmt.Errorf("machine %s: %w", h.ID, err)
		}
		if full {
			if err := pretendMarks(ctx, db, dir, h, from, now); err != nil {
				return fmt.Errorf("machine %s: %w", h.ID, err)
			}
		}
	}
	return nil
}

// pretendMarks adds to a machine's trail its updates from from to to, those
// that pretendActivity shows: the worker drained, then the release proven.
// Now and then the agent was updated the hour after.
func pretendMarks(ctx context.Context, db *store.Store, dir string, h *store.Host, from, to time.Time) error {
	type mark struct {
		at                    time.Time
		event, target, reason string
		details               map[string]any
	}
	var marks []mark
	for at := from.Truncate(activityStep); at.Before(to); at = at.Add(activityStep) {
		local := at.Local()
		if local.Hour() != 3 || local.Minute() != 0 || roll(h.ID, at.Truncate(24*time.Hour), "update") >= 0.2 {
			continue
		}
		if at.Before(from) || !at.Add(20*time.Minute).Before(to) {
			continue
		}
		marks = append(marks,
			mark{at, "zygote.component.draining", "ep", "release sample 1.1", map[string]any{"LimitSeconds": 600}},
			mark{at.Add(20 * time.Minute), "zygote.release.proven", "sha256:demo", "", map[string]any{"Name": "sample", "Version": "1.1", "Epoch": 1}})
		if roll(h.ID, at, "agent") < 0.3 {
			marks = append(marks, mark{at.Add(time.Hour), "zygote.update.proven", "sha256:agent", "", map[string]any{"Version": "1.1.0"}})
		}
	}
	if len(marks) == 0 {
		return nil
	}
	sub, err := os.MkdirTemp(dir, "marks-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(sub) }()
	t, err := testhost.OpenTrail(sub, h.Machine.Hostname)
	if err != nil {
		return err
	}
	defer func() { _ = t.Close() }()
	for _, m := range marks {
		e := audit.NewAppEvent(m.event, "agent")
		e.Time, e.Target, e.Outcome, e.Reason, e.Details = m.at, m.target, audit.OutcomeSuccess, m.reason, m.details
		t.Note(e)
	}
	b, err := t.Batch(ctx, 1, len(marks)+10)
	if err != nil {
		return err
	}
	_, err = db.TakeTrail(ctx, h.ID, b.StreamID, b.First, b.Lines, store.TrailLimits{PerHost: 10 << 20, Total: 1 << 30}, func(s string, _ int) string { return s })
	return err
}

// favouredFirst is how many of the machines with days of activity are the
// favoured person's.
const favouredFirst = 5

// favour puts the first n hosts that ok takes first.
func favour(hosts []*store.Host, ok func(*store.Host) bool, n int) []*store.Host {
	var first, rest []*store.Host
	for _, h := range hosts {
		if len(first) < n && ok(h) {
			first = append(first, h)
		} else {
			rest = append(rest, h)
		}
	}
	return append(first, rest...)
}

// inTouch says whether a pretend machine is active and in touch.
func inTouch(h *store.Host, now time.Time) bool {
	return h.State == store.StateActive && h.Status != nil && now.Sub(h.SeenAt) <= 30*time.Minute
}
