package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/api"
)

// Contribution is what machines gave: the seconds in which jobs ran and in
// which they were ready for jobs, what the jobs used, and how many of them
// ended of themselves. Of an hour that counts in part, so do its jobs.
type Contribution struct {
	WorkingSeconds, ReadySeconds float64
	CPUCoreSeconds, GPUSeconds   float64
	JobsDone                     float64
}

// Add adds b to a.
func (a *Contribution) Add(b Contribution) {
	a.WorkingSeconds += b.WorkingSeconds
	a.ReadySeconds += b.ReadySeconds
	a.CPUCoreSeconds += b.CPUCoreSeconds
	a.GPUSeconds += b.GPUSeconds
	a.JobsDone += b.JobsDone
}

// Any reports whether there is anything.
func (a Contribution) Any() bool { return a != Contribution{} }

// contributed sums the columns of a Contribution, in its order, each times
// weight.
func contributed(weight string) string {
	var out []string
	for _, c := range []string{"working_ms", "ready_ms", "cpu_core_s", "gpu_s", "jobs_done"} {
		out = append(out, "TOTAL(MAX(CAST("+c+" AS REAL), 0)"+weight+")")
	}
	return strings.Join(out, ", ")
}

// scan reads what contributed selects after key.
func (a *Contribution) scan(rows *sql.Rows, key ...any) error {
	if err := rows.Scan(append(key, &a.WorkingSeconds, &a.ReadySeconds, &a.CPUCoreSeconds, &a.GPUSeconds, &a.JobsDone)...); err != nil {
		return err
	}
	a.WorkingSeconds /= 1000
	a.ReadySeconds /= 1000
	return nil
}

// HostSums returns what each host did from from to to, whole hours both,
// by host: of hosts, or with none of all of them.
func (s *Store) HostSums(ctx context.Context, hosts []string, from, to time.Time) (map[string]*ActivityTotals, error) {
	// Whole days come from the days' totals, the rest from the hours.
	a, b := millis(from), millis(to)
	d0, d1 := (a+dayMS-1)/dayMS*dayMS, b/dayMS*dayMS
	if d1 < d0 {
		d0, d1 = b, b
	}
	only, args := "", []any{d0, d1, a, b}
	if len(hosts) > 0 {
		only, args = ` AND host_id IN (SELECT value FROM json_each(?5))`, append(args, toJSON(hosts))
	}
	columns := strings.Join(sumColumns, ", ")
	//nolint:gosec // columns of this package
	rows, err := s.read.QueryContext(ctx, `SELECT host_id, `+totalColumns()+` FROM (
		SELECT host_id, `+columns+` FROM activity_daily WHERE day_ms >= ?1 AND day_ms < ?2`+only+`
		UNION ALL SELECT host_id, `+columns+` FROM activity_hourly WHERE hour_ms >= ?3 AND hour_ms < ?1`+only+`
		UNION ALL SELECT host_id, `+columns+` FROM activity_hourly WHERE hour_ms >= ?2 AND hour_ms < ?4`+only+`)
		GROUP BY host_id`, args...)
	if err != nil {
		return nil, err
	}
	out := map[string]*ActivityTotals{}
	for rows.Next() {
		var id string
		t, err := scanTotals(rows, &id)
		if err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		out[id] = t
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// HostDays returns what each of hosts did on the days that the hours from
// from to to are in, in order. A day begins at midnight where clocks are east
// ahead of UTC.
func (s *Store) HostDays(ctx context.Context, hosts []string, from, to time.Time, east time.Duration) (map[string][]ActivityHour, error) {
	ahead := int64(east / time.Millisecond)
	//nolint:gosec // columns of this package
	rows, err := s.read.QueryContext(ctx, `SELECT h.value, (a.hour_ms + ?4) / ?5 AS day, `+totalColumns()+`
		FROM json_each(?1) h CROSS JOIN activity_hourly a ON a.host_id = h.value AND a.hour_ms >= ?2 AND a.hour_ms < ?3
		GROUP BY h.value, day ORDER BY h.value, day`, toJSON(hosts), millis(from), millis(to), ahead, dayMS)
	if err != nil {
		return nil, err
	}
	out := map[string][]ActivityHour{}
	for rows.Next() {
		var id string
		var day int64
		t, err := scanTotals(rows, &id, &day)
		if err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		out[id] = append(out[id], ActivityHour{Start: fromMillis(day*dayMS - ahead), ActivityTotals: *t})
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// SpanSums adds up what each machine did in each span: one for each span, in
// order. An hour that a span covers in part counts by the part. Hours from
// before kept are no longer there; of a day with such hours, a span gets its
// part of the day.
func (s *Store) SpanSums(ctx context.Context, spans []CountingSpan, kept time.Time) ([]Contribution, error) {
	var days, hours []piece
	now, first := millis(s.now()), millis(kept)
	for i, sp := range spans {
		a, b := millis(sp.From), millis(sp.To)
		if a >= b {
			continue
		}
		d0, d1 := (a+dayMS-1)/dayMS*dayMS, b/dayMS*dayMS
		if d0 < d1 {
			days = append(days, piece{Span: i, Host: sp.HostID, From: d0, To: d1, Weight: 1})
		}
		// What is left is in at most two days: the one a is in, unless it
		// begins at a, and the one b is in.
		edges := [][2]int64{{a, min(d0, b)}, {max(d1, a), b}}
		if d1 < d0 {
			edges = edges[:1] // both are in one day
		}
		for _, e := range edges {
			switch {
			case e[0] >= e[1]:
			case e[0]-e[0]%dayMS < first:
				days = append(days, part(i, sp.HostID, e[0], e[1], dayMS, now))
			default:
				hours = append(hours, byHour(i, sp.HostID, e[0], e[1], now)...)
			}
		}
	}
	out := make([]Contribution, len(spans))
	for _, q := range []struct {
		table, key string
		pieces     []piece
	}{{"activity_daily", "day_ms", days}, {"activity_hourly", "hour_ms", hours}} {
		if len(q.pieces) == 0 {
			continue
		}
		if err := s.sumPieces(ctx, q.table, q.key, q.pieces, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// GroupHour is what the machines of a group of spans did in an hour.
type GroupHour struct {
	Group int
	Hour  time.Time
	Contribution
}

// GroupHours adds up what the machine of each span did in each hour, by the
// group of the span: group[i] is that of spans[i]. An hour that a span covers
// in part counts by the part. Hours no longer kept count for nothing.
func (s *Store) GroupHours(ctx context.Context, spans []CountingSpan, group []int) ([]GroupHour, error) {
	if len(group) != len(spans) {
		return nil, fmt.Errorf("%d groups for %d spans", len(group), len(spans))
	}
	now := millis(s.now())
	var pieces []piece
	for i, sp := range spans {
		if a, b := millis(sp.From), millis(sp.To); a < b {
			pieces = append(pieces, byHour(group[i], sp.HostID, a, b, now)...)
		}
	}
	if len(pieces) == 0 {
		return nil, nil
	}
	//nolint:gosec // columns of this package
	rows, err := s.read.QueryContext(ctx, `SELECT p.i, x.hour_ms, `+contributed(" * p.w")+`
		FROM (SELECT value ->> 'i' AS i, value ->> 'h' AS h, value ->> 'a' AS a, value ->> 'b' AS b, value ->> 'w' AS w FROM json_each(?)) p
		CROSS JOIN activity_hourly x ON x.host_id = p.h AND x.hour_ms >= p.a AND x.hour_ms < p.b GROUP BY p.i, x.hour_ms ORDER BY x.hour_ms, p.i`,
		toJSON(pieces))
	if err != nil {
		return nil, err
	}
	var out []GroupHour
	for rows.Next() {
		var g GroupHour
		var hour int64
		if err := g.scan(rows, &g.Group, &hour); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		g.Hour = fromMillis(hour)
		out = append(out, g)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}

// piece is the rows of a host from From to To, of which Weight counts toward
// a span.
type piece struct {
	Span   int     `json:"i"`
	Host   string  `json:"h"`
	From   int64   `json:"a"`
	To     int64   `json:"b"`
	Weight float64 `json:"w"`
}

// part is the part [a, b) of the one row, size long, that it is in. A row
// that now is in holds only what was done until now.
func part(span int, host string, a, b, size, now int64) piece {
	start := a - a%size
	long := min(start+size, max(now, b)) - start
	return piece{Span: span, Host: host, From: start, To: start + 1, Weight: float64(b-a) / float64(long)}
}

// byHour are the pieces of the hours in [a, b): the whole ones, and the part
// of the first and the last.
func byHour(span int, host string, a, b, now int64) []piece {
	h0, h1 := (a+hourMS-1)/hourMS*hourMS, b/hourMS*hourMS
	if h1 < h0 {
		return []piece{part(span, host, a, b, hourMS, now)}
	}
	var out []piece
	if a < h0 {
		out = append(out, part(span, host, a, h0, hourMS, now))
	}
	if h0 < h1 {
		out = append(out, piece{Span: span, Host: host, From: h0, To: h1, Weight: 1})
	}
	if h1 < b {
		out = append(out, part(span, host, h1, b, hourMS, now))
	}
	return out
}

func (s *Store) sumPieces(ctx context.Context, table, key string, pieces []piece, out []Contribution) error {
	//nolint:gosec // tables and columns of this package
	rows, err := s.read.QueryContext(ctx, `SELECT p.i, `+contributed(" * p.w")+`
		FROM (SELECT value ->> 'i' AS i, value ->> 'h' AS h, value ->> 'a' AS a, value ->> 'b' AS b, value ->> 'w' AS w FROM json_each(?)) p
		CROSS JOIN `+table+` x ON x.host_id = p.h AND x.`+key+` >= p.a AND x.`+key+` < p.b GROUP BY p.i`, toJSON(pieces))
	if err != nil {
		return err
	}
	for rows.Next() {
		var i int
		var c Contribution
		if err := c.scan(rows, &i); err != nil {
			return errors.Join(err, rows.Close())
		}
		if i < 0 || i >= len(out) {
			return errors.Join(fmt.Errorf("span %d of %d", i, len(out)), rows.Close())
		}
		out[i].Add(c)
	}
	return errors.Join(rows.Err(), rows.Close())
}

// totalColumns sums sumColumns.
func totalColumns() string {
	out := make([]string, len(sumColumns))
	for i, c := range sumColumns {
		out[i] = "TOTAL(" + c + ")"
	}
	return strings.Join(out, ", ")
}

// scanTotals reads key and what totalColumns selects. A count that cannot be
// read is none, and one too large is the largest there is.
func scanTotals(rows *sql.Rows, key ...any) (*ActivityTotals, error) {
	var f [nStates + nCounts]float64
	dest := key
	for i := range f {
		dest = append(dest, &f[i])
	}
	if err := rows.Scan(dest...); err != nil {
		return nil, err
	}
	return &ActivityTotals{
		States:         statesOf(f[:nStates]),
		CPUCoreSeconds: toCount(f[nStates]), GPUSeconds: toCount(f[nStates+1]),
		JobsDone: toCount(f[nStates+2]), JobsCut: toCount(f[nStates+3]),
		BytesIn: toCount(f[nStates+4]), BytesOut: toCount(f[nStates+5]),
	}, nil
}

// statesOf are the milliseconds in each state that is there.
func statesOf(ms []float64) map[string]time.Duration {
	out := map[string]time.Duration{}
	for i, state := range api.ActivityStates {
		if n := toCount(ms[i]); n > 0 {
			out[state] = time.Duration(min(n, math.MaxInt64/int64(time.Millisecond))) * time.Millisecond
		}
	}
	return out
}

// Lender is a machine in the fleet, its owner, and the team it counts
// toward.
type Lender struct {
	Host, Owner, OwnerName string
	Product                string
	GPU                    bool
	TeamID                 string // "" for none
}

// Lenders returns the active machines.
func (s *Store) Lenders(ctx context.Context) ([]Lender, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT h.id, h.owner, h.owner_name,
		CASE WHEN json_valid(h.machine) THEN CAST(COALESCE(json_extract(h.machine, '$.product'), '') AS TEXT) ELSE '' END,
		CASE WHEN json_valid(h.machine) THEN COALESCE(json_extract(h.machine, '$.gpu'), '') != '' ELSE 0 END, COALESCE(m.team_id, '')
		FROM hosts h LEFT JOIN machine_teams m ON m.host_id = h.id WHERE h.state = 'active' ORDER BY h.id`)
	if err != nil {
		return nil, err
	}
	var out []Lender
	for rows.Next() {
		var l Lender
		if err := rows.Scan(&l.Host, &l.Owner, &l.OwnerName, &l.Product, &l.GPU, &l.TeamID); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		out = append(out, l)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}
