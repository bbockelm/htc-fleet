package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/api"
)

// ErrActivityBatch is wrapped by the errors of TakeActivity about a batch
// that cannot be taken.
var ErrActivityBatch = errors.New("activity batch")

// ActivityLimits bound what is kept of machines' activity.
type ActivityLimits struct {
	// Keep is how far back records are taken.
	Keep time.Duration
	// PerHost is how many bytes one machine's intervals may take up; the
	// oldest go first.
	PerHost int64
}

// intervalBytes is about what an interval takes up.
const intervalBytes = 120

// Limits on what one record may say.
const (
	maxWhy         = 200
	maxFuture      = 5 * time.Minute // clocks differ
	maxCoreSeconds = 4096 * 3600
	maxGPUSeconds  = 256 * 3600
	maxJobs        = 1_000_000
	maxBytes       = 1 << 50
)

// activityColumns are the columns of activity_hourly and activity_daily that
// add up, by state and then by counter.
var (
	stateColumns = map[string]string{
		api.ActivityWorking: "working_ms", api.ActivityPaused: "paused_ms", api.ActivityProblem: "problem_ms",
		api.ActivityUpdating: "updating_ms", api.ActivityOwner: "owner_ms", api.ActivityReady: "ready_ms",
	}
	countColumns = []string{"cpu_core_s", "gpu_s", "jobs_done", "jobs_cut", "bytes_in", "bytes_out"}
)

// CheckActivity refuses records that cannot be true.
func CheckActivity(records []api.ActivityRecord, now time.Time) error {
	bad := func(i int, format string, args ...any) error {
		return fmt.Errorf("%w: record %d: %s", ErrActivityBatch, i+1, fmt.Sprintf(format, args...))
	}
	late := now.Add(maxFuture)
	for i, r := range records {
		switch {
		case (r.Interval == nil) == (r.Hour == nil):
			return bad(i, "holds neither an interval nor an hour, or both")
		case r.Interval != nil:
			iv := r.Interval
			if stateColumns[iv.State] == "" {
				return bad(i, "%.20q is not a state", iv.State)
			}
			if !iv.Start.Before(iv.End) || iv.End.After(late) {
				return bad(i, "the interval ends before it starts, or in the future")
			}
		default:
			h := r.Hour
			if h.Start.IsZero() || !h.Start.Equal(h.Start.Truncate(time.Hour)) || h.Start.After(late) {
				return bad(i, "the hour does not begin at a whole hour, or is in the future")
			}
			counts := []int64{h.CPUCoreSeconds, h.GPUSeconds, h.JobsDone, h.JobsCut, h.BytesIn, h.BytesOut}
			limits := []int64{maxCoreSeconds, maxGPUSeconds, maxJobs, maxJobs, maxBytes, maxBytes}
			for k, n := range counts {
				if n < 0 || n > limits[k] {
					return bad(i, "%s = %d cannot be", countColumns[k], n)
				}
			}
		}
	}
	return nil
}

// TakeActivity keeps the records in a batch from a host that follow those
// before, and returns the number to go on with. A batch with a record that
// cannot be true is refused whole. clean is applied to what people read.
func (s *Store) TakeActivity(ctx context.Context, id, stream string, first int64, records []api.ActivityRecord, lim ActivityLimits,
	clean func(string, int) string) (int64, error) {
	if err := CheckActivity(records, s.now()); err != nil {
		return 0, err
	}
	var next int64
	err := s.tx(ctx, func(t *sql.Tx) error {
		if err := mustBeActive(ctx, t, id); err != nil {
			return err
		}
		var owner string
		if err := t.QueryRowContext(ctx, `SELECT owner FROM hosts WHERE id = ?`, id).Scan(&owner); err != nil {
			return err
		}
		next = first
		err := t.QueryRowContext(ctx, `SELECT next FROM activity_streams WHERE host_id = ? AND stream = ?`, id, stream).Scan(&next)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// What came before is taken; what lies between was lost.
		skip := max(next-first, 0)
		if skip >= int64(len(records)) {
			next = max(next, first+int64(len(records)))
			return nil
		}
		now := s.now()
		oldest := now.Add(-lim.Keep)
		a := &adder{t: t, host: id, owner: owner}
		var added int64
		for _, r := range records[skip:] {
			if r.Interval != nil {
				iv := *r.Interval
				iv.Why = clean(iv.Why, maxWhy)
				n, err := a.interval(ctx, iv, oldest)
				if err != nil {
					return err
				}
				added += n
			} else if !r.Hour.Start.Before(oldest.Truncate(time.Hour)) {
				if err := a.hour(ctx, r.Hour); err != nil {
					return err
				}
			}
		}
		next = first + int64(len(records))
		if _, err := t.ExecContext(ctx, `INSERT INTO activity_streams (host_id, stream, next, used_at) VALUES (?,?,?,?)
			ON CONFLICT (host_id, stream) DO UPDATE SET next = excluded.next, used_at = excluded.used_at`, id, stream, next, millis(now)); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM activity_streams WHERE host_id = ?1 AND stream NOT IN
			(SELECT stream FROM activity_streams WHERE host_id = ?1 ORDER BY used_at DESC, stream = ?2 DESC LIMIT ?3)`, id, stream, maxStreams); err != nil {
			return err
		}
		return limitActivity(ctx, t, id, added, lim.PerHost/intervalBytes)
	})
	return next, err
}

// adder adds what records say to a host's tables.
type adder struct {
	t     *sql.Tx
	host  string
	owner string
}

// interval keeps the parts of an interval that no interval kept before
// covers, and returns how many rows it added.
func (a *adder) interval(ctx context.Context, iv api.ActivityInterval, oldest time.Time) (int64, error) {
	start, end := millis(iv.Start), millis(iv.End)
	start = max(start, millis(oldest))
	if start >= end {
		return 0, nil
	}
	rows, err := a.t.QueryContext(ctx, `SELECT start_ms, end_ms FROM activity_intervals WHERE host_id = ? AND start_ms < ? AND end_ms > ?
		ORDER BY start_ms`, a.host, end, start)
	if err != nil {
		return 0, err
	}
	var taken [][2]int64
	for rows.Next() {
		var p [2]int64
		if err := rows.Scan(&p[0], &p[1]); err != nil {
			return 0, errors.Join(err, rows.Close())
		}
		taken = append(taken, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	var added int64
	for _, p := range uncovered(start, end, taken) {
		res, err := a.t.ExecContext(ctx, `UPDATE activity_intervals SET end_ms = ? WHERE host_id = ? AND end_ms = ? AND state = ? AND why = ?`,
			p[1], a.host, p[0], iv.State, iv.Why)
		if err != nil {
			return 0, err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			if _, err := a.t.ExecContext(ctx, `INSERT INTO activity_intervals (host_id, start_ms, end_ms, state, why) VALUES (?,?,?,?,?)`,
				a.host, p[0], p[1], iv.State, iv.Why); err != nil {
				return 0, err
			}
			added++
		}
		if err := a.spread(ctx, p[0], p[1], stateColumns[iv.State]); err != nil {
			return 0, err
		}
	}
	return added, nil
}

// uncovered returns the parts of [start, end) outside the intervals taken,
// which are in order.
func uncovered(start, end int64, taken [][2]int64) (out [][2]int64) {
	for _, p := range taken {
		if p[0] > start {
			out = append(out, [2]int64{start, min(p[0], end)})
		}
		start = max(start, p[1])
		if start >= end {
			return out
		}
	}
	return append(out, [2]int64{start, end})
}

// spread adds the milliseconds from start to end to the hours and days they
// fall in.
func (a *adder) spread(ctx context.Context, start, end int64, column string) error {
	const hour = int64(time.Hour / time.Millisecond)
	for at := start; at < end; {
		h := at - at%hour
		upTo := min(end, h+hour)
		if err := a.add(ctx, h, []string{column}, []int64{upTo - at}); err != nil {
			return err
		}
		at = upTo
	}
	return nil
}

// hour adds what jobs did in an hour.
func (a *adder) hour(ctx context.Context, h *api.ActivityHour) error {
	return a.add(ctx, millis(h.Start), countColumns, []int64{h.CPUCoreSeconds, h.GPUSeconds, h.JobsDone, h.JobsCut, h.BytesIn, h.BytesOut})
}

// add adds values to columns of the hour that begins at hourMS and of its
// day.
func (a *adder) add(ctx context.Context, hourMS int64, columns []string, values []int64) error {
	const day = int64(24 * time.Hour / time.Millisecond)
	set := make([]string, len(columns))
	marks := strings.Repeat(",?", len(columns))
	for i, c := range columns {
		set[i] = c + " = " + c + " + excluded." + c
	}
	args := make([]any, 0, len(values)+3)
	args = append(args, a.host, hourMS)
	for _, v := range values {
		args = append(args, v)
	}
	//nolint:gosec // columns of this package
	if _, err := a.t.ExecContext(ctx, `INSERT INTO activity_hourly (host_id, hour_ms, `+strings.Join(columns, ", ")+`) VALUES (?,?`+marks+`)
		ON CONFLICT (host_id, hour_ms) DO UPDATE SET `+strings.Join(set, ", "), args...); err != nil {
		return err
	}
	args[1] = hourMS - hourMS%day
	args = append(args, a.owner)
	//nolint:gosec // columns of this package
	_, err := a.t.ExecContext(ctx, `INSERT INTO activity_daily (host_id, day_ms, `+strings.Join(columns, ", ")+`, owner) VALUES (?,?`+marks+`,?)
		ON CONFLICT (host_id, day_ms) DO UPDATE SET `+strings.Join(set, ", "), args...)
	return err
}

// limitActivity counts the intervals added for a host, and removes its oldest
// if it has more than it may.
func limitActivity(ctx context.Context, t *sql.Tx, id string, added, most int64) error {
	if _, err := t.ExecContext(ctx, `INSERT INTO activity_usage (host_id, intervals) VALUES (?,?)
		ON CONFLICT (host_id) DO UPDATE SET intervals = intervals + excluded.intervals`, id, added); err != nil {
		return err
	}
	var n int64
	if err := t.QueryRowContext(ctx, `SELECT intervals FROM activity_usage WHERE host_id = ?`, id).Scan(&n); err != nil || n <= most {
		return err
	}
	over := n - most + most/20
	res, err := t.ExecContext(ctx, `DELETE FROM activity_intervals WHERE host_id = ?1 AND start_ms IN
		(SELECT start_ms FROM activity_intervals WHERE host_id = ?1 ORDER BY start_ms LIMIT ?2)`, id, over)
	if err != nil {
		return err
	}
	gone, err := res.RowsAffected()
	if err != nil {
		return err
	}
	_, err = t.ExecContext(ctx, `UPDATE activity_usage SET intervals = MAX(intervals - ?, 0) WHERE host_id = ?`, gone, id)
	return err
}

// pruneActivity removes intervals and hours from before a moment. The days
// stay.
func pruneActivity(ctx context.Context, t *sql.Tx, before time.Time) error {
	at := millis(before)
	for _, q := range []string{
		`UPDATE activity_usage SET intervals = MAX(0, intervals - old.n)
			FROM (SELECT host_id, COUNT(*) AS n FROM activity_intervals INDEXED BY activity_intervals_end WHERE end_ms < ?1 GROUP BY host_id) AS old
			WHERE old.host_id = activity_usage.host_id`,
		`DELETE FROM activity_intervals WHERE end_ms < ?1`,
		`DELETE FROM activity_hourly WHERE hour_ms < ?1`,
		`DELETE FROM activity_streams WHERE used_at < ?1`,
	} {
		if _, err := t.ExecContext(ctx, q, at); err != nil {
			return err
		}
	}
	return nil
}

// ActivityInterval is a time in one state.
type ActivityInterval struct {
	Host       string
	Start, End time.Time
	State, Why string
}

// ActivityTotals add up what machines did.
type ActivityTotals struct {
	// States are the time in each state; time in none is not there.
	States                                        map[string]time.Duration
	CPUCoreSeconds, GPUSeconds, JobsDone, JobsCut int64
	BytesIn, BytesOut                             int64
}

// Add adds b to a.
func (a *ActivityTotals) Add(b *ActivityTotals) {
	if a.States == nil {
		a.States = map[string]time.Duration{}
	}
	for k, v := range b.States {
		a.States[k] += v
	}
	a.CPUCoreSeconds += b.CPUCoreSeconds
	a.GPUSeconds += b.GPUSeconds
	a.JobsDone += b.JobsDone
	a.JobsCut += b.JobsCut
	a.BytesIn += b.BytesIn
	a.BytesOut += b.BytesOut
}

// ActivityHour is what a machine did in an hour, or a day.
type ActivityHour struct {
	Host  string
	Start time.Time
	ActivityTotals
}

// Intervals returns a host's intervals that overlap [from, to), cut to it.
func (s *Store) Intervals(ctx context.Context, id string, from, to time.Time) ([]ActivityInterval, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT start_ms, end_ms, state, why FROM activity_intervals
		WHERE host_id = ? AND start_ms < ? AND end_ms > ? ORDER BY start_ms`, id, millis(to), millis(from))
	if err != nil {
		return nil, err
	}
	var out []ActivityInterval
	for rows.Next() {
		var start, end int64
		iv := ActivityInterval{Host: id}
		if err := rows.Scan(&start, &end, &iv.State, &iv.Why); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		iv.Start, iv.End = fromMillis(max(start, millis(from))), fromMillis(min(end, millis(to)))
		out = append(out, iv)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// ActivityHours returns what hosts did in each hour from from to to, or in
// each day with days. With no hosts, all of them.
func (s *Store) ActivityHours(ctx context.Context, hosts []string, from, to time.Time, days bool) ([]ActivityHour, error) {
	table, at := "activity_hourly", "hour_ms"
	if days {
		table, at = "activity_daily", "day_ms"
	}
	columns := make([]string, 0, len(stateColumns)+len(countColumns))
	for _, state := range api.ActivityStates {
		columns = append(columns, stateColumns[state])
	}
	columns = append(columns, countColumns...)
	//nolint:gosec // tables and columns of this package
	rows, err := s.read.QueryContext(ctx, `SELECT host_id, `+at+`, `+strings.Join(columns, ", ")+` FROM `+table+`
		WHERE `+at+` >= ? AND `+at+` < ? ORDER BY `+at+`, host_id`, millis(from), millis(to))
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, h := range hosts {
		want[h] = true
	}
	var out []ActivityHour
	for rows.Next() {
		var h ActivityHour
		var start int64
		ms := make([]int64, len(api.ActivityStates))
		dest := []any{&h.Host, &start}
		for i := range ms {
			dest = append(dest, &ms[i])
		}
		dest = append(dest, &h.CPUCoreSeconds, &h.GPUSeconds, &h.JobsDone, &h.JobsCut, &h.BytesIn, &h.BytesOut)
		if err := rows.Scan(dest...); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		if len(hosts) > 0 && !want[h.Host] {
			continue
		}
		h.Start, h.States = fromMillis(start), map[string]time.Duration{}
		for i, state := range api.ActivityStates {
			if ms[i] > 0 {
				h.States[state] = time.Duration(ms[i]) * time.Millisecond
			}
		}
		out = append(out, h)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// ActivityNow returns the last interval of each host that ended after since.
func (s *Store) ActivityNow(ctx context.Context, since time.Time) (map[string]ActivityInterval, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT host_id, start_ms, MAX(end_ms), state, why FROM activity_intervals
		INDEXED BY activity_intervals_end WHERE end_ms > ? GROUP BY host_id`, millis(since))
	if err != nil {
		return nil, err
	}
	out := map[string]ActivityInterval{}
	for rows.Next() {
		var iv ActivityInterval
		var start, end int64
		if err := rows.Scan(&iv.Host, &start, &end, &iv.State, &iv.Why); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		iv.Start, iv.End = fromMillis(start), fromMillis(end)
		out[iv.Host] = iv
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// Marker is something in a machine's audit trail that the timeline shows.
type Marker struct {
	At     time.Time
	Event  string
	Detail string
}

// MarkerEvents are the events of the trail that Markers returns.
var MarkerEvents = []string{
	"zygote.release.proven", "zygote.release.rolled_back", "zygote.update.proven", "zygote.update.rolled_back",
	"zygote.component.draining", "zygote.owner.paused", "zygote.owner.resumed",
}

// Markers returns the events of a host's trail in [from, to) that the
// timeline shows.
func (s *Store) Markers(ctx context.Context, id string, from, to time.Time) ([]Marker, error) {
	args := []any{id, millis(from), millis(to)}
	for _, e := range MarkerEvents {
		args = append(args, e)
	}
	//nolint:gosec // a ? for each event
	rows, err := s.read.QueryContext(ctx, `SELECT at, event, detail FROM trail INDEXED BY trail_host WHERE host_id = ? AND at >= ? AND at < ?
		AND event IN (?`+strings.Repeat(",?", len(MarkerEvents)-1)+`) ORDER BY at, id`, args...)
	if err != nil {
		return nil, err
	}
	var out []Marker
	for rows.Next() {
		var m Marker
		var at int64
		if err := rows.Scan(&at, &m.Event, &m.Detail); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		m.At = fromMillis(at)
		out = append(out, m)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}
