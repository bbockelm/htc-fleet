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

// boardTop is how many teams, or institutions, the chart of the leaderboard
// names. The rest are one part, Other.
const boardTop = 5

// boardHoursFor is the period of the chart of the leaderboard.
const boardHoursFor = "7d"

// Kinds of a part of the chart of the leaderboard.
const (
	seriesTeam        = "team"
	seriesInstitution = "institution"
	seriesOther       = "other"
	seriesNone        = "none"
)

// webSeries is a part of the chart of the leaderboard: a visible team, or an
// institution, all others, or the machines that count toward none. Values
// are hours of what the chart measures, one for each of its hours; Total adds
// them up.
type webSeries struct {
	Kind   string    `json:"kind"`
	Title  string    `json:"title,omitempty"` // of a team or an institution
	Total  float64   `json:"total"`
	Values []float64 `json:"values"`
}

// webBoardChart is what machines gave in each hour, by team or by
// institution: GPU-hours or CPU core-hours.
type webBoardChart struct {
	From   time.Time   `json:"from"`
	To     time.Time   `json:"to"`
	By     string      `json:"by"`
	Unit   string      `json:"unit"`
	Hours  []time.Time `json:"hours"` // when each begins
	Series []webSeries `json:"series"`
}

// webBoardHours answers with the chart of the leaderboard. It is the same for
// everybody: it names only visible teams, and institutions.
func (s *Server) webBoardHours(w http.ResponseWriter, r *http.Request, _ *request) {
	s.serveBoardHours(w, r, false)
}

// serveBoardHours answers with the chart of the leaderboard. That of the
// public leaderboard names only teams and institutions that enough machines
// ran jobs for, and any cache may keep it.
func (s *Server) serveBoardHours(w http.ResponseWriter, r *http.Request, public bool) {
	by, ok := readBoardBy(w, r)
	if !ok {
		return
	}
	unit, ok := readBoardUnit(w, r)
	if !ok {
		return
	}
	key, least := "hours "+boardHoursFor+" "+by+" "+unit, 0
	if public {
		key, least = "public "+key, s.cfg.PublicMinMachines
	}
	body, err := s.keptAnswer(r.Context(), key, func(ctx context.Context) (any, error) { return s.boardHours(ctx, by, unit, least) })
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

// readBoardUnit reads whether a request is of teams or of institutions, or
// answers it and returns false.
func readBoardUnit(w http.ResponseWriter, r *http.Request) (string, bool) {
	unit := cmp.Or(r.URL.Query().Get("unit"), "teams")
	if unit != "teams" && unit != "institutions" {
		badFilter(w)
		return "", false
	}
	return unit, true
}

// boardHours sums what machines gave in each hour of the period, by team or
// by institution. Each machine counts toward the team it counted toward at
// the time, as on the leaderboard of teams, and toward the institution of
// that team then, if the team is visible now. What machines gave toward none
// counts as none, except what the machines of people whom staff took off the
// leaderboard gave in no team. A team or an institution is named only if at
// least least machines ran jobs for it.
func (s *Server) boardHours(ctx context.Context, by, unit string, least int) (*webBoardChart, error) {
	now := time.Now()
	first := boardFrom(boardHoursFor, now)
	out := &webBoardChart{From: first, To: now, By: by, Unit: unit, Hours: []time.Time{}}
	for at := first; at.Before(now); at = at.Add(time.Hour) {
		out.Hours = append(out.Hours, at)
	}
	spans, err := s.store.CountingSpans(ctx, first, now)
	var teams []*store.Team
	var insts []*store.Institution
	var names map[string]store.BoardName
	var hosts []*store.Host
	if err == nil {
		teams, err = s.store.Teams(ctx)
	}
	if err == nil && unit == "institutions" {
		insts, err = s.store.Institutions(ctx)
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
	// Spans are grouped by machine, team and institution.
	type key struct{ host, team, institution string }
	var keys []key
	index := map[key]int{}
	group := make([]int, len(spans))
	for i, sp := range spans {
		k := key{sp.HostID, sp.TeamID, sp.InstitutionID}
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
	visible := map[string]bool{}
	var named []chartGroup
	for _, t := range teams {
		visible[t.ID] = t.Visible
		if unit == "teams" {
			named = append(named, chartGroup{id: t.ID, title: t.Title, visible: t.Visible})
		}
	}
	for _, x := range insts {
		named = append(named, chartGroup{id: x.ID, title: x.Title, visible: true})
	}
	parts := make([]groupHour, len(got))
	for i, g := range got {
		k := keys[g.Group]
		part := groupHour{group: k.team, host: k.host, counted: !off[k.host], hour: g.Hour, did: g.Contribution}
		if unit == "institutions" {
			part.group = ""
			if visible[k.team] {
				part.group = k.institution
			}
		}
		parts[i] = part
	}
	kind := seriesTeam
	if unit == "institutions" {
		kind = seriesInstitution
	}
	out.Series = boardSeries(by, kind, first, len(out.Hours), named, parts, all, least)
	return out, nil
}

// chartGroup is a team or an institution that the chart may name.
type chartGroup struct {
	id, title string
	visible   bool
}

// groupHour is what a machine did in an hour toward a team or an institution,
// or toward none if group is "". Counted says that the machine counts toward
// none when in no team.
type groupHour struct {
	group, host string
	counted     bool
	hour        time.Time
	did         store.Contribution
}

// boardSeries splits what machines did in each of n hours from first: the
// boardTop visible groups that gave the most, of those that at least least
// machines ran jobs for, then Other, which is all other groups, then None,
// which is what all, the hours that counted machines did, less what they did
// toward groups, and what other machines did toward none. Other and None are
// left out if they are nothing. No group that is not visible is named.
func boardSeries(by, kind string, first time.Time, n int, groups []chartGroup, parts []groupHour, all []store.ActivityHour, least int) []webSeries {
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
		g             chartGroup
		values        []float64
		total, second float64
		ran           map[string]bool // machines that ran jobs for it
	}
	byID := map[string]*sums{}
	for _, g := range groups {
		byID[g.id] = &sums{g: g, values: make([]float64, n), ran: map[string]bool{}}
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
		if p.group == "" {
			none.Values[k] += v
			continue
		}
		if g := byID[p.group]; g != nil {
			g.values[k] += v
			g.total += v
			g.second += w
			if ranJobs(p.did) {
				g.ran[p.host] = true
			}
		} else {
			other.Values[k] += v // a group that is gone
		}
	}
	var ranked []*sums
	for _, g := range byID {
		if g.g.visible && g.total > 0 && len(g.ran) >= least {
			ranked = append(ranked, g)
		}
	}
	slices.SortFunc(ranked, func(a, b *sums) int {
		return cmp.Or(cmp.Compare(b.total, a.total), cmp.Compare(b.second, a.second), cmp.Compare(a.g.title, b.g.title), cmp.Compare(a.g.id, b.g.id))
	})
	ranked = ranked[:min(len(ranked), boardTop)]
	out := []webSeries{}
	for _, g := range ranked {
		out = append(out, webSeries{Kind: kind, Title: g.g.title, Total: g.total, Values: g.values})
	}
	for _, group := range groups {
		if g := byID[group.id]; !slices.Contains(ranked, g) {
			for k, v := range g.values {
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
