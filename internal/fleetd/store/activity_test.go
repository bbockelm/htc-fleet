package store

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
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
	x.take(id, "s", 5, api.ActivityRecord{Hour: &api.ActivityHour{Start: t0.Add(time.Hour), Source: "a", CPUCoreSeconds: 7200, JobsDone: 3, BytesIn: 10}},
		api.ActivityRecord{Hour: &api.ActivityHour{Start: t0.Add(time.Hour), Source: "b", CPUCoreSeconds: 100, BytesOut: 5}})
	hours, err := x.ActivitySums(t.Context(), nil, t0, x.at, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(hours) != 3 || hours[0].States["ready"] != time.Hour || hours[1].States["working"] != time.Hour ||
		hours[1].CPUCoreSeconds != 7300 || hours[1].JobsDone != 3 || hours[1].BytesIn != 10 || hours[1].BytesOut != 5 ||
		hours[2].States["owner"] != 20*time.Minute {
		t.Errorf("hours %+v", hours)
	}
	days, err := x.ActivitySums(t.Context(), []string{id}, t0, x.at, true)
	if err != nil || len(days) != 1 || days[0].States["working"] != time.Hour || days[0].CPUCoreSeconds != 7300 {
		t.Errorf("days %+v %v", days, err)
	}
	if other, err := x.ActivitySums(t.Context(), []string{"nobody"}, t0, x.at, false); err != nil || len(other) != 0 {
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
		"half hour": {Hour: &api.ActivityHour{Start: t0.Add(30 * time.Minute), Source: "a"}},
		"negative":  {Hour: &api.ActivityHour{Start: t0, Source: "a", JobsDone: -1}},
		"too many":  {Hour: &api.ActivityHour{Start: t0, Source: "a", GPUSeconds: 3600 * 1000}},
		"no source": {Hour: &api.ActivityHour{Start: t0}},
		"too long":  span(t0.Add(-25*time.Hour), 25*60, "ready", ""),
	} {
		if _, err := x.TakeActivity(t.Context(), id, "s", 1, []api.ActivityRecord{r}, lim, keep); !errors.Is(err, ErrActivityBatch) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Too old to keep is no error.
	x.at = t0.Add(100 * 24 * time.Hour)
	if next := x.take(id, "s", 1, span(t0, 10, "ready", ""), api.ActivityRecord{Hour: &api.ActivityHour{Start: t0, Source: "a", JobsDone: 1}}); next != 3 {
		t.Errorf("next %d", next)
	}
	if hours, err := x.ActivitySums(t.Context(), nil, t0, x.at, true); err != nil || len(hours) != 0 {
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
	hours, err := x.ActivitySums(t.Context(), nil, t0, x.at, false)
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
	hours, err = x.ActivitySums(t.Context(), nil, t0, x.at, false)
	days, derr := x.ActivitySums(t.Context(), nil, t0, x.at, true)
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

func hourRec(at time.Time, source string, c counts) api.ActivityRecord {
	return api.ActivityRecord{Hour: &api.ActivityHour{Start: at, Source: source, CPUCoreSeconds: c[0], GPUSeconds: c[1],
		JobsDone: c[2], JobsCut: c[3], BytesIn: c[4], BytesOut: c[5]}}
}

// sumsOf returns the one row of what hosts did from from to to.
func (x *timed) sumsOf(hosts []string, from, to time.Time, days bool) ActivityTotals {
	x.t.Helper()
	got, err := x.ActivitySums(x.t.Context(), hosts, from, to, days)
	if err != nil {
		x.t.Fatal(err)
	}
	var all ActivityTotals
	for i := range got {
		all.Add(&got[i].ActivityTotals)
	}
	return all
}

// No number of records adds up past what a machine can do in an hour or a
// day, and a row too large to read as an integer does not keep a page from
// being read.
func TestActivityOverflow(t *testing.T) {
	x := openTimed(t)
	id, four := x.host("a"), x.host("b")
	if _, err := x.db.ExecContext(t.Context(), `UPDATE hosts SET machine = '{"cpus":4,"gpus":2}' WHERE id = ?`, four); err != nil {
		t.Fatal(err)
	}
	t0 := x.at
	x.at = t0.Add(48 * time.Hour)
	most := recordCaps
	var recs []api.ActivityRecord
	for h := range 30 {
		for s := range api.MaxActivitySources + 4 {
			recs = append(recs, hourRec(t0.Add(time.Duration(h)*time.Hour), fmt.Sprint(s), most))
		}
	}
	for _, host := range []string{id, four} {
		for stream := range 3 {
			if _, err := x.TakeActivity(t.Context(), host, fmt.Sprint(stream), 1, recs, lim, keep); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		host        string
		cores, gpus int64
	}{{id, defaultCores, 0}, {four, 4, 2}} {
		hour := x.sumsOf([]string{c.host}, t0, t0.Add(time.Hour), false)
		if want := hourCaps(c.cores, c.gpus); hour.CPUCoreSeconds != want[0] || hour.GPUSeconds != want[1] || hour.JobsDone != want[2] ||
			hour.JobsCut != want[3] || hour.BytesIn != want[4] || hour.BytesOut != want[5] {
			t.Errorf("%d cores: an hour is %+v, want %v", c.cores, hour, want)
		}
		if day := x.sumsOf([]string{c.host}, t0, t0.Add(24*time.Hour), true); day.BytesIn != 24*maxBytesPerHour || day.CPUCoreSeconds != 24*3600*c.cores {
			t.Errorf("%d cores: a day is %+v", c.cores, day)
		}
	}
	// What an older version or a broken disk left is read as the most there
	// can be, and is added to.
	for _, q := range []string{`UPDATE activity_daily SET bytes_in = 1e300, jobs_done = 'many', gpu_s = -5 WHERE host_id = ?`,
		`UPDATE activity_hourly SET bytes_out = 9.3e18, working_ms = 2e20 WHERE host_id = ?`} {
		if _, err := x.db.ExecContext(t.Context(), q, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := x.TakeActivity(t.Context(), id, "later", 1, []api.ActivityRecord{span(t0, 30, "ready", ""), hourRec(t0, "new", most)}, lim, keep); err != nil {
		t.Fatal(err)
	}
	day := x.sumsOf(nil, t0, x.at, true)
	if day.BytesIn != math.MaxInt64 || day.JobsDone < 0 || day.GPUSeconds < 0 {
		t.Errorf("days %+v", day)
	}
	if hour := x.sumsOf(nil, t0, x.at, false); hour.BytesOut != math.MaxInt64 || hour.States["working"] <= 0 {
		t.Errorf("hours %+v", hour)
	}
	if _, err := x.ActivitySums(t.Context(), []string{id, four}, t0, x.at, true); err != nil {
		t.Error(err)
	}
	if got, err := x.HostSums(t.Context(), []string{id, four}, t0, x.at); err != nil || got[id].BytesIn != math.MaxInt64 {
		t.Errorf("by host %+v, %v", got[id], err)
	}
}

// An hour's counts are those of each source's latest record, whichever
// stream brings it and however often.
func TestActivityHourAgain(t *testing.T) {
	x := openTimed(t)
	id := x.host("a")
	t0 := x.at
	x.at = t0.Add(3 * time.Hour)
	x.take(id, "s", 1, hourRec(t0, "a", counts{100, 0, 1, 0, 1000, 10}), hourRec(t0, "a", counts{200, 0, 2, 0, 1500, 10}))
	// The ack was lost; the host restarted and sends it all again.
	x.take(id, "t", 1, hourRec(t0, "a", counts{100, 0, 1, 0, 1000, 10}), hourRec(t0, "a", counts{200, 0, 2, 0, 1500, 10}))
	// A record that came late does not take back what one after it said.
	x.take(id, "u", 1, hourRec(t0, "a", counts{150, 0, 3, 0, 1200, 10}))
	x.take(id, "w", 1, hourRec(t0, "a", counts{180, 0, 3, 0, 1300, 10}))
	// Another source adds up.
	x.take(id, "u", 2, hourRec(t0, "b", counts{50, 0, 1, 1, 5, 5}))
	hour := x.sumsOf(nil, t0, x.at, false)
	if hour.CPUCoreSeconds != 250 || hour.JobsDone != 4 || hour.JobsCut != 1 || hour.BytesIn != 1505 || hour.BytesOut != 15 {
		t.Errorf("hour %+v", hour)
	}
	if day := x.sumsOf(nil, t0, x.at, true); day.CPUCoreSeconds != 250 || day.BytesIn != 1505 {
		t.Errorf("day %+v", day)
	}
	// Past the most sources, others are left out.
	var recs []api.ActivityRecord
	for s := range api.MaxActivitySources + 3 {
		recs = append(recs, hourRec(t0.Add(time.Hour), fmt.Sprint("s", s), counts{1}))
	}
	x.take(id, "v", 1, recs...)
	if hour := x.sumsOf(nil, t0.Add(time.Hour), x.at, false); hour.CPUCoreSeconds != api.MaxActivitySources {
		t.Errorf("sources %+v", hour)
	}
}

// Time that the limit took intervals of away is not taken again, and an
// hour holds no more than an hour of states.
func TestActivityNotTwice(t *testing.T) {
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
	// Another stream sends the same again.
	if _, err := x.TakeActivity(t.Context(), id, "t", 1, recs, small, keep); err != nil {
		t.Fatal(err)
	}
	if hour := x.sumsOf(nil, t0, x.at, false); hour.States["ready"] != 15*time.Minute || hour.States["owner"] != 15*time.Minute {
		t.Errorf("states %v", hour.States)
	}
	// An interval over all of it fills what is left.
	if _, err := x.TakeActivity(t.Context(), id, "t", 31, []api.ActivityRecord{span(t0, 60, "working", "")}, small, keep); err != nil {
		t.Fatal(err)
	}
	hour := x.sumsOf(nil, t0, x.at, false)
	var all time.Duration
	for _, d := range hour.States {
		all += d
	}
	if all != time.Hour || hour.States["ready"] != 15*time.Minute || hour.States["working"] != 30*time.Minute {
		t.Errorf("states %v", hour.States)
	}

	had := sums{0, 0, 0, 0, 50 * 60_000, 0, 10}
	if got := fit(&had, &sums{20 * 60_000, 0, 0, 0, 0, 30 * 60_000, 5, 0, 0, 0, 0, 7}, hourMS, counts{12, 1, 1, 1, 1, 1}); got !=
		(sums{10 * 60_000, 0, 0, 0, 0, 0, 2, 0, 0, 0, 0, 1}) {
		t.Errorf("fit %v", got)
	}
}

// Only the hosts asked for are read, one or many.
func TestActivitySumsHosts(t *testing.T) {
	x := openTimed(t)
	ids := []string{x.host("a"), x.host("b"), x.host("c")}
	t0 := x.at
	x.at = t0.Add(2 * time.Hour)
	for i, id := range ids {
		x.take(id, "s", 1, hourRec(t0, "a", counts{int64(i + 1)}), hourRec(t0.Add(time.Hour), "a", counts{int64(10 * (i + 1))}))
	}
	for _, c := range []struct {
		hosts []string
		want  int64
	}{{nil, 66}, {ids[:1], 11}, {ids[1:], 55}, {[]string{"nobody", ids[2]}, 33}} {
		if got := x.sumsOf(c.hosts, t0, x.at, false); got.CPUCoreSeconds != c.want {
			t.Errorf("%v: %d, want %d", c.hosts, got.CPUCoreSeconds, c.want)
		}
	}
	byHost, err := x.HostSums(t.Context(), ids[1:], t0, x.at)
	if err != nil || len(byHost) != 2 || byHost[ids[1]].CPUCoreSeconds != 22 || byHost[ids[2]].CPUCoreSeconds != 33 {
		t.Errorf("by host %+v %v", byHost, err)
	}
	byHour, err := x.ActivitySums(t.Context(), ids[1:], t0, x.at, false)
	if err != nil || len(byHour) != 2 || byHour[0].CPUCoreSeconds != 5 || byHour[1].CPUCoreSeconds != 50 {
		t.Errorf("by hour %+v %v", byHour, err)
	}
}

// A day is its machine's owner's while the person is known; then it is
// nobody's.
func TestActivityDayOwner(t *testing.T) {
	x := openTimed(t)
	id := x.host("a")
	t0 := x.at
	x.at = t0.Add(26 * time.Hour)
	owners := func() string {
		t.Helper()
		rows, err := x.read.QueryContext(t.Context(), `SELECT owner FROM activity_daily WHERE host_id = ? ORDER BY day_ms`, id)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for rows.Next() {
			var o string
			if err := rows.Scan(&o); err != nil {
				t.Fatal(err)
			}
			out = append(out, o)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		return strings.Join(out, ",")
	}
	x.take(id, "s", 1, span(t0, 60, "ready", ""))
	// The machine changes hands within the day and the next.
	if _, err := x.db.ExecContext(t.Context(), `UPDATE hosts SET owner = 'pat' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := x.db.ExecContext(t.Context(), `INSERT INTO people (principal, name, email, eppn, first_at, last_at) VALUES ('pat', 'Pat', '', '', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	x.take(id, "s", 2, span(t0.Add(2*time.Hour), 60, "ready", ""), span(t0.Add(25*time.Hour), 10, "ready", ""))
	if got := owners(); got != "pat,pat" {
		t.Errorf("owners %s", got)
	}
	if _, err := x.db.ExecContext(t.Context(), `UPDATE hosts SET owner = 'olive' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	x.take(id, "s", 4, span(t0.Add(25*time.Hour+10*time.Minute), 10, "ready", ""))
	if err := x.Prune(t.Context(), Lifetimes{Activity: lim.Keep, SessionIdle: time.Hour, Session: time.Hour, Approval: time.Hour,
		RoutineAudit: time.Hour, Trail: time.Hour, People: time.Hour, Login: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if got := owners(); got != ",olive" {
		t.Errorf("owners once pat is forgotten: %s", got)
	}
}

// A machine whose clock is a little ahead keeps its time, and what it sends
// next goes on from there.
func TestActivityAhead(t *testing.T) {
	x := openTimed(t)
	id := x.host("a")
	t0 := x.at
	x.at = t0.Add(time.Hour)
	x.take(id, "s", 1, span(t0.Add(50*time.Minute), 13, "working", ""))
	if got := x.show(id, t0, t0.Add(2*time.Hour)); got != "working 50-63" {
		t.Errorf("got %s", got)
	}
	x.at = t0.Add(2 * time.Hour)
	x.take(id, "s", 2, span(t0.Add(63*time.Minute), 27, "working", ""), span(t0.Add(90*time.Minute), 30, "ready", ""))
	if got := x.show(id, t0, x.at); got != "working 50-90, ready 90-120" {
		t.Errorf("then %s", got)
	}
}

// fill stores n intervals a millisecond long, step apart, as no intake would.
func (x *timed) fill(id string, n int, from time.Time, step time.Duration) {
	x.t.Helper()
	tx, err := x.db.BeginTx(x.t.Context(), nil)
	if err != nil {
		x.t.Fatal(err)
	}
	for i := range n {
		s := millis(from.Add(time.Duration(i) * step))
		if _, err := tx.ExecContext(x.t.Context(), `INSERT INTO activity_intervals (host_id, start_ms, end_ms, state, why) VALUES (?,?,?,?,?)`, id, s, s+1, "ready", ""); err != nil {
			x.t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(x.t.Context(), `INSERT INTO activity_usage (host_id, intervals) VALUES (?,?)`, id, n); err != nil {
		x.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		x.t.Fatal(err)
	}
}

func (x *timed) rows(id string) int {
	x.t.Helper()
	var n int
	if err := x.read.QueryRowContext(x.t.Context(), `SELECT COUNT(*) FROM activity_intervals WHERE host_id = ?`, id).Scan(&n); err != nil {
		x.t.Fatal(err)
	}
	return n
}

// The intervals near a time are read by the key, not by scanning a host's
// history.
func TestActivityIntervalPlan(t *testing.T) {
	x := openTimed(t)
	rows, err := x.read.QueryContext(t.Context(), `EXPLAIN QUERY PLAN `+intervalsAround, "a", 1, 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var a, b, c int
		var d string
		if err := rows.Scan(&a, &b, &c, &d); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, d)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(plan, "\n")
	if strings.Contains(all, "SCAN activity_intervals") || strings.Count(all, "SEARCH activity_intervals USING") != 2 ||
		!strings.Contains(all, "(host_id=? AND start_ms<?)") || !strings.Contains(all, "(host_id=? AND start_ms>? AND start_ms<?)") {
		t.Errorf("plan:\n%s", all)
	}
}

// Work on a batch is bounded by rows, however long the history and however
// the records are cut: a batch stops when it has done enough, and the host
// sends the rest again.
func TestActivityWork(t *testing.T) {
	x := openTimed(t)
	honest, heavy, frag := x.host("a"), x.host("b"), x.host("c")
	t0 := x.at
	x.fill(honest, 80_000, t0, 30*time.Second)
	x.fill(heavy, 80_000, t0, time.Second)
	x.at = t0.Add(80_000*30*time.Second + 24*time.Hour)

	var recs []api.ActivityRecord
	base := x.at.Add(-20 * time.Hour)
	for i := range api.MaxActivityRecords {
		recs = append(recs, span(base.Add(time.Duration(i)*30*time.Second), 0, []string{"working", "ready"}[i%2], ""))
		recs[i].Interval.End = recs[i].Interval.Start.Add(15 * time.Second)
	}
	next, work, err := x.takeActivity(t.Context(), honest, "s", 1, recs, lim, keep)
	if err != nil || next != int64(len(recs))+1 || work > 6*len(recs) {
		t.Errorf("honest: next %d, work %d, %v", next, work, err)
	}

	// The time of these holds more intervals than any intake keeps.
	recs = recs[:0]
	for range api.MaxActivityRecords {
		recs = append(recs, api.ActivityRecord{Interval: &api.ActivityInterval{Start: t0, End: t0.Add(24 * time.Hour), State: "ready"}})
	}
	next, work, err = x.takeActivity(t.Context(), heavy, "s", 1, recs, lim, keep)
	if err != nil || next < 2 || next > int64(len(recs)) || work > batchWork+scanLimit+10 {
		t.Errorf("heavy: next %d, work %d, %v", next, work, err)
	}
	if n := x.rows(heavy); n != 80_000 {
		t.Errorf("heavy: %d rows", n)
	}

	// Time cut into pieces too short keeps few rows.
	recs = recs[:0]
	for i := range api.MaxActivityRecords {
		at := t0.Add(time.Duration(i) * 3 * time.Second)
		recs = append(recs, api.ActivityRecord{Interval: &api.ActivityInterval{Start: at, End: at.Add(3 * time.Second),
			State: api.ActivityStates[i%len(api.ActivityStates)]}})
	}
	x.take(frag, "s", 1, recs...)
	if n := x.rows(frag); n > 0 {
		t.Errorf("fragments: %d rows", n)
	}
}

// Intervals of a state that meet become one, whichever came first.
func TestActivityJoin(t *testing.T) {
	x := openTimed(t)
	id := x.host("a")
	t0 := x.at
	x.at = t0.Add(2 * time.Hour)
	x.take(id, "s", 1, span(t0, 10, "ready", ""), span(t0.Add(20*time.Minute), 10, "ready", ""), span(t0.Add(40*time.Minute), 10, "ready", ""))
	x.take(id, "t", 1, span(t0.Add(10*time.Minute), 10, "ready", ""), span(t0.Add(30*time.Minute), 10, "owner", ""),
		span(t0.Add(50*time.Minute), 10, "owner", ""), span(t0.Add(70*time.Minute), 5, "owner", ""), span(t0.Add(60*time.Minute), 10, "owner", ""))
	if got := x.show(id, t0, x.at); got != "ready 0-30, owner 30-40, ready 40-50, owner 50-75" {
		t.Errorf("got %s", got)
	}
	var n int64
	if err := x.read.QueryRowContext(t.Context(), `SELECT intervals FROM activity_usage WHERE host_id = ?`, id).Scan(&n); err != nil || n != 4 || x.rows(id) != 4 {
		t.Errorf("usage %d, rows %d, %v", n, x.rows(id), err)
	}
	// A piece too short of its own joins a neighbor of its state.
	x.take(id, "u", 1, api.ActivityRecord{Interval: &api.ActivityInterval{Start: t0.Add(75 * time.Minute), End: t0.Add(75*time.Minute + 5*time.Second), State: "owner"}})
	if got := x.show(id, t0, x.at); !strings.HasSuffix(got, "owner 50-75") || x.rows(id) != 4 {
		t.Errorf("then %s", got)
	}
}

// Nothing counts from before the machine joined.
func TestActivityBeforeJoining(t *testing.T) {
	x := openTimed(t)
	created := x.at
	id := x.host("a")
	x.at = created.Add(2 * time.Hour)
	old := created.Add(-30 * 24 * time.Hour)
	x.take(id, "s", 1,
		api.ActivityRecord{Interval: &api.ActivityInterval{Start: old, End: old.Add(24 * time.Hour), State: "working"}},
		api.ActivityRecord{Interval: &api.ActivityInterval{Start: created.Add(-time.Hour), End: created.Add(time.Hour), State: "ready"}},
		hourRec(old, "z", counts{3600}), hourRec(created.Add(-time.Hour), "z", counts{3600}), hourRec(created, "z", counts{60}))
	if got := x.show(id, old, x.at); got != fmt.Sprintf("ready %d-%d", 30*24*60, 30*24*60+60) {
		t.Errorf("intervals %s", got)
	}
	if day := x.sumsOf(nil, old, x.at, true); day.CPUCoreSeconds != 60 || day.States["working"] != 0 || day.States["ready"] != time.Hour {
		t.Errorf("days %+v", day)
	}
}

// An hour of a day long over is not taken: what owners have read of whole
// days stays.
func TestActivityLate(t *testing.T) {
	x := openTimed(t)
	id := x.host("a")
	t0 := x.at
	x.at = t0.Add(4*24*time.Hour + time.Hour)
	late := lim
	late.Late = 48 * time.Hour
	if _, err := x.TakeActivity(t.Context(), id, "s", 1, []api.ActivityRecord{hourRec(t0.Add(24*time.Hour), "a", counts{1}),
		hourRec(t0.Add(2*24*time.Hour), "a", counts{10}), hourRec(t0.Add(4*24*time.Hour), "a", counts{100})}, late, keep); err != nil {
		t.Fatal(err)
	}
	if got := x.sumsOf(nil, t0, x.at, true); got.CPUCoreSeconds != 110 {
		t.Errorf("%+v", got)
	}
}

// An hour that pruning removed is not taken again.
func TestActivityPruneBoundary(t *testing.T) {
	x := openTimed(t)
	id := x.host("a")
	l := ActivityLimits{Keep: 48 * time.Hour, PerHost: 10 << 20}
	h0 := x.at.Add(2 * time.Hour)
	x.at = h0.Add(30 * time.Minute)
	rec := hourRec(h0, "s", counts{1000})
	if _, err := x.TakeActivity(t.Context(), id, "a", 1, []api.ActivityRecord{rec}, l, keep); err != nil {
		t.Fatal(err)
	}
	for _, after := range []time.Duration{20 * time.Minute, 90 * time.Minute} {
		x.at = h0.Add(l.Keep + after)
		if err := x.Prune(t.Context(), Lifetimes{Activity: l.Keep, SessionIdle: time.Hour, Session: time.Hour, Approval: time.Hour,
			RoutineAudit: time.Hour, Trail: time.Hour, People: time.Hour, Login: time.Hour}); err != nil {
			t.Fatal(err)
		}
		if _, err := x.TakeActivity(t.Context(), id, fmt.Sprint(after), 1, []api.ActivityRecord{rec}, l, keep); err != nil {
			t.Fatal(err)
		}
		if day := x.sumsOf(nil, h0.Truncate(24*time.Hour), x.at, true); day.CPUCoreSeconds != 1000 {
			t.Errorf("%s after: the day has %d", after, day.CPUCoreSeconds)
		}
	}
}

// GPU time is held to the GPUs a machine reports.
func TestActivityGPUs(t *testing.T) {
	x := openTimed(t)
	t0 := x.at
	for machine, want := range map[string]int64{`{}`: 0, `{"gpu":"Test GPU"}`: 3600, `{"gpu":"Test GPU","gpus":4}`: 4 * 3600, `{"gpus":500}`: maxGPUs * 3600} {
		x.at = t0
		id := x.host(machine)
		x.at = t0.Add(2 * time.Hour)
		if _, err := x.db.ExecContext(t.Context(), `UPDATE hosts SET machine = ? WHERE id = ?`, machine, id); err != nil {
			t.Fatal(err)
		}
		x.take(id, "s", 1, hourRec(t0, "a", counts{0, maxGPUs * 3600}))
		if got := x.sumsOf([]string{id}, t0, x.at, false); got.GPUSeconds != want {
			t.Errorf("%s: %d, want %d", machine, got.GPUSeconds, want)
		}
	}
}

func jobRec(at time.Time, jobs ...release.Job) api.ActivityRecord {
	return api.ActivityRecord{Hour: &api.ActivityHour{Start: at.Truncate(time.Hour), Source: "a"}, Jobs: jobs}
}

func (x *timed) jobs(id string, from, to time.Time) []release.Job {
	x.t.Helper()
	got, err := x.Jobs(x.t.Context(), id, from, to, MaxHostJobs)
	if err != nil {
		x.t.Fatal(err)
	}
	return got
}

// Each run of a job is kept once, whatever sends it again, and only jobs
// that can be true.
func TestActivityJobs(t *testing.T) {
	x := openTimed(t)
	id, other := x.host("a"), x.host("b")
	t0 := x.at
	x.at = t0.Add(3 * time.Hour)
	done := release.Job{AP: "ap1.example.org", ID: "12.0", Project: "BioLab", Start: t0.Add(time.Hour), End: t0.Add(2 * time.Hour), Ended: release.JobDone}
	cut := release.Job{AP: "ap1.example.org", ID: "13.0", End: t0.Add(150 * time.Minute), Ended: release.JobCut}
	again := done // the same job ran once more
	again.Start, again.End = t0.Add(2*time.Hour), t0.Add(170*time.Minute)
	x.take(id, "s", 1, jobRec(t0.Add(2*time.Hour), done, cut))
	x.take(id, "s", 2, jobRec(t0.Add(2*time.Hour), done, again), jobRec(t0.Add(2*time.Hour), cut))
	x.take(id, "t", 1, jobRec(t0.Add(2*time.Hour), done, cut, again)) // another stream
	x.take(id, "s", 4, jobRec(t0.Add(2*time.Hour),
		release.Job{ID: "nonsense", End: t0, Ended: release.JobDone}, release.Job{ID: "1.0", End: t0, Ended: "lost"},
		release.Job{ID: "2.0", Ended: release.JobDone}, release.Job{ID: "3.0", End: x.at.Add(time.Hour), Ended: release.JobDone},
		release.Job{ID: "4.0", End: t0.Add(-time.Hour), Ended: release.JobDone}, // before the machine joined
		release.Job{AP: "a\x1bb", ID: "5.0", Project: strings.Repeat("p", release.MaxJobText+1), Start: x.at, End: t0, Ended: release.JobDone}))
	want := []release.Job{again, cut, done, {ID: "5.0", End: t0, Ended: release.JobDone}}
	if got := x.jobs(id, t0, x.at); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	if got := x.jobs(id, t0.Add(140*time.Minute), t0.Add(160*time.Minute)); !reflect.DeepEqual(got, []release.Job{cut}) {
		t.Errorf("in a time: %+v", got)
	}
	if got := x.jobs(other, t0, x.at); len(got) != 0 {
		t.Errorf("another machine's: %+v", got)
	}
	for name, r := range map[string]api.ActivityRecord{
		"without an hour": {Interval: span(t0, 1, "ready", "").Interval, Jobs: []release.Job{done}},
		"too many":        jobRec(t0, make([]release.Job, api.MaxActivityJobs+1)...),
	} {
		if _, err := x.TakeActivity(t.Context(), id, "s", 1, []api.ActivityRecord{r}, lim, keep); !errors.Is(err, ErrActivityBatch) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A machine keeps its last MaxHostJobs jobs, and those within what is kept.
func TestActivityJobsKept(t *testing.T) {
	x := openTimed(t)
	id := x.host("a")
	t0 := x.at
	x.at = t0.Add(48 * time.Hour)
	var all []api.ActivityRecord
	for i := range MaxHostJobs + 50 {
		end := t0.Add(time.Duration(i) * time.Minute)
		all = append(all, jobRec(end, release.Job{AP: "ap", ID: fmt.Sprintf("%d.0", i), End: end, Ended: release.JobDone}))
	}
	x.take(id, "s", 1, all...)
	got := x.jobs(id, t0, x.at)
	if len(got) != MaxHostJobs || got[0].ID != fmt.Sprint(MaxHostJobs+49, ".0") || got[len(got)-1].ID != "50.0" {
		t.Errorf("%d kept, from %+v to %+v", len(got), got[0], got[len(got)-1])
	}
	x.at = t0.Add(lim.Keep + 10*time.Hour)
	if err := x.Prune(t.Context(), Lifetimes{Activity: lim.Keep, SessionIdle: time.Hour, Session: time.Hour, Approval: time.Hour,
		RoutineAudit: time.Hour, Trail: time.Hour, People: time.Hour, Login: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if got := x.jobs(id, t0, x.at); len(got) != MaxHostJobs+50-600 {
		t.Errorf("%d left after pruning", len(got))
	}
}
