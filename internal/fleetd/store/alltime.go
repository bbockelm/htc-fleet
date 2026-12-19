package store

import (
	"context"
	"errors"
	"sync"
	"time"
)

// The sums of all time are kept for the days that are over, and brought up
// to date with what changed since: the days that ended, and the machines
// whose days before today changed. A day counts as over a while after it
// ends, so that what a machine adds to it as it ends is in it.
const dayOver = time.Minute

// pastDays numbers the changes to machines' days that are over.
type pastDays struct {
	mu    sync.Mutex
	n     int64
	hosts map[string]int64 // the number of each host's last change
}

// note notes a change to the hosts' days that are over, once it is in the
// database.
func (p *pastDays) note(hosts ...string) {
	if len(hosts) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hosts == nil {
		p.hosts = map[string]int64{}
	}
	p.n++
	for _, h := range hosts {
		p.hosts[h] = p.n
	}
}

// since returns the hosts changed after n, and the number to ask with next.
func (p *pastDays) since(n int64) (map[string]bool, int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]bool{}
	for h, at := range p.hosts {
		if at > n {
			out[h] = true
		}
	}
	return out, p.n
}

// overBy is the start of the first day that is not over at now.
func overBy(now time.Time) int64 {
	t := millis(now.Add(-dayOver))
	return t - t%dayMS
}

// ownerTotals are the sums of the days that are over, by host and owner.
type ownerTotals struct {
	mu     sync.Mutex
	upto   int64 // the days before it are in
	seen   int64 // the last change of pastDays in them
	byHost map[string]map[string]Contribution
}

// OwnerSums returns what each person's machines did in all time, also those
// that are gone.
func (s *Store) OwnerSums(ctx context.Context) (map[string]Contribution, error) {
	c := &s.owners
	c.mu.Lock()
	defer c.mu.Unlock()
	out, err := s.ownerSums(ctx, c)
	if err != nil {
		c.byHost = nil // half brought up to date
	}
	return out, err
}

// ownerSums brings c up to date and adds the days that are not over.
func (s *Store) ownerSums(ctx context.Context, c *ownerTotals) (map[string]Contribution, error) {
	upto := overBy(s.now())
	changed, seen := s.past.since(c.seen)
	if c.byHost == nil || upto < c.upto {
		c.byHost, c.upto, changed = map[string]map[string]Contribution{}, 0, nil
	}
	// The days that ended since, of all machines.
	if c.upto < upto {
		// All of them the first time: the whole table is read faster in its
		// order than by the index of days.
		table := byDay
		if c.upto == 0 {
			table = `activity_daily NOT INDEXED`
		}
		if err := s.ownerDays(ctx, c.byHost, table, `day_ms >= ? AND day_ms < ?`, c.upto, upto); err != nil {
			return nil, err
		}
	}
	// All days of the machines that changed.
	if len(changed) > 0 {
		hosts := make([]string, 0, len(changed))
		for h := range changed {
			hosts = append(hosts, h)
			delete(c.byHost, h)
		}
		if err := s.ownerDays(ctx, c.byHost, `activity_daily`, `day_ms < ? AND host_id IN (SELECT value FROM json_each(?))`, upto, toJSON(hosts)); err != nil {
			return nil, err
		}
	}
	c.upto, c.seen = upto, seen
	out := map[string]Contribution{}
	for _, owners := range c.byHost {
		for owner, sum := range owners {
			total := out[owner]
			total.Add(sum)
			out[owner] = total
		}
	}
	// And the days that are not over.
	now := map[string]map[string]Contribution{}
	if err := s.ownerDays(ctx, now, byDay, `day_ms >= ?`, upto); err != nil {
		return nil, err
	}
	for _, owners := range now {
		for owner, sum := range owners {
			total := out[owner]
			total.Add(sum)
			out[owner] = total
		}
	}
	return out, nil
}

// byDay reads the rows of some days by the index of days.
const byDay = `activity_daily INDEXED BY activity_daily_at`

// ownerDays adds the rows of table where where to by.
func (s *Store) ownerDays(ctx context.Context, by map[string]map[string]Contribution, table, where string, args ...any) error {
	//nolint:gosec // tables, columns and conditions of this package
	rows, err := s.read.QueryContext(ctx, `SELECT host_id, owner, `+contributed("")+` FROM `+table+`
		WHERE owner != '' AND `+where+` GROUP BY host_id, owner`, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var host, owner string
		var c Contribution
		if err := c.scan(rows, &host, &owner); err != nil {
			return errors.Join(err, rows.Close())
		}
		if by[host] == nil {
			by[host] = map[string]Contribution{}
		}
		total := by[host][owner]
		total.Add(c)
		by[host][owner] = total
	}
	return errors.Join(rows.Err(), rows.Close())
}

// spanTotals are the sums of the days that are over, of each span.
type spanTotals struct {
	mu   sync.Mutex
	seen int64
	sums map[spanKey]*spanTotal
}

type spanKey struct {
	host, team, institution string
	from                    int64
}

type spanTotal struct {
	upto int64 // the end of what is in it
	sum  Contribution
}

// SpanTotals is SpanSums of spans that end at now or before, kept for the
// days that are over. Those that end at now go on.
func (s *Store) SpanTotals(ctx context.Context, spans []CountingSpan, kept, now time.Time) ([]Contribution, error) {
	c := &s.spans
	c.mu.Lock()
	defer c.mu.Unlock()
	upto := overBy(s.now())
	changed, seen := s.past.since(c.seen)
	old := c.sums
	c.sums = map[spanKey]*spanTotal{}
	// What is asked for: the part of each total that is missing, and the
	// part of each span that is not over.
	var ask []CountingSpan
	var into []*spanTotal // where each piece goes; nil is the span's own
	var of []int
	for i, sp := range spans {
		from, to := millis(sp.From), millis(sp.To)
		if end := min(to, upto); from < end {
			k := spanKey{sp.HostID, sp.TeamID, sp.InstitutionID, from}
			t := old[k]
			if t == nil || changed[sp.HostID] || t.upto > end {
				t = &spanTotal{upto: from}
			}
			if t.upto < end {
				piece := sp
				piece.From, piece.To = fromMillis(t.upto), fromMillis(end)
				ask, into, of = append(ask, piece), append(into, t), append(of, i)
				t.upto = end
			}
			c.sums[k] = t
		}
		if from = max(from, upto); from < to {
			piece := sp
			piece.From = fromMillis(from)
			if sp.To.Equal(now) {
				// The rows of the days, which hold all of their hours so far.
				piece.To = fromMillis(to - to%dayMS + dayMS)
			}
			ask, into, of = append(ask, piece), append(into, nil), append(of, i)
		}
	}
	got, err := s.SpanSums(ctx, ask, kept)
	if err != nil {
		c.sums = nil
		return nil, err
	}
	out := make([]Contribution, len(spans))
	for j, sum := range got {
		if into[j] != nil {
			into[j].sum.Add(sum)
		} else {
			out[of[j]].Add(sum)
		}
	}
	for i, sp := range spans {
		if t := c.sums[spanKey{sp.HostID, sp.TeamID, sp.InstitutionID, millis(sp.From)}]; t != nil {
			out[i].Add(t.sum)
		}
	}
	c.seen = seen
	return out, nil
}
