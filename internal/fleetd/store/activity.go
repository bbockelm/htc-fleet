package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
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
	// Late is how long before the start of today the hours taken may be
	// of, so that what owners read of whole days stays. With none, any
	// within Keep.
	Late time.Duration
}

// intervalBytes is about what an interval takes up.
const intervalBytes = 120

// Limits on what one record may say, and on what an hour or a day of one
// machine adds up to.
const (
	maxWhy    = 200
	maxSource = 64
	maxFuture = 5 * time.Minute // clocks differ

	hourMS = int64(time.Hour / time.Millisecond)
	dayMS  = 24 * hourMS

	// A machine that says how many cores it has has no more than maxCores;
	// one that does not, defaultCores. It has as many GPUs as it says, up
	// to maxGPUs; one that names a GPU and gives no number, one.
	maxCores, defaultCores = 512, 8
	maxGPUs                = 64
	maxJobsPerHour         = 100_000
	maxBytesPerHour        = 100_000_000_000 / 8 * 3600 // 100 Gbit/s

	// minPiece is the shortest time in one state that is kept as an
	// interval of its own. A shorter one that continues no interval is
	// left out, so that a machine's intervals stay few.
	minPiece = int64(10 * time.Second / time.Millisecond)
	// scanLimit is the most intervals that one record's time may hold: more
	// than a day and an hour of intervals minPiece long. A record over
	// more is left out.
	scanLimit = int(int64(api.MaxActivityInterval/time.Millisecond)/minPiece) + 360 + 2
	// batchWork is about how many rows a batch may read and write. A batch
	// stops at the record that goes past it, and the host sends the rest
	// again.
	batchWork = 50_000
)

// The columns of activity_hourly and activity_daily that add up: the states
// in the order of api.ActivityStates, then the counts.
var (
	stateColumns = map[string]string{
		api.ActivityWorking: "working_ms", api.ActivityPaused: "paused_ms", api.ActivityProblem: "problem_ms",
		api.ActivityUpdating: "updating_ms", api.ActivityOwner: "owner_ms", api.ActivityReady: "ready_ms",
	}
	countColumns = []string{"cpu_core_s", "gpu_s", "jobs_done", "jobs_cut", "bytes_in", "bytes_out"}
	sumColumns   = func() []string {
		var out []string
		for _, s := range api.ActivityStates {
			out = append(out, stateColumns[s])
		}
		return append(out, countColumns...)
	}()
	stateIndex = func() map[string]int {
		out := map[string]int{}
		for i, s := range api.ActivityStates {
			out[s] = i
		}
		return out
	}()
)

const nStates, nCounts = 6, 6

// sums are the values of sumColumns.
type sums [nStates + nCounts]int64

// counts are the values of countColumns.
type counts [nCounts]int64

func countsOf(h *api.ActivityHour) counts {
	return counts{h.CPUCoreSeconds, h.GPUSeconds, h.JobsDone, h.JobsCut, h.BytesIn, h.BytesOut}
}

// hourCaps are the most that a machine with cores cores and gpus GPUs does
// in an hour.
func hourCaps(cores, gpus int64) counts {
	return counts{3600 * cores, 3600 * gpus, maxJobsPerHour, maxJobsPerHour, maxBytesPerHour, maxBytesPerHour}
}

// recordCaps are the most that one record may say.
var recordCaps = hourCaps(maxCores, maxGPUs)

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
			if iv.End.Sub(iv.Start) > api.MaxActivityInterval {
				return bad(i, "the interval is longer than %s", api.MaxActivityInterval)
			}
		default:
			h := r.Hour
			if h.Start.IsZero() || !h.Start.Equal(h.Start.Truncate(time.Hour)) || h.Start.After(late) {
				return bad(i, "the hour does not begin at a whole hour, or is in the future")
			}
			if h.Source == "" || len(h.Source) > maxSource {
				return bad(i, "the source is empty or longer than %d bytes", maxSource)
			}
			for k, n := range countsOf(h) {
				if n < 0 || n > recordCaps[k] {
					return bad(i, "%s = %d cannot be", countColumns[k], n)
				}
			}
		}
	}
	return nil
}

// TakeActivity keeps the records in a batch from a host that follow those
// before, and returns the number to go on with: past the batch, or where it
// stopped when the batch was too much work. A batch with a record that
// cannot be true is refused whole. clean is applied to what people read.
func (s *Store) TakeActivity(ctx context.Context, id, stream string, first int64, records []api.ActivityRecord, lim ActivityLimits,
	clean func(string, int) string) (int64, error) {
	next, _, err := s.takeActivity(ctx, id, stream, first, records, lim, clean)
	return next, err
}

// takeActivity is TakeActivity, and says how much work it did.
func (s *Store) takeActivity(ctx context.Context, id, stream string, first int64, records []api.ActivityRecord, lim ActivityLimits,
	clean func(string, int) string) (int64, int, error) {
	if err := CheckActivity(records, s.now()); err != nil {
		return 0, 0, err
	}
	var next int64
	a := &adder{host: id, pending: map[int64]*sums{}}
	err := s.tx(ctx, func(t *sql.Tx) error {
		a.t = t
		if err := mustBeActive(ctx, t, id); err != nil {
			return err
		}
		var cores, gpus, created int64
		var gpu string
		if err := t.QueryRowContext(ctx, `SELECT owner, created_at, CASE WHEN json_valid(machine) THEN CAST(COALESCE(json_extract(machine, '$.cpus'), 0) AS INTEGER) ELSE 0 END,
			CASE WHEN json_valid(machine) THEN CAST(COALESCE(json_extract(machine, '$.gpus'), 0) AS INTEGER) ELSE 0 END,
			CASE WHEN json_valid(machine) THEN CAST(COALESCE(json_extract(machine, '$.gpu'), '') AS TEXT) ELSE '' END
			FROM hosts WHERE id = ?`, id).Scan(&a.owner, &created, &cores, &gpus, &gpu); err != nil {
			return err
		}
		if cores <= 0 {
			cores = defaultCores
		}
		if gpus <= 0 && gpu != "" {
			gpus = 1
		}
		a.caps = hourCaps(min(cores, maxCores), min(max(gpus, 0), maxGPUs))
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
		// Nothing is taken from before the machine joined, from before what
		// is kept, or from before what the limit removed. Hours are kept
		// from the first whole hour that pruning keeps.
		var covered int64
		err = t.QueryRowContext(ctx, `SELECT covered_to FROM activity_usage WHERE host_id = ?`, id).Scan(&covered)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		oldest := maxTime(now.Add(-lim.Keep), fromMillis(created))
		from, to := max(millis(oldest), covered), millis(now.Add(maxFuture))
		firstHour := oldest.Truncate(time.Hour)
		if lim.Late > 0 {
			firstHour = maxTime(firstHour, now.Truncate(24*time.Hour).Add(-lim.Late))
		}
		var added int64
		done := skip
		for _, r := range records[skip:] {
			if a.work >= batchWork {
				break
			}
			if r.Interval != nil {
				iv := *r.Interval
				iv.Why = clean(iv.Why, maxWhy)
				n, err := a.interval(ctx, iv, from, to)
				if err != nil {
					return err
				}
				added += n
			} else if !r.Hour.Start.Before(firstHour) {
				if err := a.hour(ctx, r.Hour, clean(r.Hour.Source, maxSource)); err != nil {
					return err
				}
			}
			done++
		}
		if err := a.flush(ctx); err != nil {
			return err
		}
		next = first + done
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
	return next, a.work, err
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// adder adds what records say to a host's tables. What they add to each
// hour waits in pending until flush, which writes each hour and day once.
type adder struct {
	t       *sql.Tx
	host    string
	owner   string
	caps    counts
	pending map[int64]*sums // by the hour's start
	// work counts the rows read and written.
	work int
}

// stored is an interval kept before. One merged into another points to it.
type stored struct {
	start, end int64
	state, why string
	into       *stored
}

func (r *stored) live() *stored {
	for r != nil && r.into != nil {
		r = r.into
	}
	return r
}

// readStored reads intervals of the host.
func (a *adder) readStored(ctx context.Context, query string, args ...any) ([]*stored, error) {
	rows, err := a.t.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var out []*stored
	for rows.Next() {
		r := &stored{}
		if err := rows.Scan(&r.start, &r.end, &r.state, &r.why); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		out = append(out, r)
	}
	a.work += len(out) + 1
	slices.SortFunc(out, func(x, y *stored) int { return cmp.Compare(x.start, y.start) })
	return out, errors.Join(rows.Err(), rows.Close())
}

// intervalsAround are the intervals of a host that overlap or touch
// [?2, ?3), in order, at most ?4 of them and the one before: each part is
// read by its key.
const intervalsAround = `SELECT start_ms, end_ms, state, why FROM (SELECT * FROM activity_intervals WHERE host_id = ?1 AND start_ms < ?2
	ORDER BY start_ms DESC LIMIT 1) WHERE end_ms >= ?2
	UNION ALL SELECT * FROM (SELECT start_ms, end_ms, state, why FROM activity_intervals WHERE host_id = ?1 AND start_ms >= ?2 AND start_ms <= ?3
	ORDER BY start_ms LIMIT ?4)`

// interval keeps the parts of an interval within [from, to) that no
// interval kept before covers, joined to those of the same state and why
// next to them, and returns how many rows it added.
func (a *adder) interval(ctx context.Context, iv api.ActivityInterval, from, to int64) (int64, error) {
	start, end := max(millis(iv.Start), from), min(millis(iv.End), to)
	if start >= end {
		return 0, nil
	}
	near, err := a.readStored(ctx, intervalsAround, a.host, start, end, scanLimit+1)
	if err != nil || len(near) > scanLimit {
		return 0, err
	}
	var taken [][2]int64
	byEnd, byStart := map[int64]*stored{}, map[int64]*stored{}
	for _, r := range near {
		byEnd[r.end], byStart[r.start] = r, r
		if r.end > start && r.start < end {
			taken = append(taken, [2]int64{r.start, r.end})
		}
	}
	var added int64
	for _, p := range uncovered(start, end, taken) {
		prev, next := byEnd[p[0]].live(), byStart[p[1]]
		if prev != nil && (prev.state != iv.State || prev.why != iv.Why) {
			prev = nil
		}
		if next != nil && (next.into != nil || next.state != iv.State || next.why != iv.Why) {
			next = nil
		}
		switch {
		case prev != nil && next != nil:
			if err := a.exec(ctx, `DELETE FROM activity_intervals WHERE host_id = ? AND start_ms = ?`, a.host, next.start); err != nil {
				return 0, err
			}
			if err := a.exec(ctx, `UPDATE activity_intervals SET end_ms = ? WHERE host_id = ? AND start_ms = ?`, next.end, a.host, prev.start); err != nil {
				return 0, err
			}
			prev.end, next.into = next.end, prev
			byEnd[prev.end] = prev
			added--
		case prev != nil:
			if err := a.exec(ctx, `UPDATE activity_intervals SET end_ms = ? WHERE host_id = ? AND start_ms = ?`, p[1], a.host, prev.start); err != nil {
				return 0, err
			}
			prev.end = p[1]
			byEnd[prev.end] = prev
		case next != nil:
			if err := a.exec(ctx, `UPDATE activity_intervals SET start_ms = ? WHERE host_id = ? AND start_ms = ?`, p[0], a.host, next.start); err != nil {
				return 0, err
			}
			next.start = p[0]
		case p[1]-p[0] < minPiece:
			continue
		default:
			if err := a.exec(ctx, `INSERT INTO activity_intervals (host_id, start_ms, end_ms, state, why) VALUES (?,?,?,?,?)`,
				a.host, p[0], p[1], iv.State, iv.Why); err != nil {
				return 0, err
			}
			r := &stored{start: p[0], end: p[1], state: iv.State, why: iv.Why}
			byEnd[r.end] = r
			added++
		}
		a.spread(p[0], p[1], stateIndex[iv.State])
	}
	return added, nil
}

// exec writes, and counts the work.
func (a *adder) exec(ctx context.Context, query string, args ...any) error {
	a.work++
	_, err := a.t.ExecContext(ctx, query, args...)
	return err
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

// at returns what waits to be added to the hour that begins at h.
func (a *adder) at(h int64) *sums {
	p := a.pending[h]
	if p == nil {
		p = &sums{}
		a.pending[h] = p
	}
	return p
}

// spread adds the milliseconds from start to end to the hours they fall in,
// in the state with index state.
func (a *adder) spread(start, end int64, state int) {
	for at := start; at < end; {
		h := at - at%hourMS
		upTo := min(end, h+hourMS)
		a.at(h)[state] += upTo - at
		at = upTo
	}
}

// hour keeps the largest counts that the source of h has sent for its hour,
// and adds what they grew by to the hour. Past api.MaxActivitySources
// sources in an hour, it keeps nothing.
func (a *adder) hour(ctx context.Context, h *api.ActivityHour, source string) error {
	at, got := millis(h.Start), countsOf(h)
	var had counts
	a.work += 2
	err := a.t.QueryRowContext(ctx, `SELECT `+castColumns(countColumns)+` FROM activity_sources WHERE host_id = ? AND hour_ms = ? AND source = ?`,
		a.host, at, source).Scan(had.dest()...)
	known := err == nil
	switch {
	case errors.Is(err, sql.ErrNoRows):
		var n int
		a.work += api.MaxActivitySources
		if err := a.t.QueryRowContext(ctx, `SELECT COUNT(*) FROM activity_sources WHERE host_id = ? AND hour_ms = ?`, a.host, at).Scan(&n); err != nil {
			return err
		}
		if n >= api.MaxActivitySources {
			return nil
		}
	case err != nil:
		return err
	}
	keep, grew := had, false
	for k := range keep {
		had[k] = max(had[k], 0)
		if got[k] > keep[k] {
			keep[k], grew = got[k], true
		}
	}
	if known && !grew {
		return nil
	}
	args := []any{a.host, at, source}
	for _, n := range keep {
		args = append(args, n)
	}
	//nolint:gosec // columns of this package
	if _, err := a.t.ExecContext(ctx, `INSERT INTO activity_sources (host_id, hour_ms, source, `+strings.Join(countColumns, ", ")+`)
		VALUES (?,?,?`+strings.Repeat(",?", nCounts)+`) ON CONFLICT (host_id, hour_ms, source) DO UPDATE SET `+setColumns(countColumns),
		args...); err != nil {
		return err
	}
	p := a.at(at)
	for k := range keep {
		p[nStates+k] += keep[k] - had[k]
	}
	return nil
}

// flush adds what waits to the hours and to their days, no more than fits
// in each.
func (a *adder) flush(ctx context.Context) error {
	days := map[int64]*sums{}
	for _, h := range slices.Sorted(maps.Keys(a.pending)) {
		added, err := a.addTo(ctx, "activity_hourly", "hour_ms", h, a.pending[h], hourMS, a.caps, false)
		if err != nil {
			return err
		}
		d := days[h-h%dayMS]
		if d == nil {
			d = &sums{}
			days[h-h%dayMS] = d
		}
		for i, n := range added {
			d[i] += n
		}
	}
	clear(a.pending)
	var caps counts
	for k, n := range a.caps {
		caps[k] = 24 * n
	}
	for _, d := range slices.Sorted(maps.Keys(days)) {
		if _, err := a.addTo(ctx, "activity_daily", "day_ms", d, days[d], dayMS, caps, true); err != nil {
			return err
		}
	}
	return nil
}

// addTo adds add to the row of table whose key is at, no more than fits:
// room milliseconds of states in all, and caps of each count. It returns
// what it added. With owner, the row is the owner's.
func (a *adder) addTo(ctx context.Context, table, key string, at int64, add *sums, room int64, caps counts, owner bool) (sums, error) {
	var had sums
	//nolint:gosec // tables and columns of this package
	err := a.t.QueryRowContext(ctx, `SELECT `+castColumns(sumColumns)+` FROM `+table+` WHERE host_id = ? AND `+key+` = ?`,
		a.host, at).Scan(had.dest()...)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return sums{}, err
	}
	for i := range had {
		had[i] = max(had[i], 0)
	}
	added := fit(&had, add, room, caps)
	if added == (sums{}) {
		return added, nil
	}
	columns := sumColumns
	args := []any{a.host, at}
	for i := range had {
		args = append(args, had[i]+added[i])
	}
	if owner {
		columns = append(slices.Clone(sumColumns), "owner")
		args = append(args, a.owner)
	}
	//nolint:gosec // tables and columns of this package
	_, err = a.t.ExecContext(ctx, `INSERT INTO `+table+` (host_id, `+key+`, `+strings.Join(columns, ", ")+`) VALUES (?,?`+
		strings.Repeat(",?", len(columns))+`) ON CONFLICT (host_id, `+key+`) DO UPDATE SET `+setColumns(columns), args...)
	return added, err
}

// fit returns how much of add fits on top of had, which is not negative:
// room milliseconds of states in all, given first to the states that win,
// and caps of each count.
func fit(had, add *sums, room int64, caps counts) (out sums) {
	var used int64
	for i := range nStates {
		used = satAdd(used, had[i])
	}
	room = max(room-used, 0)
	for i := range nStates {
		out[i] = min(max(add[i], 0), room)
		room -= out[i]
	}
	for k := range nCounts {
		i := nStates + k
		out[i] = min(max(add[i], 0), max(caps[k]-had[i], 0))
	}
	return out
}

// satAdd adds two numbers that are not negative, up to the largest there is.
func satAdd(a, b int64) int64 {
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// castColumns selects columns as integers. SQLite turns a REAL too large
// for one into the largest.
func castColumns(columns []string) string {
	out := make([]string, len(columns))
	for i, c := range columns {
		out[i] = "CAST(" + c + " AS INTEGER)"
	}
	return strings.Join(out, ", ")
}

// setColumns sets columns to those of the row that conflicts.
func setColumns(columns []string) string {
	out := make([]string, len(columns))
	for i, c := range columns {
		out[i] = c + " = excluded." + c
	}
	return strings.Join(out, ", ")
}

func (c *counts) dest() []any {
	out := make([]any, len(c))
	for i := range c {
		out[i] = &c[i]
	}
	return out
}

func (s *sums) dest() []any {
	out := make([]any, len(s))
	for i := range s {
		out[i] = &s[i]
	}
	return out
}

// limitActivity counts the intervals added for a host, and removes its oldest
// if it has more than it may. The time they covered is not taken again.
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
	var upTo sql.NullInt64
	if err := t.QueryRowContext(ctx, `SELECT MAX(end_ms) FROM (SELECT end_ms FROM activity_intervals WHERE host_id = ? ORDER BY start_ms LIMIT ?)`,
		id, over).Scan(&upTo); err != nil {
		return err
	}
	res, err := t.ExecContext(ctx, `DELETE FROM activity_intervals WHERE host_id = ?1 AND start_ms IN
		(SELECT start_ms FROM activity_intervals WHERE host_id = ?1 ORDER BY start_ms LIMIT ?2)`, id, over)
	if err != nil {
		return err
	}
	gone, err := res.RowsAffected()
	if err != nil {
		return err
	}
	_, err = t.ExecContext(ctx, `UPDATE activity_usage SET intervals = MAX(intervals - ?, 0), covered_to = MAX(covered_to, ?) WHERE host_id = ?`,
		gone, upTo.Int64, id)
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
		// By whole hours: intake takes hours from the first whole hour
		// within what is kept, and so never one pruned.
		`DELETE FROM activity_hourly WHERE hour_ms < ?2`,
		`DELETE FROM activity_sources WHERE hour_ms < ?2`,
		`DELETE FROM activity_streams WHERE used_at < ?1`,
	} {
		if _, err := t.ExecContext(ctx, q, at, millis(before.Truncate(time.Hour))); err != nil {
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

// Add adds b to a, up to the largest numbers there are.
func (a *ActivityTotals) Add(b *ActivityTotals) {
	if a.States == nil {
		a.States = map[string]time.Duration{}
	}
	for k, v := range b.States {
		a.States[k] = time.Duration(satAdd(int64(a.States[k]), int64(v)))
	}
	a.CPUCoreSeconds = satAdd(a.CPUCoreSeconds, b.CPUCoreSeconds)
	a.GPUSeconds = satAdd(a.GPUSeconds, b.GPUSeconds)
	a.JobsDone = satAdd(a.JobsDone, b.JobsDone)
	a.JobsCut = satAdd(a.JobsCut, b.JobsCut)
	a.BytesIn = satAdd(a.BytesIn, b.BytesIn)
	a.BytesOut = satAdd(a.BytesOut, b.BytesOut)
}

// ActivityHour is what a machine did in an hour, or a day; or what machines
// did in one, or what one did in a period.
type ActivityHour struct {
	Host  string
	Start time.Time
	ActivityTotals
}

// maxRead is the most intervals that Intervals returns: those of a week
// whose intervals are each minPiece long.
const maxRead = 7*24*3600/10 + 2

// Intervals returns a host's intervals that overlap [from, to), cut to it:
// the first maxRead of them.
func (s *Store) Intervals(ctx context.Context, id string, from, to time.Time) ([]ActivityInterval, error) {
	rows, err := s.read.QueryContext(ctx, intervalsAround, id, millis(from), millis(to)-1, maxRead)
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
		if end <= millis(from) {
			continue
		}
		iv.Start, iv.End = fromMillis(max(start, millis(from))), fromMillis(min(end, millis(to)))
		out = append(out, iv)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(x, y ActivityInterval) int { return x.Start.Compare(y.Start) })
	return out, nil
}

// ActivitySums returns what hosts did from from to to: in each hour, or in
// each day with days, summed over the hosts; or with byHost, what each host
// did in all that time. With no hosts, all of them. A count that cannot be
// read is none, and one too large is the largest there is.
func (s *Store) ActivitySums(ctx context.Context, hosts []string, from, to time.Time, days, byHost bool) ([]ActivityHour, error) {
	table, at := "activity_hourly", "hour_ms"
	if days {
		table, at = "activity_daily", "day_ms"
	}
	key := at
	if byHost {
		key = "host_id"
	}
	where, args := at+` >= ? AND `+at+` < ?`, []any{millis(from), millis(to)}
	switch len(hosts) {
	case 0:
	case 1:
		where += ` AND host_id = ?`
		args = append(args, hosts[0])
	default:
		ids, err := json.Marshal(hosts)
		if err != nil {
			return nil, err
		}
		where += ` AND host_id IN (SELECT value FROM json_each(?))`
		args = append(args, string(ids))
	}
	totals := make([]string, len(sumColumns))
	for i, c := range sumColumns {
		totals[i] = "TOTAL(" + c + ")"
	}
	//nolint:gosec // tables and columns of this package
	rows, err := s.read.QueryContext(ctx, `SELECT `+key+`, `+strings.Join(totals, ", ")+` FROM `+table+` WHERE `+where+`
		GROUP BY `+key+` ORDER BY `+key, args...)
	if err != nil {
		return nil, err
	}
	var out []ActivityHour
	for rows.Next() {
		var h ActivityHour
		var start int64
		var f [nStates + nCounts]float64
		dest := []any{&start}
		if byHost {
			dest[0] = &h.Host
		}
		for i := range f {
			dest = append(dest, &f[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		if !byHost {
			h.Start = fromMillis(start)
		}
		h.States = map[string]time.Duration{}
		for i, state := range api.ActivityStates {
			if ms := toCount(f[i]); ms > 0 {
				h.States[state] = time.Duration(min(ms, math.MaxInt64/int64(time.Millisecond))) * time.Millisecond
			}
		}
		h.CPUCoreSeconds, h.GPUSeconds, h.JobsDone = toCount(f[nStates]), toCount(f[nStates+1]), toCount(f[nStates+2])
		h.JobsCut, h.BytesIn, h.BytesOut = toCount(f[nStates+3]), toCount(f[nStates+4]), toCount(f[nStates+5])
		out = append(out, h)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// toCount turns a sum into a count: none if it is not positive, and the
// largest there is if it is too large.
func toCount(f float64) int64 {
	switch {
	case !(f > 0):
		return 0
	case f >= math.MaxInt64:
		return math.MaxInt64
	}
	return int64(f)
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
