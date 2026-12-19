package demo

import (
	"context"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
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

// pretendActivity makes up what a machine did from from to to, the same way
// every time: its owner by day, jobs now and then, an update on some days.
// Its hours are counted by source.
func pretendActivity(h *store.Host, from, to time.Time, source string) []api.ActivityRecord {
	var out []api.ActivityRecord
	var hours []*api.ActivityHour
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
			hr.JobsDone += int64(roll(h.ID, at, "done") * 3)
			hr.BytesIn += int64(roll(h.ID, at, "in") * 2e9)
			hr.BytesOut += int64(roll(h.ID, at, "out") * 2e8)
			if gpu {
				hr.GPUSeconds += seconds
			}
		}
	}
	for _, hr := range hours {
		out = append(out, api.ActivityRecord{Hour: hr})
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
// With most, it stops after the first most machines.
func pretendActive(ctx context.Context, db *store.Store, now time.Time, most int) error {
	hosts, err := db.Hosts(ctx)
	if err != nil {
		return err
	}
	last, err := db.ActivityNow(ctx, now.Add(-activityHistory))
	if err != nil {
		return err
	}
	lim := store.ActivityLimits{Keep: 90 * 24 * time.Hour, PerHost: 10 << 20}
	inTouch := 0
	for _, h := range hosts {
		if h.State != store.StateActive || h.Status == nil || now.Sub(h.SeenAt) > 30*time.Minute {
			continue
		}
		if most > 0 && inTouch == most {
			break
		}
		history := recentHistory
		if inTouch < fullHistory {
			history = activityHistory
		}
		inTouch++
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
	}
	return nil
}
