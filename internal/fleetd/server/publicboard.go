package server

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/fleetd/webui"
)

// The public leaderboard is the leaderboard for anybody, without signing in,
// if FLEETD_PUBLIC_LEADERBOARD is set. It names only the people who chose to
// show their name there, and nothing else of who anybody is.

// publicBoardFor is how long an answer of the public leaderboard is kept.
const publicBoardFor = time.Minute

// publicPerMinute are the requests for the public leaderboard that one
// network may make in a minute.
const publicPerMinute = 120

// publicContributor is one person on the public leaderboard.
type publicContributor struct {
	Rank *int `json:"rank"`
	// Name is the one they chose, if they chose to show it here.
	Name string `json:"name,omitempty"`
	lent
	webContribution

	principal string
}

// publicGroup is a team or an institution on the public leaderboard.
type publicGroup struct {
	Rank        *int   `json:"rank"`
	Title       string `json:"title"`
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
	Unit    string       `json:"unit"`
	Period  string       `json:"period"`
	By      string       `json:"by"`
	Totals  publicTotals `json:"totals"`
	Entries any          `json:"entries"`
}

// publicAnswers keeps the answers of the public leaderboard, by unit, period
// and what they rank by, so that requests without a session cannot make the
// service sum the fleet for each one.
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

// webPublicBoard ranks people, visible teams or institutions as webBoard and
// webTeamBoard do for somebody signed in who is not staff, without anything
// of who anybody is but the names that people chose to show here.
func (s *Server) webPublicBoard(w http.ResponseWriter, r *http.Request, q *request) {
	if !s.cfg.PublicLeaderboard {
		s.webNotFound(w, r, q)
		return
	}
	if !s.publicLimit.allow(s.clientIP(r)) {
		w.Header().Set("Retry-After", "60")
		webError(w, http.StatusTooManyRequests, "busy", "Too many requests from this network. Try again in a minute.")
		return
	}
	unit := cmp.Or(r.URL.Query().Get("unit"), "people")
	if unit != "people" && unit != "teams" && unit != "institutions" {
		badFilter(w)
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
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age="+strconv.Itoa(int(publicBoardFor.Seconds())))
	_, _ = w.Write(body) //nolint:gosec // JSON that this service made, served as JSON
}

// publicAnswer is the answer for a unit, period and ranking: the one kept,
// if it is recent, or a new one.
func (s *Server) publicAnswer(ctx context.Context, unit, period, by string) ([]byte, error) {
	a := &s.public
	a.mu.Lock()
	defer a.mu.Unlock()
	key := unit + " " + period + " " + by
	now := time.Now()
	if kept, ok := a.kept[key]; ok && now.Sub(kept.at) < publicBoardFor {
		return kept.body, nil
	}
	board, err := s.makePublicBoard(ctx, unit, period, by)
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
	people, totals, err := s.publicPeople(ctx, period)
	if err != nil {
		return nil, err
	}
	out := &publicBoard{Unit: unit, Period: period, By: by, Totals: totals}
	if unit == "people" {
		rankBoard(people, by, func(e *publicContributor) ranked {
			return ranked{e.webContribution, e.Name + "\x00" + e.principal, false, &e.Rank}
		})
		out.Entries = people
		return out, nil
	}
	// As somebody who is not staff and in no team sees them.
	entries, err := s.teamEntries(ctx, "", false, unit == "institutions", period)
	if err != nil {
		return nil, err
	}
	rankBoard(entries, by, func(e *webBoardEntry) ranked {
		return ranked{e.webContribution, e.Title, !e.Visible, &e.Rank}
	})
	groups := make([]publicGroup, 0, len(entries))
	for _, e := range entries {
		g := publicGroup{Rank: e.Rank, Title: e.Title, Teams: e.Teams, lent: e.lent, webContribution: e.webContribution}
		if e.Institution != nil {
			g.Institution = e.Institution.Title
		}
		groups = append(groups, g)
	}
	out.Entries = groups
	return out, nil
}

// publicPeople are the people on the public leaderboard, without ranks, and
// their totals. Staff's choice to take somebody off the board leaves them out
// of both.
func (s *Server) publicPeople(ctx context.Context, period string) ([]publicContributor, publicTotals, error) {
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
		return nil, totals, err
	}
	for p, l := range has {
		if !names[p].Hidden {
			totals.Machines += l.Machines
		}
	}
	var sum store.Contribution
	entries := []publicContributor{}
	for p, c := range sums {
		n := names[p]
		if !c.Any() || n.Hidden {
			continue
		}
		sum.Add(c)
		e := publicContributor{lent: has[p].listed(), webContribution: contribution(c), principal: p}
		if n.Shown && n.Public {
			e.Name = n.Name
		}
		entries = append(entries, e)
	}
	totals.webContribution = contribution(sum)
	return entries, totals, nil
}
