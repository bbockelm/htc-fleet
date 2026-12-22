package server

import (
	"cmp"
	"context"
	"maps"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// boardPeriods are the periods of the leaderboard; zero is all time.
var boardPeriods = map[string]time.Duration{"7d": 7 * 24 * time.Hour, "all": 0}

// boardFrom is when a period of the leaderboard that ends now begins: at a
// whole hour, as the totals of machines do.
func boardFrom(period string, now time.Time) time.Time {
	if long := boardPeriods[period]; long > 0 {
		return now.Add(-long).Truncate(time.Hour)
	}
	return time.Time{}
}

// readBoard reads what a request for the leaderboard ranks by and its period,
// or answers it and returns false.
func readBoard(w http.ResponseWriter, r *http.Request) (by, period string, ok bool) {
	v := r.URL.Query()
	by, period = cmp.Or(v.Get("by"), "gpu"), cmp.Or(v.Get("period"), "7d")
	if _, known := boardPeriods[period]; !known || by != "gpu" && by != "cpu" {
		badFilter(w)
		return "", "", false
	}
	return by, period, true
}

// webContribution is what the machines of an entry gave, in hours, and the
// jobs that ended of themselves on them. Offered are the hours in which they
// were ready for jobs, with or without one.
type webContribution struct {
	GPUHours     float64 `json:"gpu_hours"`
	CoreHours    float64 `json:"core_hours"`
	Hours        float64 `json:"hours"`
	OfferedHours float64 `json:"offered_hours"`
	Jobs         int64   `json:"jobs"`
}

// add adds b to a.
func (a *webContribution) add(b webContribution) {
	a.GPUHours += b.GPUHours
	a.CoreHours += b.CoreHours
	a.Hours += b.Hours
	a.OfferedHours += b.OfferedHours
	a.Jobs += b.Jobs
}

func contribution(c store.Contribution) webContribution {
	return webContribution{GPUHours: c.GPUSeconds / 3600, CoreHours: c.CPUCoreSeconds / 3600, Hours: c.WorkingSeconds / 3600,
		OfferedHours: (c.WorkingSeconds + c.ReadySeconds) / 3600, Jobs: int64(math.Round(c.JobsDone))}
}

// lent is which machines an entry has in the fleet now.
type lent struct {
	Machines int      `json:"machines"`
	Products []string `json:"products"` // the most common first
	GPUs     bool     `json:"gpus"`     // whether one has a GPU

	count map[string]int
}

func (l *lent) add(m store.Lender) {
	if l.count == nil {
		l.count = map[string]int{}
	}
	l.Machines++
	l.GPUs = l.GPUs || m.GPU
	if p := cleanText(m.Product, 100); p != "" {
		l.count[p]++
	}
}

// listed is l with its products in order.
func (l *lent) listed() lent {
	if l == nil {
		return lent{Products: []string{}}
	}
	out := lent{Machines: l.Machines, GPUs: l.GPUs, Products: slices.AppendSeq([]string{}, maps.Keys(l.count))}
	slices.SortFunc(out.Products, func(a, b string) int { return cmp.Or(cmp.Compare(l.count[b], l.count[a]), cmp.Compare(a, b)) })
	return out
}

// lentBy groups the machines in the fleet by key, leaving out those with none.
func (s *Server) lentBy(ctx context.Context, key func(store.Lender) string) (map[string]*lent, error) {
	machines, err := s.store.Lenders(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]*lent{}
	for _, m := range machines {
		k := key(m)
		if k == "" {
			continue
		}
		if out[k] == nil {
			out[k] = &lent{}
		}
		out[k].add(m)
	}
	return out, nil
}

type webBoardEntry struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	Institution *webRef `json:"institution,omitempty"` // of a team
	Teams       int     `json:"teams,omitempty"`       // of an institution: its visible teams
	// Mine says that the person is in the team, or in a team in the
	// institution.
	Mine bool `json:"mine"`
	// Visible is false for a team that only staff see here. It has no rank.
	Visible bool `json:"visible"`
	Rank    *int `json:"rank"`
	lent
	webContribution
}

// webTeamBoard ranks the visible teams, or the institutions, by what their
// machines did in the period. Each machine counts toward the team, and so the
// institution, it counted toward at the time.
func (s *Server) webTeamBoard(w http.ResponseWriter, r *http.Request, q *request) {
	ctx := r.Context()
	unit := r.URL.Query().Get("unit")
	if unit != "teams" && unit != "institutions" {
		badFilter(w)
		return
	}
	by, period, ok := readBoard(w, r)
	if !ok {
		return
	}
	entries, err := s.teamEntries(ctx, q.session.Principal, q.staff, unit == "institutions", period)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	rankBoard(entries, by, func(e *webBoardEntry) ranked {
		return ranked{e.webContribution, e.Title, !e.Visible, &e.Rank}
	})
	writeJSON(w, http.StatusOK, map[string]any{"unit": unit, "period": period, "by": by, "entries": entries})
}

// teamEntries are the entries of the teams, or the institutions, that a
// reader may see, without ranks. Staff also see the teams that are not
// visible. Mine is of the teams of reader, if there is one.
func (s *Server) teamEntries(ctx context.Context, reader string, staff, byInstitution bool, period string) ([]webBoardEntry, error) {
	teams, err := s.store.Teams(ctx)
	var insts map[string]*store.Institution
	mine := map[string]bool{}
	if err == nil {
		insts, err = s.institutionsByID(ctx)
	}
	if err == nil && reader != "" {
		mine, err = s.store.Memberships(ctx, reader)
	}
	if err != nil {
		return nil, err
	}
	// Only its visible teams count toward an institution.
	shown, instOf := map[string]bool{}, map[string]string{}
	for _, t := range teams {
		shown[t.ID] = t.Visible || staff && !byInstitution
		instOf[t.ID] = t.InstitutionID
	}
	has, err := s.lentBy(ctx, func(m store.Lender) string {
		switch {
		case !shown[m.TeamID]:
			return ""
		case byInstitution:
			return instOf[m.TeamID]
		}
		return m.TeamID
	})
	if err != nil {
		return nil, err
	}
	now := time.Now()
	sums, err := s.spanSums(ctx, boardFrom(period, now), now, byInstitution, shown)
	if err != nil {
		return nil, err
	}
	entries := []webBoardEntry{}
	if !byInstitution {
		for _, t := range teams {
			if _, member := mine[t.ID]; shown[t.ID] {
				entries = append(entries, webBoardEntry{ID: t.ID, Title: t.Title, Institution: refOf(insts, t.InstitutionID), Mine: member,
					Visible: t.Visible, lent: has[t.ID].listed(), webContribution: contribution(sums[t.ID])})
			}
		}
		return entries, nil
	}
	for _, x := range insts {
		e := webBoardEntry{ID: x.ID, Title: x.Title, Visible: true, lent: has[x.ID].listed(), webContribution: contribution(sums[x.ID])}
		for _, t := range teams {
			if t.InstitutionID == x.ID && t.Visible {
				e.Teams++
				_, member := mine[t.ID]
				e.Mine = e.Mine || member
			}
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// spanSums adds up what machines did between from and to, by team or by
// institution, for the teams that are shown now. A team that staff hide
// takes all it did off the board, and brings it back when shown again.
func (s *Server) spanSums(ctx context.Context, from, to time.Time, byInstitution bool, shown map[string]bool) (map[string]store.Contribution, error) {
	spans, sums, err := s.spanParts(ctx, from, to, func(sp store.CountingSpan) bool { return shown[sp.TeamID] })
	if err != nil {
		return nil, err
	}
	out := map[string]store.Contribution{}
	for i, sp := range spans {
		key := sp.TeamID
		if byInstitution {
			key = sp.InstitutionID
		}
		if key == "" {
			continue
		}
		total := out[key]
		total.Add(sums[i])
		out[key] = total
	}
	return out, nil
}

// spanParts are the spans between from and to in which machines counted
// toward teams, and those in which the machines in the fleet counted toward
// none, with no TeamID, and what the machine did in each: those that keep
// keeps, or all if it is nil.
func (s *Server) spanParts(ctx context.Context, from, to time.Time, keep func(store.CountingSpan) bool) ([]store.CountingSpan, []store.Contribution, error) {
	spans, err := s.store.CountingSpans(ctx, from, to)
	var hosts []*store.Host
	if err == nil {
		hosts, err = s.store.Hosts(ctx)
	}
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, 0, len(hosts))
	for _, h := range hosts {
		ids = append(ids, h.ID)
	}
	spans = append(spans, noTeamSpans(ids, spans, from, to)...)
	drop := func(sp store.CountingSpan) bool { return keep != nil && !keep(sp) }
	kept := to.Add(-s.activityLimits().Keep)
	var sums []store.Contribution
	if from.IsZero() {
		// Of all spans, so that boards that keep others keep the same.
		sums, err = s.store.SpanTotals(ctx, spans, kept)
	} else {
		spans = slices.DeleteFunc(spans, drop)
		sums, err = s.store.SpanSums(ctx, spans, kept)
	}
	if err != nil {
		return nil, nil, err
	}
	if from.IsZero() && keep != nil {
		var keptSpans []store.CountingSpan
		var keptSums []store.Contribution
		for i, sp := range spans {
			if !drop(sp) {
				keptSpans, keptSums = append(keptSpans, sp), append(keptSums, sums[i])
			}
		}
		spans, sums = keptSpans, keptSums
	}
	return spans, sums, nil
}

// noTeamSpans are the times between from and to in which each of hosts
// counted toward no team: what spans, those in which machines counted toward
// teams, leave.
func noTeamSpans(hosts []string, spans []store.CountingSpan, from, to time.Time) []store.CountingSpan {
	in := map[string][]store.CountingSpan{}
	for _, sp := range spans {
		in[sp.HostID] = append(in[sp.HostID], sp)
	}
	var out []store.CountingSpan
	for _, h := range hosts {
		list := in[h]
		slices.SortFunc(list, func(x, y store.CountingSpan) int { return x.From.Compare(y.From) })
		at := from
		for _, sp := range list {
			if at.Before(sp.From) {
				out = append(out, store.CountingSpan{HostID: h, From: at, To: sp.From})
			}
			if sp.To.After(at) {
				at = sp.To
			}
		}
		if at.Before(to) {
			out = append(out, store.CountingSpan{HostID: h, From: at, To: to})
		}
	}
	return out
}

// ranked is what rankBoard reads of an entry: its totals, its name, whether it
// is left out of the ranks, and where its rank goes.
type ranked struct {
	webContribution
	name string
	out  bool
	rank **int
}

// rankBoard orders entries by GPU-hours or CPU core-hours, the other one
// breaking ties, and numbers them. Equal totals share a rank. Entries that are
// left out come last, without one.
func rankBoard[E any](entries []E, by string, of func(*E) ranked) {
	first, second := func(r ranked) float64 { return r.GPUHours }, func(r ranked) float64 { return r.CoreHours }
	if by == "cpu" {
		first, second = second, first
	}
	slices.SortStableFunc(entries, func(x, y E) int {
		a, b := of(&x), of(&y)
		if a.out != b.out {
			if a.out {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(first(b), first(a)), cmp.Compare(second(b), second(a)), cmp.Compare(a.name, b.name))
	})
	rank := 0
	var last ranked
	for i := range entries {
		e := of(&entries[i])
		if e.out {
			break
		}
		if i == 0 || first(e) != first(last) || second(e) != second(last) {
			rank = i + 1
		}
		n := rank
		*e.rank, last = &n, e
	}
}
