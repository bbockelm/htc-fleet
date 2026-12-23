package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/internal/fleetd/store"
)

// webSponsor is the team or institution that vouches for a machine.
type webSponsor struct {
	Kind  string `json:"kind"` // "team" or "institution"
	ID    string `json:"id"`
	Title string `json:"title"`
}

// webSponsorOption is a team or institution that a person may ask to approve
// a machine.
type webSponsorOption struct {
	webSponsor
	// Institution is the institution of a team, if it is in one.
	Institution *webRef `json:"institution,omitempty"`
	// Approves says that the person approves for it, so that the machine
	// joins at once.
	Approves bool `json:"approves"`
}

// signInGroups are the groups that q signed in with, whole. A group cut
// short at sign-in is not the group it was.
func (s *Server) signInGroups(ctx context.Context, q *request) ([]string, error) {
	sent, err := s.store.SessionSent(ctx, q.sessionID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(sent.Groups), cut), nil
}

// approverScopes are the teams and institutions for which q approves
// machines now.
func (s *Server) approverScopes(ctx context.Context, q *request) ([]store.Sponsor, error) {
	groups, err := s.signInGroups(ctx, q)
	if err != nil {
		return nil, err
	}
	return s.store.ApproverScopes(ctx, q.session.Principal, groups)
}

// scopeTitles names every team and institution, and says which institution
// each team is in.
type scopeTitles struct {
	teams, insts map[string]string
	instOf       map[string]string
}

func (s *Server) scopeTitles(ctx context.Context) (*scopeTitles, error) {
	teams, err := s.store.Teams(ctx)
	if err != nil {
		return nil, err
	}
	insts, err := s.store.Institutions(ctx)
	if err != nil {
		return nil, err
	}
	out := &scopeTitles{teams: map[string]string{}, insts: map[string]string{}, instOf: map[string]string{}}
	for _, t := range teams {
		out.teams[t.ID], out.instOf[t.ID] = t.Title, t.InstitutionID
	}
	for _, x := range insts {
		out.insts[x.ID] = x.Title
	}
	return out, nil
}

func (t *scopeTitles) institutionOf(teamID string) string { return t.instOf[teamID] }

func (t *scopeTitles) title(sp store.Sponsor) string {
	if sp.Kind == store.SponsorInstitution {
		return t.insts[sp.ID]
	}
	return t.teams[sp.ID]
}

// ref is a sponsor as the pages show it; nil for none.
func (t *scopeTitles) ref(sp store.Sponsor) *webSponsor {
	if sp.IsZero() {
		return nil
	}
	return &webSponsor{Kind: sp.Kind, ID: sp.ID, Title: t.title(sp)}
}

// sponsorOptions are the teams and institutions that q may ask to approve a
// machine of theirs.
func (s *Server) sponsorOptions(ctx context.Context, q *request) ([]webSponsorOption, error) {
	opts, err := s.store.SponsorOptions(ctx, q.session.Principal)
	if err != nil || len(opts) == 0 {
		return []webSponsorOption{}, err
	}
	scopes, err := s.approverScopes(ctx, q)
	if err != nil {
		return nil, err
	}
	titles := map[string]string{}
	instOf := map[string]string{}
	for _, o := range opts {
		titles[o.Kind+"/"+o.ID] = o.Title
		if o.Kind == store.SponsorTeam {
			instOf[o.ID] = o.InstitutionID
		}
	}
	out := make([]webSponsorOption, 0, len(opts))
	for _, o := range opts {
		w := webSponsorOption{webSponsor: webSponsor{Kind: o.Kind, ID: o.ID, Title: o.Title},
			Approves: store.Covers(scopes, o.Sponsor, func(id string) string { return instOf[id] })}
		if o.InstitutionID != "" {
			w.Institution = &webRef{ID: o.InstitutionID, Title: titles[store.SponsorInstitution+"/"+o.InstitutionID]}
		}
		out = append(out, w)
	}
	return out, nil
}

// readSponsor reads a sponsor that a page sent: nil or {"kind", "id"}.
func readSponsor(in *webSponsor) store.Sponsor {
	if in == nil {
		return store.Sponsor{}
	}
	return store.Sponsor{Kind: in.Kind, ID: in.ID}
}

// basisFor says what an approval by q of a machine that sp vouches for
// rests on, or "" if q may not approve it.
func basisFor(q *request, scopes []store.Sponsor, sp store.Sponsor, instOf func(string) string) string {
	switch {
	case q.staff:
		return store.BasisCode
	case store.Covers(scopes, sp, instOf):
		if sp.Kind == store.SponsorInstitution {
			return store.BasisInstitution
		}
		return store.BasisTeam
	}
	return ""
}

// sponsorError answers the errors of asking a team or institution.
func (s *Server) sponsorError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotMember):
		webError(w, http.StatusConflict, "not_member", "You can ask only a team you are in, or the institution of one.")
	case errors.Is(err, store.ErrInvalid):
		webError(w, http.StatusUnprocessableEntity, "invalid", "Choose a team or an institution.")
	case errors.Is(err, store.ErrState):
		webError(w, http.StatusConflict, "state", "The machine no longer waits for approval. Reload the page.")
	default:
		s.webFail(w, r, err)
	}
}

// webAskSponsor asks a team or institution, or staff, to approve a machine
// that waits. Its owner asks; one who approves for what they ask has the
// machine join at once.
func (s *Server) webAskSponsor(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Sponsor *webSponsor `json:"sponsor"`
	}
	if !webRead(w, r, &in) {
		return
	}
	if q.host.Owner != q.session.Principal {
		webError(w, http.StatusForbidden, "owner_only", "Only the machine's owner can ask.")
		return
	}
	if s.lapsed(q.host) {
		webError(w, http.StatusConflict, "lapsed", "The approval period for this machine has expired.")
		return
	}
	ctx := r.Context()
	sp := readSponsor(in.Sponsor)
	if err := s.store.AskSponsor(ctx, q.actor(), q.host.ID, sp); err != nil {
		s.sponsorError(w, r, err)
		return
	}
	scopes, err := s.approverScopes(ctx, q)
	var titles *scopeTitles
	if err == nil {
		titles, err = s.scopeTitles(ctx)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	state := "awaiting"
	if basis := basisFor(&request{session: q.session}, scopes, sp, titles.institutionOf); basis != "" {
		if err := s.store.ApproveHostAs(ctx, q.actor(), q.host.ID, s.cfg.Enrollment.ApprovalLifetime.D(), basis, sp); err != nil {
			s.webFail(w, r, err)
			return
		}
		state = "joined"
		s.hub.changed(q.host.ID)
	} else if sp.IsZero() {
		s.notifyWaiting(q.host)
	}
	writeJSON(w, http.StatusOK, map[string]string{"state": state})
}

// mayUnenroll reports whether q may unenroll a machine: staff, its owner,
// or an approver of a team or institution that vouched for it or holds it.
func (s *Server) mayUnenroll(ctx context.Context, q *request, h *store.Host) (bool, error) {
	if q.staff || h.Owner == q.session.Principal {
		return true, nil
	}
	scopes, err := s.approverScopes(ctx, q)
	if err != nil || len(scopes) == 0 {
		return false, err
	}
	held, err := s.store.MachineSponsors(ctx, h.ID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(held, func(sp store.Sponsor) bool { return slices.Contains(scopes, sp) }), nil
}

// webUnenroll sends an approved machine back to wait for a new approval.
func (s *Server) webUnenroll(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct{}
	if !webRead(w, r, &in) {
		return
	}
	ctx := r.Context()
	h, err := s.store.Host(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		noMachine(w)
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	ok, err := s.mayUnenroll(ctx, q, h)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	if !ok {
		s.refused(r, q.actor(), store.AccessRefused, h.ID, "not_sponsor", "Only staff, the machine's owner, or those who approve for its team or institution can unenroll it.")
		noMachine(w)
		return
	}
	switch err := s.store.Unenroll(ctx, q.actor(), h.ID); {
	case errors.Is(err, store.ErrState):
		webError(w, http.StatusConflict, "state", "Only a machine that has joined can be unenrolled. Reload the page.")
		return
	case err != nil:
		s.webFail(w, r, err)
		return
	}
	s.hub.changed(h.ID) // it stops at once
	s.log.Info("a machine was unenrolled", "host", h.ID, "by", q.session.Principal)
	writeJSON(w, http.StatusOK, struct{}{})
}

// Appointments.

// webAppointment is an admin of an institution, or an approver of a team or
// institution.
type webAppointment struct {
	Role   string     `json:"role"`             // "admin" or "approver"
	Kind   string     `json:"kind"`             // "person" or "group"
	Value  string     `json:"value"`            // empty for a person, to those not staff
	Ref    string     `json:"ref,omitempty"`    // a person, to those not staff
	Person *webPerson `json:"person,omitempty"` // for a person
	By     string     `json:"by,omitempty"`     // who appointed them
	Ends   *time.Time `json:"ends"`             // nil for an admin from before appointments ended
	Live   bool       `json:"live"`
}

type webAppointmentTeam struct {
	ID         string           `json:"id"`
	Title      string           `json:"title"`
	Visible    bool             `json:"visible"`
	Approvers  []webAppointment `json:"approvers"`
	MayAppoint bool             `json:"may_appoint"`
}

type webAppointmentInstitution struct {
	ID         string               `json:"id"`
	Title      string               `json:"title"`
	Admins     []webAppointment     `json:"admins"`
	Approvers  []webAppointment     `json:"approvers"`
	Teams      []webAppointmentTeam `json:"teams"`
	MayAdmins  bool                 `json:"may_admins"`  // staff
	MayAppoint bool                 `json:"may_appoint"` // staff and its admins
}

type webAppointments struct {
	Institutions []webAppointmentInstitution `json:"institutions"`
	// Teams are those in no institution, for staff.
	Teams []webAppointmentTeam `json:"teams"`
	// LatestEnd is the latest end an appointment made now may have.
	LatestEnd time.Time `json:"latest_end"`
}

// adminOf returns the institutions that q is an admin of.
func (s *Server) adminOf(ctx context.Context, q *request, insts []*store.Institution) (map[string]bool, error) {
	groups, err := s.signInGroups(ctx, q)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, x := range insts {
		if x.IsAdmin(q.session.Principal, groups) {
			out[x.ID] = true
		}
	}
	return out, nil
}

// mayAppoint says whether q may appoint ap: staff anything; an admin of an
// institution its approvers and those of its teams.
func (s *Server) mayAppoint(ctx context.Context, q *request, ap store.Appointment) (bool, error) {
	if q.staff {
		return true, nil
	}
	if ap.Role != store.RoleApprover {
		return false, nil
	}
	inst := ap.Scope.ID
	if ap.Scope.Kind == store.SponsorTeam {
		var err error
		if inst, err = s.store.TeamInstitution(ctx, ap.Scope.ID); err != nil || inst == "" {
			return false, err
		}
	}
	x, err := s.store.Institution(ctx, inst)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	groups, err := s.signInGroups(ctx, q)
	if err != nil {
		return false, err
	}
	return x.IsAdmin(q.session.Principal, groups), nil
}

func (s *Server) webAppointments(w http.ResponseWriter, r *http.Request, q *request) {
	ctx := r.Context()
	insts, err := s.store.Institutions(ctx)
	var teams []*store.Team
	var all []*store.Appointment
	var admin map[string]bool
	if err == nil {
		teams, err = s.store.Teams(ctx)
	}
	if err == nil {
		all, err = s.store.Appointments(ctx)
	}
	if err == nil {
		admin, err = s.adminOf(ctx, q, insts)
	}
	var principals []string
	for _, a := range all {
		if a.Kind == "person" {
			principals = append(principals, a.Value)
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
	if !q.staff && len(admin) == 0 {
		webError(w, http.StatusForbidden, "admins_only", "Only staff and the admins of an institution can see this page.")
		return
	}
	now := time.Now()
	show := func(a *store.Appointment) webAppointment {
		out := webAppointment{Role: a.Role, Kind: a.Kind, Value: a.Value, By: display(a.By.Name, a.By.Principal), Ends: timeOrNil(a.Ends), Live: a.Live(now)}
		if !q.staff {
			out.By = display(a.By.Name, "somebody")
		}
		if a.Kind == "person" {
			p := who.show(q, a.Value, "")
			if !q.staff {
				out.Value, out.Ref = "", appointeeRef(a.Value)
				p = webPerson{Name: p.Name}
			}
			out.Person = &p
		}
		return out
	}
	of := func(role string, sp store.Sponsor) []webAppointment {
		out := []webAppointment{}
		for _, a := range all {
			if a.Role == role && a.Scope == sp {
				out = append(out, show(a))
			}
		}
		return out
	}
	team := func(t *store.Team, may bool) webAppointmentTeam {
		return webAppointmentTeam{ID: t.ID, Title: t.Title, Visible: t.Visible, Approvers: of(store.RoleApprover, store.Sponsor{Kind: store.SponsorTeam, ID: t.ID}),
			MayAppoint: may}
	}
	out := webAppointments{Institutions: []webAppointmentInstitution{}, Teams: []webAppointmentTeam{},
		LatestEnd: now.Add(s.cfg.Enrollment.MaxAppointment.D())}
	for _, x := range insts {
		if !q.staff && !admin[x.ID] {
			continue
		}
		sp := store.Sponsor{Kind: store.SponsorInstitution, ID: x.ID}
		v := webAppointmentInstitution{ID: x.ID, Title: x.Title, Admins: of(store.RoleAdmin, sp), Approvers: of(store.RoleApprover, sp),
			Teams: []webAppointmentTeam{}, MayAdmins: q.staff, MayAppoint: true}
		for _, t := range teams {
			if t.InstitutionID == x.ID {
				v.Teams = append(v.Teams, team(t, true))
			}
		}
		out.Institutions = append(out.Institutions, v)
	}
	if q.staff {
		for _, t := range teams {
			if t.InstitutionID == "" {
				out.Teams = append(out.Teams, team(t, true))
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// webAppointmentIn is an appointment as a page sends it.
type webAppointmentIn struct {
	Role      string     `json:"role"`
	ScopeKind string     `json:"scope_kind"`
	ScopeID   string     `json:"scope_id"`
	Kind      string     `json:"kind"`
	Value     string     `json:"value"`
	Ends      *time.Time `json:"ends"` // for webAppoint; nil for the longest
	// Ref names a person in place of Value, for those who are not staff.
	Ref string `json:"ref"`
}

// appointeeRef names a person to those who may not see their principal.
func appointeeRef(principal string) string {
	sum := sha256.Sum256([]byte(principal))
	return hex.EncodeToString(sum[:10])
}

// candidates are the people whom a ref may name for an appointment to sp:
// those appointed to it, and the members of the teams of its institution.
func (s *Server) candidates(ctx context.Context, sp store.Sponsor) ([]string, error) {
	all, err := s.store.Appointments(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, a := range all {
		if a.Scope == sp && a.Kind == "person" {
			out = append(out, a.Value)
		}
	}
	inst := sp.ID
	if sp.Kind == store.SponsorTeam {
		if inst, err = s.store.TeamInstitution(ctx, sp.ID); err != nil {
			return nil, err
		}
	}
	teams, err := s.store.Teams(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range teams {
		if inst == "" || t.InstitutionID != inst {
			continue
		}
		members, err := s.store.TeamMembers(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		for _, m := range members {
			out = append(out, m.Principal)
		}
	}
	return out, nil
}

// resolve reads the appointment that a page sent, finding the person a ref
// names; ok is false for a ref that names nobody it may.
func (s *Server) resolve(ctx context.Context, in *webAppointmentIn) (store.Appointment, bool, error) {
	ap := in.appointment()
	if in.Ref == "" || ap.Kind != "person" {
		return ap, true, nil
	}
	people, err := s.candidates(ctx, ap.Scope)
	if err != nil {
		return ap, false, err
	}
	for _, p := range people {
		if appointeeRef(p) == in.Ref {
			ap.Value = p
			return ap, true, nil
		}
	}
	return ap, false, nil
}

// webAppointable finds people whom an institution's admin may appoint to a
// team or institution: the members of its teams, by name.
func (s *Server) webAppointable(w http.ResponseWriter, r *http.Request, q *request) {
	ctx := r.Context()
	in := r.URL.Query()
	sp := store.Sponsor{Kind: in.Get("scope_kind"), ID: in.Get("scope_id")}
	ok, err := s.mayAppoint(ctx, q, store.Appointment{Role: store.RoleApprover, Scope: sp})
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	if !ok {
		webError(w, http.StatusForbidden, "refused", "You cannot appoint approvers for this.")
		return
	}
	principals, err := s.candidates(ctx, sp)
	var who people
	if err == nil {
		who, err = s.people(ctx, principals...)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	type found struct {
		Name string `json:"name"`
		Ref  string `json:"ref"`
	}
	text := strings.ToLower(strings.TrimSpace(in.Get("q")))
	out := []found{}
	seen := map[string]bool{}
	for _, p := range principals {
		pp := who[p]
		if seen[p] || pp == nil || pp.Name == "" || !strings.Contains(strings.ToLower(pp.Name), text) {
			continue
		}
		seen[p] = true
		out = append(out, found{Name: pp.Name, Ref: appointeeRef(p)})
	}
	slices.SortFunc(out, func(a, b found) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, http.StatusOK, map[string]any{"people": out[:min(len(out), 20)], "more": len(out) > 20})
}

func (in *webAppointmentIn) appointment() store.Appointment {
	a := store.Appointment{Role: in.Role, Scope: store.Sponsor{Kind: in.ScopeKind, ID: in.ScopeID}, Kind: in.Kind, Value: strings.TrimSpace(in.Value)}
	if in.Ends != nil {
		a.Ends = *in.Ends
	}
	return a
}

// webAppoint appoints an admin or approver, or changes when their
// appointment ends.
func (s *Server) webAppoint(w http.ResponseWriter, r *http.Request, q *request) {
	var in webAppointmentIn
	if !webRead(w, r, &in) {
		return
	}
	ap, found, err := s.resolve(r.Context(), &in)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	if !found {
		webError(w, http.StatusNotFound, "not_found", "That person is not in a team of the institution. Reload the page.")
		return
	}
	if ap.Ends.IsZero() {
		ap.Ends = time.Now().Add(s.cfg.Enrollment.MaxAppointment.D()) // the longest
	}
	if ap.Kind == "group" && cut(ap.Value) {
		webError(w, http.StatusUnprocessableEntity, "invalid", "That group's name is too long.")
		return
	}
	ok, err := s.mayAppoint(r.Context(), q, ap)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	if !ok {
		webError(w, http.StatusForbidden, "refused", "Only staff can appoint admins, and approvers of a team in no institution. "+
			"An institution's admins appoint its approvers and those of its teams.")
		return
	}
	switch err := s.store.Appoint(r.Context(), q.actor(), ap, q.staff); {
	case errors.Is(err, store.ErrTooLong):
		webError(w, http.StatusUnprocessableEntity, "too_long", "An appointment can last at most "+days(s.cfg.Enrollment.MaxAppointment.D())+".")
	case errors.Is(err, store.ErrInvalid):
		webError(w, http.StatusUnprocessableEntity, "invalid", "Name a person or a group, and an end that is still to come.")
	case errors.Is(err, store.ErrNotFound):
		webError(w, http.StatusNotFound, "not_found", "There is no such team or institution, or the person has never signed in here.")
	case err != nil:
		s.webFail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, struct{}{})
	}
}

// webEndAppointment ends an appointment now.
func (s *Server) webEndAppointment(w http.ResponseWriter, r *http.Request, q *request) {
	var in webAppointmentIn
	if !webRead(w, r, &in) {
		return
	}
	ap, found, err := s.resolve(r.Context(), &in)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	if !found {
		webError(w, http.StatusNotFound, "not_found", "There is no such appointment. Reload the page.")
		return
	}
	ok, err := s.mayAppoint(r.Context(), q, ap)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	if !ok {
		webError(w, http.StatusForbidden, "refused", "You cannot change this appointment.")
		return
	}
	switch err := s.store.EndAppointment(r.Context(), q.actor(), ap); {
	case errors.Is(err, store.ErrNotFound):
		webError(w, http.StatusNotFound, "not_found", "There is no such appointment. Reload the page.")
	case err != nil:
		s.webFail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, struct{}{})
	}
}

// days is a duration in whole days, for people.
func days(d time.Duration) string {
	n := int(d / (24 * time.Hour))
	if n == 1 {
		return "1 day"
	}
	return strconv.Itoa(n) + " days"
}

// machineSponsors fills in who vouches for a machine, and what its owner may
// ask.
func (s *Server) machineSponsors(ctx context.Context, q *request, out *webMachineInfo) error {
	h := q.host
	out.Sponsors, out.SponsorOptions = []webSponsor{}, []webSponsorOption{}
	titles, err := s.scopeTitles(ctx)
	if err != nil {
		return err
	}
	held, err := s.store.MachineSponsors(ctx, h.ID)
	if err != nil {
		return err
	}
	for _, sp := range held {
		out.Sponsors = append(out.Sponsors, *titles.ref(sp))
	}
	if h.State == store.StateAwaiting {
		out.Asked = titles.ref(h.Sponsor)
		if h.Owner == q.session.Principal {
			if out.SponsorOptions, err = s.sponsorOptions(ctx, q); err != nil {
				return err
			}
		}
	}
	return nil
}
