package server

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// webGrantInfo is a person whom staff let add machines without approval.
type webGrantInfo struct {
	Person    webPerson  `json:"person"`
	By        webPerson  `json:"by"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at"`
	Live      bool       `json:"live"`
}

func (s *Server) webGrants(w http.ResponseWriter, r *http.Request, q *request) {
	grants, err := s.store.Grants(r.Context())
	var who people
	if err == nil {
		principals := []string{}
		for _, g := range grants {
			principals = append(principals, g.Principal, g.By.Principal)
		}
		who, err = s.people(r.Context(), principals...)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	now := time.Now()
	out := []webGrantInfo{}
	for _, g := range grants {
		out = append(out, webGrantInfo{Person: who.show(q, g.Principal, ""), By: who.show(q, g.By.Principal, g.By.Name),
			CreatedAt: g.CreatedAt, ExpiresAt: timeOrNil(g.ExpiresAt), Live: g.Live(now)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"grants": out})
}

// maxGrant is the latest that a grant may end.
const maxGrant = 5 * 365 * 24 * time.Hour

func (s *Server) webGrant(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Principal string     `json:"principal"`
		Expires   *time.Time `json:"expires"`
	}
	if !webRead(w, r, &in) {
		return
	}
	var until time.Time
	if in.Expires != nil {
		if until = *in.Expires; !until.After(time.Now()) || until.After(time.Now().Add(maxGrant)) {
			webError(w, http.StatusUnprocessableEntity, "bad_expiry", "The end date must be in the future and within five years.")
			return
		}
	}
	err := s.store.GrantEnroll(r.Context(), q.actor(), in.Principal, until)
	if errors.Is(err, store.ErrNotFound) {
		webError(w, http.StatusNotFound, "not_found", "Nobody with that identifier has signed in. They must sign in once first.")
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	s.log.Info("a person may add machines without approval", "who", in.Principal, "by", q.session.Principal)
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) webWithdrawGrant(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Principal string `json:"principal"`
	}
	if !webRead(w, r, &in) {
		return
	}
	err := s.store.WithdrawGrant(r.Context(), q.actor(), in.Principal)
	if errors.Is(err, store.ErrNotFound) {
		webError(w, http.StatusNotFound, "not_found", "That person has no grant. Reload the page.")
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	s.log.Info("a grant was withdrawn", "who", in.Principal, "by", q.session.Principal)
	writeJSON(w, http.StatusOK, struct{}{})
}

// maxFound is how many people a search returns.
const maxFound = 20

// webPeople finds people who signed in, for staff to pick one by.
func (s *Server) webPeople(w http.ResponseWriter, r *http.Request, _ *request) {
	text := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(text) > maxField {
		badFilter(w)
		return
	}
	found, err := s.store.FindPeople(r.Context(), text, maxFound+1)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	type person struct {
		webPerson
		LastAt time.Time `json:"last_at"`
	}
	out := []person{}
	for i, p := range found {
		if i == maxFound {
			break
		}
		out = append(out, person{webPerson{p.Principal, p.Name, p.Email, p.EPPN}, p.LastAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"people": out, "more": len(found) > maxFound})
}
