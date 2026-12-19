package server

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// Sum is what machines did in a span of time.
type Sum struct {
	GPUSeconds, CoreSeconds, WorkingSeconds float64
}

func (s *Sum) add(o Sum) {
	s.GPUSeconds += o.GPUSeconds
	s.CoreSeconds += o.CoreSeconds
	s.WorkingSeconds += o.WorkingSeconds
}

// contributionSums adds up what each machine did in each span: one Sum for
// each span, in order. The machines' activity provides it. Without it the
// leaderboard of teams and institutions lists them with their totals
// pending.
type contributionSums interface {
	SumSpans(ctx context.Context, spans []store.CountingSpan) ([]Sum, error)
}

// boardPeriods are the periods of the leaderboard; zero is all time.
var boardPeriods = map[string]time.Duration{"7d": 7 * 24 * time.Hour, "all": 0}

type webBoardEntry struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	Institution *webRef `json:"institution,omitempty"` // of a team
	Teams       int     `json:"teams,omitempty"`       // of an institution: its visible teams
	Machines    int     `json:"machines"`
	// Nil while the totals are pending.
	Rank      *int     `json:"rank"`
	GPUHours  *float64 `json:"gpu_hours"`
	CoreHours *float64 `json:"core_hours"`
	Hours     *float64 `json:"hours"`
}

// webTeamBoard ranks the visible teams, or the institutions, by what their
// machines did in the period. Each machine counts toward the team, and so the
// institution, it counted toward at the time.
func (s *Server) webTeamBoard(w http.ResponseWriter, r *http.Request, _ *request) {
	ctx := r.Context()
	v := r.URL.Query()
	unit, by, period := v.Get("unit"), cmp.Or(v.Get("by"), "gpu"), cmp.Or(v.Get("period"), "7d")
	span, okPeriod := boardPeriods[period]
	if (unit != "teams" && unit != "institutions") || (by != "gpu" && by != "cpu") || !okPeriod {
		badFilter(w)
		return
	}
	teams, err := s.store.Teams(ctx)
	var insts map[string]*store.Institution
	if err == nil {
		insts, err = s.institutionsByID(ctx)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	var entries []webBoardEntry
	keys := []string{} // what each entry sums, by entry
	if unit == "teams" {
		for _, t := range teams {
			if t.Visible {
				entries = append(entries, webBoardEntry{ID: t.ID, Title: t.Title, Institution: refOf(insts, t.InstitutionID), Machines: t.Machines})
				keys = append(keys, t.ID)
			}
		}
	} else {
		for _, x := range insts {
			// Only its visible teams count, as on the board of teams.
			e := webBoardEntry{ID: x.ID, Title: x.Title}
			for _, t := range teams {
				if t.InstitutionID == x.ID && t.Visible {
					e.Machines += t.Machines
					e.Teams++
				}
			}
			entries = append(entries, e)
			keys = append(keys, x.ID)
		}
	}
	totals := "pending"
	if s.sums != nil {
		now := time.Now()
		from := time.Time{}
		if span > 0 {
			from = now.Add(-span)
		}
		visible := map[string]bool{}
		for _, t := range teams {
			visible[t.ID] = t.Visible
		}
		sums, err := s.spanSums(ctx, from, now, unit == "institutions", visible)
		if err != nil {
			s.webFail(w, r, err)
			return
		}
		for i := range entries {
			sum := sums[keys[i]]
			gpu, core, hours := sum.GPUSeconds/3600, sum.CoreSeconds/3600, sum.WorkingSeconds/3600
			entries[i].GPUHours, entries[i].CoreHours, entries[i].Hours = &gpu, &core, &hours
		}
		rankBoard(entries, by)
		totals = "ready"
	} else {
		slices.SortFunc(entries, func(a, b webBoardEntry) int { return cmp.Compare(a.Title, b.Title) })
	}
	if entries == nil {
		entries = []webBoardEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"unit": unit, "period": period, "by": by, "totals": totals, "entries": entries})
}

// spanSums adds up what machines did between from and to, by team or by
// institution, for the teams that are visible now. A team that staff hide
// takes all it did off the board, and brings it back when shown again.
func (s *Server) spanSums(ctx context.Context, from, to time.Time, byInstitution bool, visible map[string]bool) (map[string]Sum, error) {
	all, err := s.store.CountingSpans(ctx, from, to)
	if err != nil {
		return nil, err
	}
	spans := slices.DeleteFunc(all, func(sp store.CountingSpan) bool { return !visible[sp.TeamID] })
	sums, err := s.sums.SumSpans(ctx, spans)
	if err != nil {
		return nil, err
	}
	out := map[string]Sum{}
	for i, sp := range spans {
		key := sp.TeamID
		if byInstitution {
			key = sp.InstitutionID
		}
		if key == "" || i >= len(sums) {
			continue
		}
		total := out[key]
		total.add(sums[i])
		out[key] = total
	}
	return out, nil
}

// rankBoard orders entries by GPU-hours or CPU core-hours, the other one
// breaking ties, and numbers them. Equal totals share a rank.
func rankBoard(entries []webBoardEntry, by string) {
	first, second := func(e webBoardEntry) float64 { return *e.GPUHours }, func(e webBoardEntry) float64 { return *e.CoreHours }
	if by == "cpu" {
		first, second = second, first
	}
	slices.SortFunc(entries, func(a, b webBoardEntry) int {
		return cmp.Or(cmp.Compare(first(b), first(a)), cmp.Compare(second(b), second(a)), cmp.Compare(a.Title, b.Title))
	})
	for i := range entries {
		rank := i + 1
		if i > 0 && first(entries[i]) == first(entries[i-1]) && second(entries[i]) == second(entries[i-1]) {
			rank = *entries[i-1].Rank
		}
		entries[i].Rank = &rank
	}
}
