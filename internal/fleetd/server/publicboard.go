package server

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/fleetd/webui"
)

// The public leaderboard is the leaderboard of teams and institutions for
// anybody, without signing in, if FLEETD_PUBLIC_LEADERBOARD is set. It shows
// no person. It names a team or an institution only if it is visible, and
// at least FLEETD_PUBLIC_LEADERBOARD_MIN_MACHINES of its machines ran jobs in
// the period; the others are summed as one, Other.

// publicBoardFor is how long an answer of the public leaderboard is kept.
const publicBoardFor = time.Minute

// publicPerMinute are the requests for the public leaderboard that one
// network may make in a minute.
const publicPerMinute = 120

// publicGroup is a team or an institution on the public leaderboard, or
// all the others, which it does not name.
type publicGroup struct {
	Rank        *int   `json:"rank"`
	Title       string `json:"title"`
	Other       bool   `json:"other,omitempty"`       // all the others, without a title or a rank
	Institution string `json:"institution,omitempty"` // of a team
	Teams       int    `json:"teams,omitempty"`       // of an institution: its visible teams
	lent
	webContribution
}

// publicTotals add up the people on the public leaderboard, and the machines
// that they have in the fleet now.
type publicTotals struct {
	Machines int `json:"machines"`
	webContribution
}

type publicBoard struct {
	Unit   string       `json:"unit"`
	Period string       `json:"period"`
	By     string       `json:"by"`
	Totals publicTotals `json:"totals"`
	// MinMachines is how many machines must have run jobs for a team or an
	// institution in the period for the board to name it.
	MinMachines int           `json:"min_machines"`
	Entries     []publicGroup `json:"entries"`
}

// publicAnswers keeps the answers of the public leaderboard, by unit, period
// and what they rank by, and those of the chart of the leaderboard, so that
// requests cannot make the service sum the fleet for each one.
type publicAnswers struct {
	mu   sync.Mutex // held while an answer is made
	kept map[string]publicAnswer
	// made counts the answers made. Tests read it.
	made int
}

type publicAnswer struct {
	body []byte
	at   time.Time
}

// pagesOfPublicBoard serves the pages of the public leaderboard, if it is
// on, and otherwise answers as for pages that do not exist.
func (s *Server) pagesOfPublicBoard(w http.ResponseWriter, r *http.Request, q *request) {
	if s.cfg.PublicLeaderboard {
		s.webPages(w, r, q)
		return
	}
	s.servePages(w, r, func(w http.ResponseWriter, r *http.Request) { webui.NotFound(s.pages, w, r) })
}

// webPublicBoard ranks the teams or the institutions that the public
// leaderboard names, as webTeamBoard does, and adds up all others as one
// entry without a rank.
func (s *Server) webPublicBoard(w http.ResponseWriter, r *http.Request, q *request) {
	if !s.publicOK(w, r, q) {
		return
	}
	unit, ok := readBoardUnit(w, r)
	if !ok {
		return
	}
	by, period, ok := readBoard(w, r)
	if !ok {
		return
	}
	body, err := s.publicAnswer(r.Context(), unit, period, by)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age="+strconv.Itoa(int(publicBoardFor.Seconds())))
	writeKept(w, body)
}

// publicOK answers a request of the public leaderboard and returns false if
// it is off, or if the request's network asks too often.
func (s *Server) publicOK(w http.ResponseWriter, r *http.Request, q *request) bool {
	if !s.cfg.PublicLeaderboard {
		s.webNotFound(w, r, q)
		return false
	}
	if !s.publicLimit.allow(s.clientIP(r)) {
		w.Header().Set("Retry-After", "60")
		webError(w, http.StatusTooManyRequests, "busy", "Too many requests from this network. Try again in a minute.")
		return false
	}
	return true
}

// writeKept answers with a kept answer.
func writeKept(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body) //nolint:gosec // JSON that this service made, served as JSON
}

// publicAnswer is the answer for a unit, period and ranking: the one kept,
// if it is recent, or a new one.
func (s *Server) publicAnswer(ctx context.Context, unit, period, by string) ([]byte, error) {
	return s.keptAnswer(ctx, unit+" "+period+" "+by, func(ctx context.Context) (any, error) { return s.makePublicBoard(ctx, unit, period, by) })
}

// keptAnswer is the answer kept for key, if it is recent, or a new one that
// build makes. The answer must be the same for everybody who may read it.
func (s *Server) keptAnswer(ctx context.Context, key string, build func(context.Context) (any, error)) ([]byte, error) {
	a := &s.public
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if kept, ok := a.kept[key]; ok && now.Sub(kept.at) < publicBoardFor {
		return kept.body, nil
	}
	board, err := build(ctx)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(board)
	if err != nil {
		return nil, err
	}
	body = append(body, '\n')
	if a.kept == nil {
		a.kept = map[string]publicAnswer{}
	}
	a.kept[key] = publicAnswer{body: body, at: now}
	a.made++
	return body, nil
}

func (s *Server) makePublicBoard(ctx context.Context, unit, period, by string) (*publicBoard, error) {
	totals, err := s.publicTotals(ctx, period)
	if err != nil {
		return nil, err
	}
	entries, err := s.publicGroups(ctx, unit == "institutions", period)
	if err != nil {
		return nil, err
	}
	rankBoard(entries, by, func(e *publicGroup) ranked {
		return ranked{e.webContribution, e.Title, e.Other, &e.Rank}
	})
	return &publicBoard{Unit: unit, Period: period, By: by, Totals: totals, MinMachines: s.cfg.PublicMinMachines, Entries: entries}, nil
}

// publicTotals add up what the machines of all people did in the period, and
// count the machines that they have in the fleet now. Staff's choice to take
// somebody off the board leaves them out.
func (s *Server) publicTotals(ctx context.Context, period string) (publicTotals, error) {
	var totals publicTotals
	sums, err := s.ownerSums(ctx, period)
	var names map[string]store.BoardName
	var has map[string]*lent
	if err == nil {
		names, err = s.store.BoardNames(ctx)
	}
	if err == nil {
		has, err = s.lentBy(ctx, func(m store.Lender) string { return m.Owner })
	}
	if err != nil {
		return totals, err
	}
	for p, l := range has {
		if !names[p].Hidden {
			totals.Machines += l.Machines
		}
	}
	// In one order, so that the sum is always the same.
	var sum store.Contribution
	for _, p := range slices.Sorted(maps.Keys(sums)) {
		if !names[p].Hidden {
			sum.Add(sums[p])
		}
	}
	totals.webContribution = contribution(sum)
	return totals, nil
}

// otherGroups is the key of the groups that the public leaderboard does not
// name.
const otherGroups = "\x00other"

// publicGroups are the entries of the public leaderboard of teams or of
// institutions, without ranks. Of what machines did in teams, it names the
// visible teams, or the institutions of visible teams, that enough machines
// ran jobs for in the period. All else that machines did in teams, also in
// teams that are not visible or are gone, is one entry, Other, if there is
// any. Only visible teams count toward an institution.
func (s *Server) publicGroups(ctx context.Context, byInstitution bool, period string) ([]publicGroup, error) {
	teams, err := s.store.Teams(ctx)
	var insts map[string]*store.Institution
	if err == nil {
		insts, err = s.institutionsByID(ctx)
	}
	if err != nil {
		return nil, err
	}
	team := map[string]*store.Team{}
	for _, t := range teams {
		team[t.ID] = t
	}
	// groupOf is what a machine in a team counts toward; "" is nothing.
	groupOf := func(teamID, institutionID string) string {
		if !byInstitution {
			return teamID
		}
		if t := team[teamID]; t != nil && t.Visible {
			return institutionID
		}
		return ""
	}
	now := time.Now()
	spans, sums, err := s.spanParts(ctx, boardFrom(period, now), now, nil)
	if err != nil {
		return nil, err
	}
	did, ran := groupSums(spans, sums, groupOf)
	named := func(g string) bool {
		if byInstitution {
			return insts[g] != nil && len(ran[g]) >= s.cfg.PublicMinMachines
		}
		t := team[g]
		return t != nil && t.Visible && len(ran[g]) >= s.cfg.PublicMinMachines
	}
	has, err := s.lentBy(ctx, func(m store.Lender) string {
		var g string
		if t := team[m.TeamID]; t != nil {
			g = groupOf(t.ID, t.InstitutionID)
		}
		switch {
		case g == "":
			return ""
		case named(g):
			return g
		}
		return otherGroups
	})
	if err != nil {
		return nil, err
	}
	entries := []publicGroup{}
	add := func(id string, e publicGroup) {
		if named(id) {
			e.lent, e.webContribution = has[id].listed(), contribution(did[id])
			entries = append(entries, e)
		}
	}
	if byInstitution {
		for _, x := range insts {
			e := publicGroup{Title: x.Title}
			for _, t := range teams {
				if t.InstitutionID == x.ID && t.Visible {
					e.Teams++
				}
			}
			add(x.ID, e)
		}
	} else {
		for _, t := range teams {
			e := publicGroup{Title: t.Title}
			if x := insts[t.InstitutionID]; x != nil {
				e.Institution = x.Title
			}
			add(t.ID, e)
		}
	}
	// In one order, so that the sum is always the same.
	var rest store.Contribution
	for _, g := range slices.Sorted(maps.Keys(did)) {
		if !named(g) {
			rest.Add(did[g])
		}
	}
	if other := has[otherGroups].listed(); rest.Any() || other.Machines > 0 {
		entries = append(entries, publicGroup{Other: true, lent: other, webContribution: contribution(rest)})
	}
	return entries, nil
}

// groupSums adds up what machines did in spans, by what groupOf says that
// each counts toward, and finds the machines that ran jobs for each. Spans
// toward "" are left out.
func groupSums(spans []store.CountingSpan, sums []store.Contribution, groupOf func(team, institution string) string) (map[string]store.Contribution, map[string]map[string]bool) {
	did := map[string]store.Contribution{}
	ran := map[string]map[string]bool{}
	for i, sp := range spans {
		g := groupOf(sp.TeamID, sp.InstitutionID)
		if g == "" {
			continue
		}
		sum := did[g]
		sum.Add(sums[i])
		did[g] = sum
		if ranJobs(sums[i]) {
			if ran[g] == nil {
				ran[g] = map[string]bool{}
			}
			ran[g][sp.HostID] = true
		}
	}
	return did, ran
}
