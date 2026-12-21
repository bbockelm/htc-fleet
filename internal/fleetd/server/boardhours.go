package server

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// boardTop is how many teams the chart of the leaderboard names. The rest
// are one part, Other.
const boardTop = 5

// boardHoursFor is the period of the chart of the leaderboard.
const boardHoursFor = "7d"

// Kinds of a part of the chart of the leaderboard.
const (
	seriesTeam  = "team"
	seriesOther = "other"
	seriesNone  = "none"
)

// webSeries is a part of the chart of the leaderboard: a visible team, all
// other teams, or the machines that count toward no team. Values are hours of
// what the chart measures, one for each of its hours; Total adds them up.
type webSeries struct {
	Kind   string    `json:"kind"`
	Title  string    `json:"title,omitempty"` // of a team
	Total  float64   `json:"total"`
	Values []float64 `json:"values"`
}

// webBoardChart is what machines gave in each hour, by team: GPU-hours or
// CPU core-hours.
type webBoardChart struct {
	From   time.Time   `json:"from"`
	To     time.Time   `json:"to"`
	By     string      `json:"by"`
	Hours  []time.Time `json:"hours"` // when each begins
	Series []webSeries `json:"series"`
}

// webBoardHours answers with the chart of the leaderboard. It is the same for
// everybody: it names only visible teams.
func (s *Server) webBoardHours(w http.ResponseWriter, r *http.Request, _ *request) {
	s.serveBoardHours(w, r, false)
}

// serveBoardHours answers with the chart of the leaderboard, which any cache
// may keep if public.
func (s *Server) serveBoardHours(w http.ResponseWriter, r *http.Request, public bool) {
	by, ok := readBoardBy(w, r)
	if !ok {
		return
	}
	body, err := s.keptAnswer(r.Context(), "hours "+boardHoursFor+" "+by, func(ctx context.Context) (any, error) { return s.boardHours(ctx, by) })
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	if public {
		w.Header().Set("Cache-Control", "public, max-age="+strconv.Itoa(int(publicBoardFor.Seconds())))
	}
	writeKept(w, body)
}

// webPublicBoardHours is webBoardHours for anybody, if the public leaderboard
// is on.
func (s *Server) webPublicBoardHours(w http.ResponseWriter, r *http.Request, q *request) {
	if !s.publicOK(w, r, q) {
		return
	}
	s.serveBoardHours(w, r, true)
}

// readBoardBy reads what a chart of the leaderboard measures, or answers the
// request and returns false.
func readBoardBy(w http.ResponseWriter, r *http.Request) (string, bool) {
	by := cmp.Or(r.URL.Query().Get("by"), "gpu")
	if by != "gpu" && by != "cpu" {
		badFilter(w)
		return "", false
	}
	return by, true
}

// boardHours sums what machines gave in each hour of the period, by team.
// Each machine counts toward the team it counted toward at the time, as on
// the leaderboard of teams. What machines gave while in no team counts
// toward none, except those of people whom staff took off the leaderboard.
func (s *Server) boardHours(ctx context.Context, by string) (*webBoardChart, error) {
	now := time.Now()
	first := boardFrom(boardHoursFor, now)
	out := &webBoardChart{From: first, To: now, By: by, Hours: []time.Time{}}
	for at := first; at.Before(now); at = at.Add(time.Hour) {
		out.Hours = append(out.Hours, at)
	}
	spans, err := s.store.CountingSpans(ctx, first, now)
	var teams []*store.Team
	var names map[string]store.BoardName
	var hosts []*store.Host
	if err == nil {
		teams, err = s.store.Teams(ctx)
	}
	if err == nil {
		names, err = s.store.BoardNames(ctx)
	}
	if err == nil {
		hosts, err = s.store.Hosts(ctx)
	}
	if err != nil {
		return nil, err
	}
	off := map[string]bool{}
	var counted []string
	for _, h := range hosts {
		if names[h.Owner].Hidden {
			off[h.ID] = true
		} else {
			counted = append(counted, h.ID)
		}
	}
	// Spans are grouped by team and by whether their machine counts toward
	// no team when it is in none.
	type key struct {
		team string
		off  bool
	}
	var keys []key
	index := map[key]int{}
	group := make([]int, len(spans))
	for i, sp := range spans {
		k := key{sp.TeamID, off[sp.HostID]}
		if _, ok := index[k]; !ok {
			index[k] = len(keys)
			keys = append(keys, k)
		}
		group[i] = index[k]
	}
	got, err := s.store.GroupHours(ctx, spans, group)
	var all []store.ActivityHour
	if err == nil && len(counted) > 0 {
		if len(off) == 0 {
			counted = nil // all of them
		}
		all, err = s.store.ActivitySums(ctx, counted, first, now, false)
	}
	if err != nil {
		return nil, err
	}
	parts := make([]teamHour, len(got))
	for i, g := range got {
		k := keys[g.Group]
		parts[i] = teamHour{team: k.team, counted: !k.off, hour: g.Hour, did: g.Contribution}
	}
	out.Series = boardSeries(by, first, len(out.Hours), teams, parts, all)
	return out, nil
}

// teamHour is what the machines of a team did in an hour. Counted says that
// they count toward no team when in none.
type teamHour struct {
	team    string
	counted bool
	hour    time.Time
	did     store.Contribution
}

// boardSeries splits what machines did in each of n hours from first: the
// boardTop visible teams that gave the most, then Other, which is all other
// teams, then None, which is what all, the hours that machines did, less what
// the counted machines did in teams. Other and None are left out if they are
// nothing. No team that is not visible is named.
func boardSeries(by string, first time.Time, n int, teams []*store.Team, parts []teamHour, all []store.ActivityHour) []webSeries {
	measure := func(c store.Contribution) (float64, float64) {
		if by == "cpu" {
			return c.CPUCoreSeconds / 3600, c.GPUSeconds / 3600
		}
		return c.GPUSeconds / 3600, c.CPUCoreSeconds / 3600
	}
	at := func(t time.Time) int {
		if t.Before(first) {
			return -1
		}
		if k := int(t.Sub(first) / time.Hour); k < n {
			return k
		}
		return -1
	}
	type sums struct {
		t             *store.Team
		values        []float64
		total, second float64
	}
	byID := map[string]*sums{}
	for _, t := range teams {
		byID[t.ID] = &sums{t: t, values: make([]float64, n)}
	}
	other := webSeries{Kind: seriesOther, Values: make([]float64, n)}
	none := webSeries{Kind: seriesNone, Values: make([]float64, n)}
	for _, h := range all {
		if k := at(h.Start); k >= 0 {
			v, _ := measure(store.Contribution{CPUCoreSeconds: float64(h.CPUCoreSeconds), GPUSeconds: float64(h.GPUSeconds)})
			none.Values[k] += v
		}
	}
	for _, p := range parts {
		k := at(p.hour)
		if k < 0 {
			continue
		}
		v, w := measure(p.did)
		if p.counted {
			none.Values[k] -= v
		}
		if t := byID[p.team]; t != nil {
			t.values[k] += v
			t.total += v
			t.second += w
		} else {
			other.Values[k] += v // a team that is gone
		}
	}
	var ranked []*sums
	for _, t := range byID {
		if t.t.Visible && t.total > 0 {
			ranked = append(ranked, t)
		}
	}
	slices.SortFunc(ranked, func(a, b *sums) int {
		return cmp.Or(cmp.Compare(b.total, a.total), cmp.Compare(b.second, a.second), cmp.Compare(a.t.Title, b.t.Title), cmp.Compare(a.t.ID, b.t.ID))
	})
	ranked = ranked[:min(len(ranked), boardTop)]
	out := []webSeries{}
	for _, t := range ranked {
		out = append(out, webSeries{Kind: seriesTeam, Title: t.t.Title, Total: t.total, Values: t.values})
	}
	for _, team := range teams {
		if t := byID[team.ID]; !slices.Contains(ranked, t) {
			for k, v := range t.values {
				other.Values[k] += v
			}
		}
	}
	for _, x := range []*webSeries{&other, &none} {
		for k, v := range x.Values {
			// What is left of a sum less its parts may be a little off.
			if v < 1e-9 {
				v = 0
			}
			x.Values[k] = v
			x.Total += v
		}
		if x.Total > 0 {
			out = append(out, *x)
		}
	}
	return out
}
