package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htc-fleet/api"
)

func keep(s string, _ int) string { return s }

var lim = ActivityLimits{Keep: 90 * 24 * time.Hour, PerHost: 10 << 20}

func span(start time.Time, minutes int, state, why string) api.ActivityRecord {
	return api.ActivityRecord{Interval: &api.ActivityInterval{Start: start, End: start.Add(time.Duration(minutes) * time.Minute), State: state, Why: why}}
}

func (x *timed) take(id, stream string, first int64, records ...api.ActivityRecord) int64 {
	x.t.Helper()
	next, err := x.TakeActivity(x.t.Context(), id, stream, first, records, lim, keep)
	if err != nil {
		x.t.Fatal(err)
	}
	return next
}

// show is a host's intervals as text: state from minute to minute.
func (x *timed) show(id string, from, to time.Time) string {
	x.t.Helper()
	ivs, err := x.Intervals(x.t.Context(), id, from, to)
	if err != nil {
		x.t.Fatal(err)
	}
	var out []string
	for _, iv := range ivs {
		out = append(out, fmt.Sprintf("%s %d-%d", iv.State, int(iv.Start.Sub(from)/time.Minute), int(iv.End.Sub(from)/time.Minute)))
	}
	return strings.Join(out, ", ")
}

func TestActivityIntervals(t *testing.T) {
	x := openTimed(t)
	id := x.host("a")
	t0 := x.at
	x.at = t0.Add(3 * time.Hour)
	// Pieces of one interval join; another state does not.
	if next := x.take(id, "s", 1, span(t0, 10, "ready", ""), span(t0.Add(10*time.Minute), 50, "ready", "")); next != 3 {
		t.Errorf("next %d", next)
	}
	x.take(id, "s", 3, span(t0.Add(time.Hour), 30, "working", "jobs have 4 cores"), span(t0.Add(90*time.Minute), 30, "working", "jobs have 4 cores"))
	// A batch that came before is not taken again.
	x.take(id, "s", 3, span(t0.Add(time.Hour), 30, "working", "jobs have 4 cores"), span(t0.Add(90*time.Minute), 30, "working", "jobs have 4 cores"))
	// Another stream does not take what is covered already.
	x.take(id, "t", 1, span(t0.Add(100*time.Minute), 40, "owner", ""))
	if got, want := x.show(id, t0, x.at), "ready 0-60, working 60-120, owner 120-140"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if got := x.show(id, t0.Add(30*time.Minute), t0.Add(70*time.Minute)); got != "ready 0-30, working 30-40" {
		t.Errorf("cut: %s", got)
	}
	x.take(id, "s", 5, api.ActivityRecord{Hour: &api.ActivityHour{Start: t0.Add(time.Hour), CPUCoreSeconds: 7200, JobsDone: 3, BytesIn: 10}},
		api.ActivityRecord{Hour: &api.ActivityHour{Start: t0.Add(time.Hour), CPUCoreSeconds: 100, BytesOut: 5}})
	hours, err := x.ActivityHours(t.Context(), nil, t0, x.at, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(hours) != 3 || hours[0].States["ready"] != time.Hour || hours[1].States["working"] != time.Hour ||
		hours[1].CPUCoreSeconds != 7300 || hours[1].JobsDone != 3 || hours[1].BytesIn != 10 || hours[1].BytesOut != 5 ||
		hours[2].States["owner"] != 20*time.Minute {
		t.Errorf("hours %+v", hours)
	}
	days, err := x.ActivityHours(t.Context(), []string{id}, t0, x.at, true)
	if err != nil || len(days) != 1 || days[0].States["working"] != time.Hour || days[0].CPUCoreSeconds != 7300 {
		t.Errorf("days %+v %v", days, err)
	}
	if other, err := x.ActivityHours(t.Context(), []string{"nobody"}, t0, x.at, false); err != nil || len(other) != 0 {
		t.Errorf("another host's: %+v %v", other, err)
	}
	last, err := x.ActivityNow(t.Context(), t0)
	if iv := last[id]; err != nil || iv.State != "owner" || !iv.End.Equal(t0.Add(140*time.Minute)) {
		t.Errorf("now %+v %v", last, err)
	}
}

func TestActivityRefused(t *testing.T) {
	x := openTimed(t)
	id := x.host("a")
	t0 := x.at
	for name, r := range map[string]api.ActivityRecord{
		"empty":     {},
		"both":      {Interval: span(t0, 1, "ready", "").Interval, Hour: &api.ActivityHour{Start: t0}},
		"off":       span(t0, 1, "off", ""),
		"backwards": span(t0, -1, "ready", ""),
		"future":    span(t0.Add(time.Hour), 1, "ready", ""),
		"half hour": {Hour: &api.ActivityHour{Start: t0.Add(30 * time.Minute)}},
		"negative":  {Hour: &api.ActivityHour{Start: t0, JobsDone: -1}},
		"too many":  {Hour: &api.ActivityHour{Start: t0, GPUSeconds: 3600 * 1000}},
	} {
		if _, err := x.TakeActivity(t.Context(), id, "s", 1, []api.ActivityRecord{r}, lim, keep); !errors.Is(err, ErrActivityBatch) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Too old to keep is no error.
	x.at = t0.Add(100 * 24 * time.Hour)
	if next := x.take(id, "s", 1, span(t0, 10, "ready", ""), api.ActivityRecord{Hour: &api.ActivityHour{Start: t0, JobsDone: 1}}); next != 3 {
		t.Errorf("next %d", next)
	}
	if hours, err := x.ActivityHours(t.Context(), nil, t0, x.at, true); err != nil || len(hours) != 0 {
		t.Errorf("kept %+v %v", hours, err)
	}
	if err := x.Revoke(t.Context(), Actor{Principal: "stan"}, id); err != nil {
		t.Fatal(err)
	}
	if _, err := x.TakeActivity(t.Context(), id, "s", 3, nil, lim, keep); !errors.Is(err, ErrRevoked) {
		t.Errorf("revoked: %v", err)
	}
}

func TestActivityKept(t *testing.T) {
	x := openTimed(t)
	id := x.host("a")
	t0 := x.at
	x.at = t0.Add(time.Hour)
	small := ActivityLimits{Keep: lim.Keep, PerHost: 20 * intervalBytes}
	var recs []api.ActivityRecord
	for i := range 30 {
		recs = append(recs, span(t0.Add(time.Duration(i)*time.Minute), 1, []string{"ready", "owner"}[i%2], ""))
	}
	if _, err := x.TakeActivity(t.Context(), id, "s", 1, recs, small, keep); err != nil {
		t.Fatal(err)
	}
	got := x.show(id, t0, x.at)
	if n := strings.Count(got, ",") + 1; n > 20 || !strings.HasSuffix(got, "owner 29-30") {
		t.Errorf("%d kept: %s", n, got)
	}
	// The hours keep what the intervals no longer show.
	hours, err := x.ActivityHours(t.Context(), nil, t0, x.at, false)
	if err != nil || len(hours) != 1 || hours[0].States["ready"] != 15*time.Minute {
		t.Errorf("hours %+v %v", hours, err)
	}
	// Pruning leaves the days.
	x.at = t0.Add(100 * 24 * time.Hour)
	if err := x.Prune(t.Context(), Lifetimes{Activity: lim.Keep, SessionIdle: time.Hour, Session: time.Hour, Approval: time.Hour,
		RoutineAudit: time.Hour, Trail: time.Hour, People: time.Hour, Login: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if got := x.show(id, t0, x.at); got != "" {
		t.Errorf("left %s", got)
	}
	hours, err = x.ActivityHours(t.Context(), nil, t0, x.at, false)
	days, derr := x.ActivityHours(t.Context(), nil, t0, x.at, true)
	if err != nil || derr != nil || len(hours) != 0 || len(days) != 1 || days[0].States["owner"] != 15*time.Minute {
		t.Errorf("hours %+v days %+v %v %v", hours, days, err, derr)
	}
	var n int64
	if err := x.read.QueryRowContext(t.Context(), `SELECT intervals FROM activity_usage WHERE host_id = ?`, id).Scan(&n); err != nil || n != 0 {
		t.Errorf("usage %d %v", n, err)
	}
}

func TestUncovered(t *testing.T) {
	for _, c := range []struct {
		taken [][2]int64
		want  string
	}{
		{nil, "[[0 10]]"},
		{[][2]int64{{0, 10}}, "[]"},
		{[][2]int64{{-5, 3}}, "[[3 10]]"},
		{[][2]int64{{2, 4}, {6, 8}}, "[[0 2] [4 6] [8 10]]"},
		{[][2]int64{{5, 20}}, "[[0 5]]"},
	} {
		if got := fmt.Sprint(uncovered(0, 10, c.taken)); got != c.want {
			t.Errorf("%v: %s, want %s", c.taken, got, c.want)
		}
	}
}

func TestMarkers(t *testing.T) {
	x := openTimed(t)
	id := x.host("a")
	t0 := x.at
	drain := event("zygote.component.draining", "agent", "success", t0.Add(time.Hour))
	drain.Reason = "paused by the owner"
	x.at = t0.Add(60 * time.Hour)
	for _, e := range []audit.AppEvent{event("zygote.release.proven", "agent", "success", t0.Add(30*time.Minute)), drain,
		event("zygote.component.started", "agent", "success", t0.Add(2*time.Hour)), event("zygote.owner.paused", "agent", "success", t0.Add(50*time.Hour))} {
		stream, lines := records(t, e.Time, e)
		if _, err := x.TakeTrail(t.Context(), id, stream, 1, lines, plenty, asIs); err != nil {
			t.Fatal(err)
		}
	}
	got, err := x.Markers(t.Context(), id, t0, t0.Add(24*time.Hour))
	if err != nil || len(got) != 2 || got[0].Event != "zygote.release.proven" || got[1].Event != "zygote.component.draining" ||
		!strings.Contains(got[1].Detail, "paused by the owner") || !got[1].At.Equal(t0.Add(time.Hour)) {
		t.Errorf("%+v %v", got, err)
	}
}
