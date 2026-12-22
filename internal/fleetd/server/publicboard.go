package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/fleetd/webui"
)

// The public leaderboard is the leaderboard of teams and institutions for
// anybody, without signing in, if FLEETD_PUBLIC_LEADERBOARD is set. It shows
// no person. It names every visible team, and every institution with a
// visible team; all else that machines did is summed as one, Other.

// publicBoardFor is how long an answer of the public leaderboard is kept.
const publicBoardFor = time.Minute

// publicPerMinute are the requests for the public leaderboard that one
// network may make in a minute.
const publicPerMinute = 120

// publicGroup is a team or an institution on the public leaderboard, or
// all the others, which it does not name.
type publicGroup struct {
	Rank  *int   `json:"rank"`
	Title string `json:"title"`
	// Other is all the others, without a title, a rank, products or GPUs.
	Other       bool   `json:"other,omitempty"`
	Institution string `json:"institution,omitempty"` // of a team
	Teams       int    `json:"teams,omitempty"`       // of an institution: its visible teams
	lent
	webContribution
}

// publicTotals add up the entries of the public leaderboard: what machines
// did in the period, and the machines in the fleet now.
type publicTotals struct {
	Machines int `json:"machines"`
	webContribution
}

type publicBoard struct {
	Unit    string        `json:"unit"`
	Period  string        `json:"period"`
	By      string        `json:"by"`
	Totals  publicTotals  `json:"totals"`
	Entries []publicGroup `json:"entries"`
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
	entries, err := s.publicGroups(ctx, unit == "institutions", period)
	if err != nil {
		return nil, err
	}
	rankBoard(entries, by, func(e *publicGroup) ranked {
		return ranked{e.webContribution, e.Title, e.Other, &e.Rank}
	})
	// In the order of the entries, so that the sum is always the same.
	var totals publicTotals
	for _, e := range entries {
		totals.Machines += e.Machines
		totals.add(e.webContribution)
	}
	return &publicBoard{Unit: unit, Period: period, By: by, Totals: totals, Entries: entries}, nil
}

// otherGroups is the key of what the public leaderboard does not name.
const otherGroups = "\x00other"

// publicGroups are the entries of the public leaderboard of teams or of
// institutions, without ranks: every visible team, or every institution
// with a visible team, and Other, if there is any. Other is all else that
// machines did: in teams that are not visible or are gone, toward no
// institution or one that is not named, and in no team. Only visible teams
// count toward an institution. The machines of people whom staff took off
// the board count toward their teams, and not in no team.
func (s *Server) publicGroups(ctx context.Context, byInstitution bool, period string) ([]publicGroup, error) {
	teams, err := s.store.Teams(ctx)
	var insts map[string]*store.Institution
	var hosts []*store.Host
	var names map[string]store.BoardName
	if err == nil {
		insts, err = s.institutionsByID(ctx)
	}
	if err == nil {
		hosts, err = s.store.Hosts(ctx)
	}
	if err == nil {
		names, err = s.store.BoardNames(ctx)
	}
	if err != nil {
		return nil, err
	}
	team, named := map[string]*store.Team{}, map[string]bool{}
	for _, t := range teams {
		team[t.ID] = t
		switch {
		case !t.Visible:
		case !byInstitution:
			named[t.ID] = true
		case insts[t.InstitutionID] != nil:
			named[t.InstitutionID] = true
		}
	}
	// groupOf is what a machine counts toward in a team and an institution;
	// in no team, Other.
	groupOf := func(teamID, institutionID string) string {
		g := teamID
		if byInstitution {
			g = institutionID
		}
		if t := team[teamID]; t != nil && t.Visible && named[g] {
			return g
		}
		return otherGroups
	}
	// counted are the machines whose time in no team counts.
	counted := map[string]bool{}
	for _, h := range hosts {
		counted[h.ID] = h.Owner != "" && !names[h.Owner].Hidden
	}
	now := time.Now()
	spans, sums, err := s.spanParts(ctx, boardFrom(period, now), now, func(sp store.CountingSpan) bool { return sp.TeamID != "" || counted[sp.HostID] })
	if err != nil {
		return nil, err
	}
	did := map[string]store.Contribution{}
	for i, sp := range spans {
		g := groupOf(sp.TeamID, sp.InstitutionID)
		sum := did[g]
		sum.Add(sums[i])
		did[g] = sum
	}
	has, err := s.lentBy(ctx, func(m store.Lender) string {
		if t := team[m.TeamID]; t != nil {
			return groupOf(t.ID, t.InstitutionID)
		}
		if m.TeamID == "" && names[m.Owner].Hidden {
			return ""
		}
		return otherGroups
	})
	if err != nil {
		return nil, err
	}
	entries := []publicGroup{}
	ids, all := publicTitles(teams, insts, byInstitution)
	for i, id := range ids {
		if e := all[i]; named[id] {
			e.lent, e.webContribution = has[id].listed(), contribution(did[id])
			entries = append(entries, e)
		}
	}
	// Of Other, how many machines, and not which.
	if rest, n := did[otherGroups], has[otherGroups].listed().Machines; rest.Any() || n > 0 {
		entries = append(entries, publicGroup{Other: true, lent: lent{Machines: n, Products: []string{}}, webContribution: contribution(rest)})
	}
	return entries, nil
}

// publicTitles are the teams, with the titles of their institutions, or the
// institutions, with the number of their visible teams, and their ids.
func publicTitles(teams []*store.Team, insts map[string]*store.Institution, byInstitution bool) ([]string, []publicGroup) {
	var ids []string
	var out []publicGroup
	if !byInstitution {
		for _, t := range teams {
			e := publicGroup{Title: t.Title}
			if x := insts[t.InstitutionID]; x != nil {
				e.Institution = x.Title
			}
			ids, out = append(ids, t.ID), append(out, e)
		}
		return ids, out
	}
	for _, x := range insts {
		e := publicGroup{Title: x.Title}
		for _, t := range teams {
			if t.InstitutionID == x.ID && t.Visible {
				e.Teams++
			}
		}
		ids, out = append(ids, x.ID), append(out, e)
	}
	return ids, out
}
