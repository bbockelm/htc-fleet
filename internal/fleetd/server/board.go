package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// webContributor is one person on the leaderboard.
type webContributor struct {
	Rank *int `json:"rank"` // nil if staff hid them
	You  bool `json:"you"`
	// Name is the one they chose to show, if they did.
	Name string `json:"name,omitempty"`
	// Person is who it is, for staff.
	Person *webPerson `json:"person,omitempty"`
	// Hidden says that staff took them off the board: only staff and they
	// themselves see them.
	Hidden bool `json:"hidden,omitempty"`
	lent
	webContribution

	principal string
}

// webBoardSelf is how the person who reads the leaderboard appears on it.
type webBoardSelf struct {
	Shown    bool   `json:"shown"`
	Name     string `json:"name"`   // what they chose, or else their own
	Public   bool   `json:"public"` // chosen for the public leaderboard, which shows no person
	Hidden   bool   `json:"hidden"`
	Machines int    `json:"machines"` // that they have in the fleet
}

// webBoard ranks people by what their machines did in the period. Others see
// the name that somebody chose to show, and nothing else of who they are.
func (s *Server) webBoard(w http.ResponseWriter, r *http.Request, q *request) {
	ctx := r.Context()
	by, period, ok := readBoard(w, r)
	if !ok {
		return
	}
	sums, err := s.ownerSums(ctx, period)
	var names map[string]store.BoardName
	var has map[string]*lent
	var who people
	if err == nil {
		names, err = s.store.BoardNames(ctx)
	}
	if err == nil {
		has, err = s.lentBy(ctx, func(m store.Lender) string { return m.Owner })
	}
	if err == nil && q.staff {
		all := make([]string, 0, len(sums))
		for p := range sums {
			all = append(all, p)
		}
		who, err = s.people(ctx, all...)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	me := q.session.Principal
	entries := []webContributor{}
	for p, sum := range sums {
		n, you := names[p], p == me
		if !sum.Any() || n.Hidden && !q.staff && !you {
			continue
		}
		e := webContributor{You: you, Hidden: n.Hidden, lent: has[p].listed(), webContribution: contribution(sum), principal: p}
		if n.Shown {
			e.Name = n.Name
		}
		if q.staff {
			person := who.show(q, p, "")
			e.Person = &person
		}
		entries = append(entries, e)
	}
	rankBoard(entries, by, func(e *webContributor) ranked {
		return ranked{e.webContribution, e.Name + "\x00" + e.principal, e.Hidden, &e.Rank}
	})
	mine := names[me]
	self := webBoardSelf{Shown: mine.Shown, Name: cmp.Or(mine.Name, boardNameOf(q.session.Name)), Public: mine.Public, Hidden: mine.Hidden,
		Machines: has[me].listed().Machines}
	writeJSON(w, http.StatusOK, map[string]any{"period": period, "by": by, "entries": entries, "you": self})
}

// ownerSums adds up what each person's machines did in a period.
func (s *Server) ownerSums(ctx context.Context, period string) (map[string]store.Contribution, error) {
	if boardPeriods[period] == 0 {
		return s.store.OwnerSums(ctx)
	}
	now := time.Now()
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return nil, err
	}
	did, err := s.store.HostSums(ctx, nil, boardFrom(period, now), now)
	if err != nil {
		return nil, err
	}
	out := map[string]store.Contribution{}
	for _, h := range hosts {
		t := did[h.ID]
		if t == nil || h.Owner == "" {
			continue
		}
		sum := out[h.Owner]
		sum.Add(store.Contribution{WorkingSeconds: t.States[api.ActivityWorking].Seconds(), ReadySeconds: t.States[api.ActivityReady].Seconds(),
			CPUCoreSeconds: float64(t.CPUCoreSeconds), GPUSeconds: float64(t.GPUSeconds), JobsDone: float64(t.JobsDone)})
		out[h.Owner] = sum
	}
	return out, nil
}

// boardNameOf cuts a person's name to what the leaderboard takes.
func boardNameOf(name string) string {
	name = strings.TrimSpace(cleanText(name, 4*store.MaxBoardName))
	if r := []rune(name); len(r) > store.MaxBoardName {
		name = strings.TrimSpace(string(r[:store.MaxBoardName]))
	}
	return name
}

// webSetBoardName sets how the person appears on the leaderboard.
func (s *Server) webSetBoardName(w http.ResponseWriter, r *http.Request, q *request) {
	var ask struct {
		Shown  bool   `json:"shown"`
		Name   string `json:"name"`
		Public bool   `json:"public"` // only with shown
	}
	if !readJSON(w, r, 4096, &ask) {
		return
	}
	ask.Name = strings.TrimSpace(ask.Name)
	if !store.BoardNameOK(ask.Name) && (ask.Shown || ask.Name != "") {
		webError(w, http.StatusUnprocessableEntity, "bad_name", fmt.Sprintf(
			"The name must have 1 to %d characters, at least one a letter or a digit, and no line breaks, control characters or blank characters.", store.MaxBoardName))
		return
	}
	err := s.store.SetBoardName(r.Context(), q.actor(), ask.Name, ask.Shown, ask.Public)
	switch {
	case errors.Is(err, store.ErrPublicUnshown):
		webError(w, http.StatusUnprocessableEntity, "not_shown", "The public leaderboard shows your name only if the leaderboard shows it.")
	case err != nil:
		s.webFail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, map[string]any{})
	}
}

// webHideOnBoard takes a person off the leaderboard, or puts them back.
func (s *Server) webHideOnBoard(w http.ResponseWriter, r *http.Request, q *request) {
	var ask struct {
		Person string `json:"person"`
		Hidden bool   `json:"hidden"`
	}
	if !readJSON(w, r, 4096, &ask) {
		return
	}
	err := s.store.HideOnBoard(r.Context(), q.actor(), ask.Person, ask.Hidden)
	switch {
	case errors.Is(err, store.ErrNotFound):
		webError(w, http.StatusNotFound, "not_found", "There is no such person.")
	case err != nil:
		s.webFail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, map[string]any{})
	}
}
