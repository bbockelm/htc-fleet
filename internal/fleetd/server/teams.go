package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bbockelm/htc-fleet/internal/fleetd/notify"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// Teams and institutions. Anybody signed in sees a visible team: its title,
// institution, machines and totals. Who is in a team only its members and
// staff see.

const (
	// teamWait is how long an owner waits between choices of a machine's
	// team. Staff do not.
	teamWait = 7 * 24 * time.Hour
	// maxAdmins bounds the people and the groups of an institution.
	maxAdmins = 50
	// maxAdminGroup is the longest name of an admin group: no group that a
	// sign-in cut short is as short.
	maxAdminGroup = maxField - utf8.UTFMax
)

type webRef struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type webTeam struct {
	ID          string  `json:"id"`
	Title       string  `json:"title"`
	Visible     bool    `json:"visible"`
	Institution *webRef `json:"institution"`
	Machines    int     `json:"machines"`
	// Member and Lead are about the person asking; Asked says that they
	// asked to join.
	Member bool `json:"member"`
	Lead   bool `json:"lead"`
	Asked  bool `json:"asked"`
}

type webTeamMember struct {
	ID       int64     `json:"id"`
	Person   webPerson `json:"person"`
	Lead     bool      `json:"lead"`
	Since    time.Time `json:"since"`
	Machines int       `json:"machines"`
}

type webTeamRequest struct {
	ID      int64     `json:"id"`
	Person  webPerson `json:"person"`
	Note    string    `json:"note"`
	AskedAt time.Time `json:"asked_at"`
}

type webInstitutionAsk struct {
	Team        webRef `json:"team"`
	TeamVisible bool   `json:"team_visible"`
	Institution webRef `json:"institution"`
	// AskedBy is told only to staff and the team's members.
	AskedBy *webPerson `json:"asked_by,omitempty"`
	Note    string     `json:"note"`
	AskedAt time.Time  `json:"asked_at"`
}

// readTitle reads the title of a team or an institution, or refuses it.
func readTitle(w http.ResponseWriter, title string) (string, bool) {
	title = strings.TrimSpace(title)
	if !store.TitleOK(title) {
		webError(w, http.StatusUnprocessableEntity, "bad_title",
			"The name must have 1 to 80 characters, at least one a letter or a digit, and no line breaks, control characters or blank characters.")
		return "", false
	}
	return title, true
}

func personRef(p webPerson) *webPerson { return &p }

func lastLead(w http.ResponseWriter) {
	webError(w, http.StatusConflict, "last_lead", "You are the team's only lead. Make someone else a lead first.")
}

func askLimit(w http.ResponseWriter) {
	webError(w, http.StatusTooManyRequests, "too_many_asks", "You have asked too often today. Try again tomorrow.")
}

func noTeam(w http.ResponseWriter) {
	webError(w, http.StatusNotFound, "not_found", "There is no such team, or it is not visible yet.")
}

// institutionsByID returns the institutions, by id.
func (s *Server) institutionsByID(ctx context.Context) (map[string]*store.Institution, error) {
	list, err := s.store.Institutions(ctx)
	out := map[string]*store.Institution{}
	for _, x := range list {
		out[x.ID] = x
	}
	return out, err
}

func refOf(insts map[string]*store.Institution, id string) *webRef {
	if x := insts[id]; x != nil {
		return &webRef{x.ID, x.Title}
	}
	return nil
}

// teamView is a team and what the person asking is in it.
type teamView struct {
	team         *store.Team
	member, lead bool
}

// loadTeam reads the team that {team} names, if q may see it: if it is
// visible, or q is in it, asked to join it, or is staff.
func (s *Server) loadTeam(w http.ResponseWriter, r *http.Request, q *request) (*teamView, bool) {
	t, err := s.store.Team(r.Context(), r.PathValue("team"))
	if errors.Is(err, store.ErrNotFound) {
		noTeam(w)
		return nil, false
	}
	var mine map[string]bool
	if err == nil {
		mine, err = s.store.Memberships(r.Context(), q.session.Principal)
	}
	if err != nil {
		s.webFail(w, r, err)
		return nil, false
	}
	lead, member := mine[t.ID]
	if !t.Visible && !member && !q.staff {
		// Who asked to join before staff hid it still sees it, to withdraw.
		reqs, err := s.store.RequestsOf(r.Context(), q.session.Principal)
		if err != nil {
			s.webFail(w, r, err)
			return nil, false
		}
		if !asked(reqs, t.ID) {
			noTeam(w)
			return nil, false
		}
	}
	return &teamView{team: t, member: member, lead: lead}, true
}

// leadsOnly refuses q unless they lead the team or are staff.
func (s *Server) leadsOnly(w http.ResponseWriter, r *http.Request, q *request, v *teamView) bool {
	if v.lead || q.staff {
		return true
	}
	s.refused(r, q.actor(), store.AccessRefused, "", "lead_only", "Only the team's leads and staff can do this.")
	webError(w, http.StatusForbidden, "lead_only", "Only the team's leads and staff can do this.")
	return false
}

func asked(list []*store.TeamRequest, teamID string) bool {
	return slices.ContainsFunc(list, func(a *store.TeamRequest) bool { return a.TeamID == teamID })
}

func (s *Server) webTeams(w http.ResponseWriter, r *http.Request, q *request) {
	ctx := r.Context()
	teams, err := s.store.Teams(ctx)
	var mine map[string]bool
	var reqs []*store.TeamRequest
	var insts map[string]*store.Institution
	if err == nil {
		mine, err = s.store.Memberships(ctx, q.session.Principal)
	}
	if err == nil {
		reqs, err = s.store.RequestsOf(ctx, q.session.Principal)
	}
	if err == nil {
		insts, err = s.institutionsByID(ctx)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	out := []webTeam{}
	for _, t := range teams {
		lead, member := mine[t.ID]
		if !t.Visible && !member && !q.staff && !asked(reqs, t.ID) {
			continue
		}
		out = append(out, webTeam{ID: t.ID, Title: t.Title, Visible: t.Visible, Institution: refOf(insts, t.InstitutionID), Machines: t.Machines,
			Member: member, Lead: lead, Asked: asked(reqs, t.ID)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"teams": out})
}

// webCreateTeam makes a team. Staff may make it visible and put it into an
// institution too.
func (s *Server) webCreateTeam(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Title       string `json:"title"`
		Institution string `json:"institution"`
		Visible     bool   `json:"visible"`
	}
	if !webRead(w, r, &in) {
		return
	}
	title, ok := readTitle(w, in.Title)
	if !ok {
		return
	}
	if in.Institution != "" && !q.staff {
		s.refused(r, q.actor(), store.AccessRefused, "", "staff_only", "Only staff can put a team into an institution.")
		webError(w, http.StatusForbidden, "staff_only", "Only staff can put a team into an institution.")
		return
	}
	if in.Visible && !q.staff {
		s.refused(r, q.actor(), store.AccessRefused, "", "staff_only", "Only staff can make a team visible.")
		webError(w, http.StatusForbidden, "staff_only", "Only staff can make a team visible.")
		return
	}
	var t *store.Team
	err := s.store.InTx(r.Context(), func(ctx context.Context) error {
		var err error
		if t, err = s.store.CreateTeam(ctx, q.actor(), title); err != nil {
			return err
		}
		if in.Visible {
			if err := s.store.SetTeamVisible(ctx, q.actor(), t.ID, true); err != nil {
				return err
			}
		}
		if in.Institution == "" {
			return nil
		}
		return s.store.PlaceTeamInInstitution(ctx, q.actor(), t.ID, in.Institution)
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		webError(w, http.StatusNotFound, "not_found", "There is no such institution.")
		return
	case errors.Is(err, store.ErrNameTaken):
		webError(w, http.StatusConflict, "title_taken", "A visible team, or another of your teams, has a name that looks the same.")
		return
	case errors.Is(err, store.ErrTooMany):
		webError(w, http.StatusConflict, "too_many", "You have created teams that staff have yet to make visible. Wait until they do.")
		return
	case err != nil:
		s.webFail(w, r, err)
		return
	}
	s.log.Info("a team was created", "team", t.ID, "by", q.session.Principal)
	if !q.staff {
		s.notify.Notify(notify.Notice{Kind: notify.TeamWaiting, Name: t.Title, Link: s.page("/teams/" + t.ID),
			Detail: "created by " + display(q.session.Name, q.session.Principal)})
	}
	out := webTeam{ID: t.ID, Title: t.Title, Visible: in.Visible, Member: true, Lead: true}
	if in.Institution != "" {
		insts, err := s.institutionsByID(r.Context())
		if err != nil {
			s.webFail(w, r, err)
			return
		}
		out.Institution = refOf(insts, in.Institution)
	}
	writeJSON(w, http.StatusOK, map[string]any{"team": out})
}

func (s *Server) webTeam(w http.ResponseWriter, r *http.Request, q *request) {
	ctx := r.Context()
	v, ok := s.loadTeam(w, r, q)
	if !ok {
		return
	}
	insts, err := s.institutionsByID(ctx)
	var reqs []*store.TeamRequest
	if err == nil {
		reqs, err = s.store.RequestsOf(ctx, q.session.Principal)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	t := v.team
	out := map[string]any{"team": webTeam{ID: t.ID, Title: t.Title, Visible: t.Visible, Institution: refOf(insts, t.InstitutionID),
		Machines: t.Machines, Member: v.member, Lead: v.lead, Asked: asked(reqs, t.ID)}}
	if v.member || q.staff {
		if err := s.teamInside(ctx, q, v, insts, out); err != nil {
			s.webFail(w, r, err)
			return
		}
	}
	if q.staff && !t.Visible {
		// What would keep staff from making it visible.
		same, err := s.store.TitleLookalikes(ctx, t.ID, t.Title)
		if err != nil {
			s.webFail(w, r, err)
			return
		}
		refs := []webRef{}
		for _, x := range same {
			refs = append(refs, webRef{x.ID, x.Title})
		}
		out["lookalikes"] = refs
	}
	writeJSON(w, http.StatusOK, out)
}

// teamInside adds what only a team's members and staff see: its members,
// and, for its leads and staff, who asks to join and the institution it
// asked to join.
func (s *Server) teamInside(ctx context.Context, q *request, v *teamView, insts map[string]*store.Institution, out map[string]any) error {
	t := v.team
	members, err := s.store.TeamMembers(ctx, t.ID)
	if err != nil {
		return err
	}
	principals := []string{}
	for _, m := range members {
		principals = append(principals, m.Principal)
	}
	leads := v.lead || q.staff
	var reqs []*store.TeamRequest
	var ask *store.InstitutionRequest
	if leads {
		if reqs, err = s.store.TeamRequests(ctx, t.ID); err != nil {
			return err
		}
		for _, x := range reqs {
			principals = append(principals, x.Principal)
		}
		if ask, err = s.store.TeamInstitutionRequest(ctx, t.ID); errors.Is(err, store.ErrNotFound) {
			ask = nil
		} else if err != nil {
			return err
		}
	}
	who, err := s.people(ctx, principals...)
	if err != nil {
		return err
	}
	list := []webTeamMember{}
	for _, m := range members {
		list = append(list, webTeamMember{ID: m.ID, Person: who.show(q, m.Principal, ""), Lead: m.Lead, Since: m.Since, Machines: m.Machines})
	}
	out["members"] = list
	if !leads {
		return nil
	}
	rl := []webTeamRequest{}
	for _, x := range reqs {
		rl = append(rl, webTeamRequest{ID: x.ID, Person: who.show(q, x.Principal, ""), Note: x.Note, AskedAt: x.AskedAt})
	}
	out["requests"] = rl
	if ask != nil {
		if inst := refOf(insts, ask.InstitutionID); inst != nil {
			out["institution_request"] = webInstitutionAsk{Team: webRef{t.ID, t.Title}, TeamVisible: t.Visible, Institution: *inst,
				AskedBy: personRef(who.show(q, ask.AskedBy.Principal, ask.AskedBy.Name)), Note: ask.Note, AskedAt: ask.AskedAt}
		}
	}
	return nil
}

func (s *Server) webAskTeam(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Note     string `json:"note"`
		Withdraw bool   `json:"withdraw"`
	}
	if !webRead(w, r, &in) {
		return
	}
	if in.Withdraw {
		// Whatever has become of the team: one's own request is one's own.
		err := s.store.WithdrawRequest(r.Context(), q.actor(), r.PathValue("team"))
		if errors.Is(err, store.ErrNotFound) {
			webError(w, http.StatusNotFound, "not_found", "You have not asked to join that team.")
			return
		}
		if err != nil {
			s.webFail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, struct{}{})
		return
	}
	v, ok := s.loadTeam(w, r, q)
	if !ok {
		return
	}
	err := s.store.AskToJoin(r.Context(), q.actor(), v.team.ID, cleanText(in.Note, maxField))
	switch {
	case errors.Is(err, store.ErrMember):
		webError(w, http.StatusConflict, "member", "You are in this team already.")
	case errors.Is(err, store.ErrAskLimit):
		askLimit(w)
	case err != nil:
		s.webFail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, struct{}{})
	}
}

func (s *Server) webDecideTeam(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Request int64 `json:"request"`
		Accept  bool  `json:"accept"`
	}
	if !webRead(w, r, &in) {
		return
	}
	v, ok := s.loadTeam(w, r, q)
	if !ok || !s.leadsOnly(w, r, q, v) {
		return
	}
	err := s.store.DecideTeamRequest(r.Context(), q.actor(), v.team.ID, in.Request, in.Accept)
	if errors.Is(err, store.ErrNotFound) {
		webError(w, http.StatusNotFound, "not_found", "That request is gone. Reload the page.")
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) webLeaveTeam(w http.ResponseWriter, r *http.Request, q *request) {
	if !webRead(w, r, &struct{}{}) {
		return
	}
	v, ok := s.loadTeam(w, r, q)
	if !ok {
		return
	}
	err := s.store.LeaveTeam(r.Context(), q.actor(), v.team.ID)
	if errors.Is(err, store.ErrNotMember) {
		webError(w, http.StatusConflict, "not_member", "You are not in this team.")
		return
	}
	if errors.Is(err, store.ErrLastLead) {
		lastLead(w)
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) webRemoveTeamMember(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Member int64 `json:"member"`
	}
	if !webRead(w, r, &in) {
		return
	}
	v, ok := s.loadTeam(w, r, q)
	if !ok || !s.leadsOnly(w, r, q, v) {
		return
	}
	err := s.store.RemoveTeamMember(r.Context(), q.actor(), v.team.ID, in.Member)
	if errors.Is(err, store.ErrNotFound) {
		webError(w, http.StatusNotFound, "not_found", "That person is not in the team. Reload the page.")
		return
	}
	if errors.Is(err, store.ErrLastLead) {
		webError(w, http.StatusConflict, "last_lead", "That is the team's only lead. Make someone else a lead first.")
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) webTeamLead(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Member int64 `json:"member"`
		Lead   bool  `json:"lead"`
	}
	if !webRead(w, r, &in) {
		return
	}
	v, ok := s.loadTeam(w, r, q)
	if !ok || !s.leadsOnly(w, r, q, v) {
		return
	}
	err := s.store.SetTeamLead(r.Context(), q.actor(), v.team.ID, in.Member, in.Lead)
	if errors.Is(err, store.ErrNotFound) {
		webError(w, http.StatusNotFound, "not_found", "That person is not in the team. Reload the page.")
		return
	}
	if errors.Is(err, store.ErrLastLead) {
		webError(w, http.StatusConflict, "last_lead", "That is the team's only lead. Make someone else a lead first.")
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) webTeamVisible(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Visible bool `json:"visible"`
	}
	if !webRead(w, r, &in) {
		return
	}
	err := s.store.SetTeamVisible(r.Context(), q.actor(), r.PathValue("team"), in.Visible)
	if errors.Is(err, store.ErrNotFound) {
		noTeam(w)
		return
	}
	if errors.Is(err, store.ErrNameTaken) {
		webError(w, http.StatusConflict, "title_taken", "Another team has a name that looks the same. Rename one of them first.")
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// webRenameTeam is for staff.
func (s *Server) webRenameTeam(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Title string `json:"title"`
	}
	if !webRead(w, r, &in) {
		return
	}
	title, ok := readTitle(w, in.Title)
	if !ok {
		return
	}
	err := s.store.RenameTeam(r.Context(), q.actor(), r.PathValue("team"), title)
	switch {
	case errors.Is(err, store.ErrNotFound):
		noTeam(w)
	case errors.Is(err, store.ErrNameTaken):
		webError(w, http.StatusConflict, "title_taken", "Another team has a name that looks the same.")
	case err != nil:
		s.webFail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, struct{}{})
	}
}

// webDeleteTeam is for staff.
func (s *Server) webDeleteTeam(w http.ResponseWriter, r *http.Request, q *request) {
	if !webRead(w, r, &struct{}{}) {
		return
	}
	err := s.store.DeleteTeam(r.Context(), q.actor(), r.PathValue("team"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		noTeam(w)
	case err != nil:
		s.webFail(w, r, err)
	default:
		s.log.Info("a team was deleted", "team", r.PathValue("team"), "by", q.session.Principal)
		writeJSON(w, http.StatusOK, struct{}{})
	}
}

// webTeamInstitution asks for the team to join an institution, takes back
// its request, or takes it out of the one it is in.
func (s *Server) webTeamInstitution(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Institution string `json:"institution"`
		Note        string `json:"note"`
		Withdraw    bool   `json:"withdraw"`
	}
	if !webRead(w, r, &in) {
		return
	}
	v, ok := s.loadTeam(w, r, q)
	if !ok || !s.leadsOnly(w, r, q, v) {
		return
	}
	var err error
	switch {
	case in.Withdraw:
		if err = s.store.WithdrawInstitutionRequest(r.Context(), q.actor(), v.team.ID); errors.Is(err, store.ErrNotFound) {
			webError(w, http.StatusNotFound, "not_found", "The team has not asked to join an institution.")
			return
		}
	case in.Institution == "":
		if err = s.store.LeaveInstitution(r.Context(), q.actor(), v.team.ID, v.team.InstitutionID); errors.Is(err, store.ErrNotFound) {
			webError(w, http.StatusConflict, "no_institution", "The team is in no institution.")
			return
		}
	default:
		err = s.store.AskInstitution(r.Context(), q.actor(), v.team.ID, in.Institution, cleanText(in.Note, maxField))
		switch {
		case errors.Is(err, store.ErrInstituted):
			webError(w, http.StatusConflict, "in_institution", "The team is in an institution. Leave it first.")
			return
		case errors.Is(err, store.ErrNotFound):
			webError(w, http.StatusNotFound, "not_found", "There is no such institution.")
			return
		case errors.Is(err, store.ErrAskLimit):
			askLimit(w)
			return
		}
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// webPlaceTeam is for staff: it puts the team into an institution at once,
// out of any other it is in.
func (s *Server) webPlaceTeam(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Institution string `json:"institution"`
	}
	if !webRead(w, r, &in) {
		return
	}
	if in.Institution == "" {
		webError(w, http.StatusUnprocessableEntity, "no_institution", "Choose an institution.")
		return
	}
	v, ok := s.loadTeam(w, r, q)
	if !ok {
		return
	}
	err := s.store.PlaceTeamInInstitution(r.Context(), q.actor(), v.team.ID, in.Institution)
	switch {
	case errors.Is(err, store.ErrNotFound):
		webError(w, http.StatusNotFound, "not_found", "There is no such institution.")
	case err != nil:
		s.webFail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, struct{}{})
	}
}

// webMachineTeamInfo is the team a machine counts toward, and the teams its
// owner may choose among.
type webMachineTeamInfo struct {
	Team *webRef `json:"team"`
	// Since is when it began to count toward Team, or toward none.
	Since *time.Time `json:"since"`
	// NextChange is when the owner may choose again; nil if now.
	NextChange *time.Time `json:"next_change"`
	Choices    []webTeam  `json:"choices"`
}

func (s *Server) webMachineTeamInfo(w http.ResponseWriter, r *http.Request, q *request) {
	ctx := r.Context()
	m, err := s.store.MachineTeam(ctx, q.host.ID)
	var mine map[string]bool
	var teams []*store.Team
	if err == nil {
		mine, err = s.store.Memberships(ctx, q.host.Owner)
	}
	if err == nil {
		teams, err = s.store.Teams(ctx)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	out := webMachineTeamInfo{Since: timeOrNil(m.Since), Choices: []webTeam{}}
	if next := m.ChangedAt.Add(teamWait); !m.ChangedAt.IsZero() && time.Now().Before(next) {
		out.NextChange = &next
	}
	for _, t := range teams {
		lead, member := mine[t.ID]
		if !member {
			continue
		}
		// The owner's own teams; staff are told the owner's role, not theirs.
		out.Choices = append(out.Choices, webTeam{ID: t.ID, Title: t.Title, Visible: t.Visible, Machines: t.Machines, Member: true, Lead: lead})
		if t.ID == m.TeamID {
			out.Team = &webRef{t.ID, t.Title}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// webMachineTeam chooses the team that a machine counts toward. Its owner
// must be in the team, whoever chooses.
func (s *Server) webMachineTeam(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Team string `json:"team"`
	}
	if !webRead(w, r, &in) {
		return
	}
	err := s.store.SetMachineTeam(r.Context(), q.actor(), q.host.ID, in.Team, teamWait, q.staff)
	var soon *store.TooSoonError
	switch {
	case errors.As(err, &soon):
		webError(w, http.StatusConflict, "too_soon", "A machine's team can change once every 7 days. This one can change again after "+
			soon.Until.UTC().Format("2 Jan 2006 15:04 UTC")+".")
	case errors.Is(err, store.ErrSponsored):
		webError(w, http.StatusConflict, "sponsored", "A team or institution approved this machine, so only staff can move it out. "+
			"Unenroll it to have it approved again.")
	case errors.Is(err, store.ErrNotMember):
		// The same for a team that is not there, or that is hidden.
		webError(w, http.StatusConflict, "not_member", "The machine's owner is not in that team.")
	case errors.Is(err, store.ErrState):
		webError(w, http.StatusConflict, "state", "Only a machine that has joined, and is not revoked, counts toward a team.")
	case err != nil:
		s.webFail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, struct{}{})
	}
}

// Institutions.

type webInstitution struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Teams int    `json:"teams"` // visible ones
	Admin bool   `json:"admin"`
}

type webAdmins struct {
	People []webPerson `json:"people"`
	Groups []string    `json:"groups"`
}

// isAdmin reports whether q is an admin of the institution, by name or by
// a group they signed in with.
func (s *Server) isAdmin(ctx context.Context, q *request, x *store.Institution) (bool, error) {
	if x.IsAdmin(q.session.Principal, nil) {
		return true, nil
	}
	if len(x.Groups) == 0 {
		return false, nil
	}
	sent, err := s.store.SessionSent(ctx, q.sessionID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// A group cut short at sign-in is not the group it was.
	whole := slices.DeleteFunc(slices.Clone(sent.Groups), cut)
	return x.IsAdmin(q.session.Principal, whole), nil
}

func (s *Server) webInstitutions(w http.ResponseWriter, r *http.Request, q *request) {
	ctx := r.Context()
	list, err := s.store.Institutions(ctx)
	var teams []*store.Team
	if err == nil {
		teams, err = s.store.Teams(ctx)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	out := []webInstitution{}
	for _, x := range list {
		admin, err := s.isAdmin(ctx, q, x)
		if err != nil {
			s.webFail(w, r, err)
			return
		}
		n := 0
		for _, t := range teams {
			if t.Visible && t.InstitutionID == x.ID {
				n++
			}
		}
		out = append(out, webInstitution{ID: x.ID, Title: x.Title, Teams: n, Admin: admin})
	}
	writeJSON(w, http.StatusOK, map[string]any{"institutions": out})
}

// readAdmins checks the admins of an institution.
func readAdmins(w http.ResponseWriter, people, groups []string) ([]string, bool) {
	if len(people) > maxAdmins || len(groups) > maxAdmins {
		webError(w, http.StatusUnprocessableEntity, "too_many", "An institution has at most 50 admin people and 50 admin groups.")
		return nil, false
	}
	gs := []string{}
	for _, g := range groups {
		// Groups are kept from a sign-in up to maxField bytes, and a longer
		// one cut; an admin group must be one that is kept whole.
		if g = strings.TrimSpace(g); g == "" || len(g) > maxAdminGroup || g != cleanText(g, maxField) {
			webError(w, http.StatusUnprocessableEntity, "bad_group", "A group's name must have 1 to 196 bytes, with no control characters.")
			return nil, false
		}
		gs = append(gs, g)
	}
	return gs, true
}

func (s *Server) webCreateInstitution(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Title  string   `json:"title"`
		People []string `json:"people"`
		Groups []string `json:"groups"`
	}
	if !webRead(w, r, &in) {
		return
	}
	title, ok := readTitle(w, in.Title)
	if !ok {
		return
	}
	groups, ok := readAdmins(w, in.People, in.Groups)
	if !ok {
		return
	}
	x, err := s.store.CreateInstitution(r.Context(), q.actor(), title, in.People, groups)
	switch {
	case errors.Is(err, store.ErrNameTaken):
		webError(w, http.StatusConflict, "title_taken", "Another institution has a name that looks the same.")
	case errors.Is(err, store.ErrNotFound):
		webError(w, http.StatusNotFound, "not_found", "One of the people has never signed in. They must sign in once first.")
	case err != nil:
		s.webFail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"institution": webRef{x.ID, x.Title}})
	}
}

func (s *Server) webInstitutionAdmins(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		People []string `json:"people"`
		Groups []string `json:"groups"`
	}
	if !webRead(w, r, &in) {
		return
	}
	groups, ok := readAdmins(w, in.People, in.Groups)
	if !ok {
		return
	}
	err := s.store.SetInstitutionAdmins(r.Context(), q.actor(), r.PathValue("inst"), in.People, groups)
	if errors.Is(err, store.ErrNotFound) {
		webError(w, http.StatusNotFound, "not_found", "There is no such institution, or one of the people has never signed in.")
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// loadInstitution reads the institution that {inst} names, and whether q is
// one of its admins.
func (s *Server) loadInstitution(w http.ResponseWriter, r *http.Request, q *request) (*store.Institution, bool, bool) {
	x, err := s.store.Institution(r.Context(), r.PathValue("inst"))
	if errors.Is(err, store.ErrNotFound) {
		webError(w, http.StatusNotFound, "not_found", "There is no such institution.")
		return nil, false, false
	}
	var admin bool
	if err == nil {
		admin, err = s.isAdmin(r.Context(), q, x)
	}
	if err != nil {
		s.webFail(w, r, err)
		return nil, false, false
	}
	return x, admin, true
}

// adminsOnly refuses q unless they are an admin of the institution or staff.
func (s *Server) adminsOnly(w http.ResponseWriter, r *http.Request, q *request, admin bool) bool {
	if admin || q.staff {
		return true
	}
	s.refused(r, q.actor(), store.AccessRefused, "", "admin_only", "Only the institution's admins and staff can do this.")
	webError(w, http.StatusForbidden, "admin_only", "Only the institution's admins and staff can do this.")
	return false
}

func (s *Server) webInstitution(w http.ResponseWriter, r *http.Request, q *request) {
	ctx := r.Context()
	x, admin, ok := s.loadInstitution(w, r, q)
	if !ok {
		return
	}
	teams, err := s.store.Teams(ctx)
	var mine map[string]bool
	if err == nil {
		mine, err = s.store.Memberships(ctx, q.session.Principal)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	manage := admin || q.staff
	list := []webTeam{}
	byID := map[string]*store.Team{}
	shown := 0
	for _, t := range teams {
		byID[t.ID] = t
		// Its admins and staff see the teams in it that are not visible
		// yet, to take them out.
		if t.InstitutionID == x.ID && (t.Visible || manage) {
			lead, member := mine[t.ID]
			list = append(list, webTeam{ID: t.ID, Title: t.Title, Visible: t.Visible, Institution: &webRef{x.ID, x.Title}, Machines: t.Machines,
				Member: member, Lead: lead})
			if t.Visible {
				shown++
			}
		}
	}
	out := map[string]any{"institution": webInstitution{ID: x.ID, Title: x.Title, Teams: shown, Admin: admin}, "teams": list}
	if manage {
		reqs, err := s.store.InstitutionRequests(ctx, x.ID)
		principals := slices.Clone(x.People)
		for _, a := range reqs {
			if _, member := mine[a.TeamID]; member || q.staff {
				principals = append(principals, a.AskedBy.Principal)
			}
		}
		var who people
		if err == nil {
			who, err = s.people(ctx, principals...)
		}
		if err != nil {
			s.webFail(w, r, err)
			return
		}
		asks := []webInstitutionAsk{}
		for _, a := range reqs {
			if t := byID[a.TeamID]; t != nil {
				ask := webInstitutionAsk{Team: webRef{t.ID, t.Title}, TeamVisible: t.Visible, Institution: webRef{x.ID, x.Title},
					Note: a.Note, AskedAt: a.AskedAt}
				// Who asked is in the team, which only its members and
				// staff may know.
				if _, member := mine[t.ID]; member || q.staff {
					ask.AskedBy = personRef(who.show(q, a.AskedBy.Principal, a.AskedBy.Name))
				}
				asks = append(asks, ask)
			}
		}
		admins := webAdmins{People: []webPerson{}, Groups: x.Groups}
		for _, p := range x.People {
			admins.People = append(admins.People, who.show(q, p, ""))
		}
		out["requests"], out["admins"] = asks, admins
	}
	writeJSON(w, http.StatusOK, out)
}

// webRenameInstitution is for staff.
func (s *Server) webRenameInstitution(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Title string `json:"title"`
	}
	if !webRead(w, r, &in) {
		return
	}
	title, ok := readTitle(w, in.Title)
	if !ok {
		return
	}
	err := s.store.RenameInstitution(r.Context(), q.actor(), r.PathValue("inst"), title)
	switch {
	case errors.Is(err, store.ErrNotFound):
		webError(w, http.StatusNotFound, "not_found", "There is no such institution.")
	case errors.Is(err, store.ErrNameTaken):
		webError(w, http.StatusConflict, "title_taken", "Another institution has a name that looks the same.")
	case err != nil:
		s.webFail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, struct{}{})
	}
}

// webDeleteInstitution is for staff.
func (s *Server) webDeleteInstitution(w http.ResponseWriter, r *http.Request, q *request) {
	if !webRead(w, r, &struct{}{}) {
		return
	}
	err := s.store.DeleteInstitution(r.Context(), q.actor(), r.PathValue("inst"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		webError(w, http.StatusNotFound, "not_found", "There is no such institution.")
	case err != nil:
		s.webFail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, struct{}{})
	}
}

func (s *Server) webDecideInstitution(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Team   string `json:"team"`
		Accept bool   `json:"accept"`
	}
	if !webRead(w, r, &in) {
		return
	}
	x, admin, ok := s.loadInstitution(w, r, q)
	if !ok || !s.adminsOnly(w, r, q, admin) {
		return
	}
	err := s.store.DecideInstitutionRequest(r.Context(), q.actor(), x.ID, in.Team, in.Accept)
	if errors.Is(err, store.ErrNotFound) {
		webError(w, http.StatusNotFound, "not_found", "That team has not asked to join. Reload the page.")
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

func (s *Server) webRemoveInstitutionTeam(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Team string `json:"team"`
	}
	if !webRead(w, r, &in) {
		return
	}
	x, admin, ok := s.loadInstitution(w, r, q)
	if !ok || !s.adminsOnly(w, r, q, admin) {
		return
	}
	err := s.store.LeaveInstitution(r.Context(), q.actor(), in.Team, x.ID)
	if errors.Is(err, store.ErrNotFound) {
		webError(w, http.StatusNotFound, "not_found", "That team is not in this institution. Reload the page.")
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}
