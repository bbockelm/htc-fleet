package store

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
)

// claimFor has a claim a machine that sp vouches for, approved if basis is
// not empty.
func (x *timed) claimFor(a Actor, hostname, basis string, sp Sponsor) (*Host, error) {
	x.t.Helper()
	id := client(x.t, x.Store)
	_, sig := x.ask(id, api.Machine{Hostname: hostname})
	return x.ClaimFor(x.t.Context(), a, &Enrollment{ClientID: id, Signature: sig, Machine: api.Machine{Hostname: hostname}},
		hostname, "p", basis, sp)
}

// sponsorsOf returns the sponsors of a machine, institutions first.
func (x *timed) sponsorsOf(hostID string) []Sponsor {
	x.t.Helper()
	got, err := x.MachineSponsors(x.t.Context(), hostID)
	noErr(x.t, err)
	slices.SortFunc(got, func(a, b Sponsor) int {
		if a.Kind != b.Kind {
			return strings.Compare(a.Kind, b.Kind)
		}
		return strings.Compare(a.ID, b.ID)
	})
	return got
}

func (x *timed) teamOf(hostID string) string {
	x.t.Helper()
	m, err := x.MachineTeam(x.t.Context(), hostID)
	noErr(x.t, err)
	return m.TeamID
}

// sponsorWorld is an institution with a team, and a team in none.
type sponsorWorld struct {
	stan, mei, ana Actor
	uw             *Institution
	chen, solo     *Team
}

func newSponsorWorld(x *timed) *sponsorWorld {
	x.t.Helper()
	ctx := x.t.Context()
	w := &sponsorWorld{
		stan: Actor{Principal: "i,stan", Name: "Stan"},
		mei:  x.signedIn(Actor{Principal: "i,mei", Name: "Mei"}),
		ana:  x.signedIn(Actor{Principal: "i,ana", Name: "Ana"}),
	}
	noErr(x.t, x.SetAppointmentLimit(ctx, 365*24*time.Hour))
	var err error
	w.uw, err = x.CreateInstitution(ctx, w.stan, "UW", []string{w.ana.Principal}, nil)
	noErr(x.t, err)
	w.chen, err = x.CreateTeam(ctx, w.mei, "Chen Lab")
	noErr(x.t, err)
	w.solo, err = x.CreateTeam(ctx, w.mei, "Solo")
	noErr(x.t, err)
	noErr(x.t, x.AskInstitution(ctx, w.mei, w.chen.ID, w.uw.ID, ""))
	noErr(x.t, x.DecideInstitutionRequest(ctx, w.ana, w.uw.ID, w.chen.ID, true))
	return w
}

func team(id string) Sponsor        { return Sponsor{Kind: SponsorTeam, ID: id} }
func institution(id string) Sponsor { return Sponsor{Kind: SponsorInstitution, ID: id} }

func TestAppointments(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	w := newSponsorWorld(x)
	year := 365 * 24 * time.Hour

	appoint := func(ap Appointment) error { return x.Appoint(ctx, w.ana, ap, false) }
	if err := appoint(Appointment{Role: RoleApprover, Scope: team(w.chen.ID), Kind: "person", Value: "i,nobody", Ends: x.at.Add(time.Hour)}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a person who never signed in: %v", err)
	}
	if err := appoint(Appointment{Role: RoleApprover, Scope: team(w.chen.ID), Kind: "person", Value: w.mei.Principal, Ends: x.at.Add(year + time.Hour)}); !errors.Is(err, ErrTooLong) {
		t.Errorf("past the limit: %v", err)
	}
	if err := appoint(Appointment{Role: RoleApprover, Scope: team(w.chen.ID), Kind: "person", Value: w.mei.Principal, Ends: x.at}); !errors.Is(err, ErrInvalid) {
		t.Errorf("an end that is over: %v", err)
	}
	if err := appoint(Appointment{Role: RoleAdmin, Scope: team(w.chen.ID), Kind: "person", Value: w.mei.Principal, Ends: x.at.Add(time.Hour)}); !errors.Is(err, ErrInvalid) {
		t.Errorf("an admin of a team: %v", err)
	}
	noErr(t, appoint(Appointment{Role: RoleApprover, Scope: team(w.chen.ID), Kind: "person", Value: w.mei.Principal, Ends: x.at.Add(time.Hour)}))
	noErr(t, appoint(Appointment{Role: RoleApprover, Scope: institution(w.uw.ID), Kind: "group", Value: "uw-it", Ends: x.at.Add(2 * time.Hour)}))

	if got, err := x.ApproverScopes(ctx, w.mei.Principal, nil); err != nil || !slices.Equal(got, []Sponsor{team(w.chen.ID)}) {
		t.Errorf("mei approves %v %v", got, err)
	}
	if got, _ := x.ApproverScopes(ctx, "i,zed", []string{"uw-it"}); !slices.Equal(got, []Sponsor{institution(w.uw.ID)}) {
		t.Errorf("by group: %v", got)
	}
	inst := func(teamID string) string {
		if teamID == w.chen.ID {
			return w.uw.ID
		}
		return ""
	}
	if !Covers([]Sponsor{institution(w.uw.ID)}, team(w.chen.ID), inst) || Covers([]Sponsor{institution(w.uw.ID)}, team(w.solo.ID), inst) {
		t.Error("an institution's approvers approve for its teams, and only those")
	}

	// Extending changes the end.
	noErr(t, appoint(Appointment{Role: RoleApprover, Scope: team(w.chen.ID), Kind: "person", Value: w.mei.Principal, Ends: x.at.Add(3 * time.Hour)}))
	x.at = x.at.Add(150 * time.Minute)
	if got, _ := x.ApproverScopes(ctx, w.mei.Principal, []string{"uw-it"}); !slices.Equal(got, []Sponsor{team(w.chen.ID)}) {
		t.Errorf("after the group's appointment ended: %v", got)
	}
	noErr(t, x.EndAppointment(ctx, w.ana, Appointment{Role: RoleApprover, Scope: team(w.chen.ID), Kind: "person", Value: w.mei.Principal}))
	if got, _ := x.ApproverScopes(ctx, w.mei.Principal, nil); len(got) != 0 {
		t.Errorf("after it was ended: %v", got)
	}
	if err := x.EndAppointment(ctx, w.ana, Appointment{Role: RoleApprover, Scope: team(w.chen.ID), Kind: "person", Value: w.mei.Principal}); !errors.Is(err, ErrNotFound) {
		t.Errorf("ending it again: %v", err)
	}
	all, err := x.Appointments(ctx)
	noErr(t, err)
	if len(all) != 2 || all[0].Role != RoleApprover || all[0].Kind != "group" || all[1].Role != RoleAdmin || all[1].Value != w.ana.Principal {
		t.Errorf("appointments %+v", all)
	}
}

// Admins appointed before appointments ended get an end when the limit is
// set, and stop being admins at it.
func TestAdminsEnd(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	stan := Actor{Principal: "i,stan", Name: "Stan"}
	ana := x.signedIn(Actor{Principal: "i,ana", Name: "Ana"})
	uw, err := x.CreateInstitution(ctx, stan, "UW", []string{ana.Principal}, []string{"uw-admins"})
	noErr(t, err)
	if got, _ := x.Institution(ctx, uw.ID); len(got.Ends) != 2 || !got.Ends[0].Ends.IsZero() {
		t.Fatalf("before the limit: %+v", got.Ends)
	}
	noErr(t, x.SetAppointmentLimit(ctx, 30*24*time.Hour))
	got, _ := x.Institution(ctx, uw.ID)
	if len(got.Ends) != 2 || !got.Ends[0].Ends.Equal(x.at.Add(30*24*time.Hour)) {
		t.Fatalf("after the limit: %+v", got.Ends)
	}
	// Changing the admins keeps the end of those who stay.
	x.at = x.at.Add(24 * time.Hour)
	noErr(t, x.SetInstitutionAdmins(ctx, stan, uw.ID, []string{ana.Principal}, []string{"uw-new"}))
	got, _ = x.Institution(ctx, uw.ID)
	for _, e := range got.Ends {
		want := x.at.Add(29 * 24 * time.Hour)
		if e.Value == "uw-new" {
			want = x.at.Add(30 * 24 * time.Hour)
		}
		if !e.Ends.Equal(want) {
			t.Errorf("%s ends %v, want %v", e.Value, e.Ends, want)
		}
	}
	x.at = x.at.Add(29*24*time.Hour + time.Second)
	got, _ = x.Institution(ctx, uw.ID)
	if got.IsAdmin(ana.Principal, nil) || !got.IsAdmin("i,x", []string{"uw-new"}) {
		t.Errorf("after ana's end: %+v", got)
	}
}

func TestSponsoredMachine(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	w := newSponsorWorld(x)
	olive := x.signedIn(Actor{Principal: "i,olive", Name: "Olive"})

	if _, err := x.claimFor(olive, "laptop", "", team(w.chen.ID)); !errors.Is(err, ErrNotMember) {
		t.Errorf("a team its owner is not in: %v", err)
	}
	if _, err := x.claimFor(olive, "laptop", "", institution(w.uw.ID)); !errors.Is(err, ErrNotMember) {
		t.Errorf("an institution its owner has no team in: %v", err)
	}
	opts, err := x.SponsorOptions(ctx, w.mei.Principal)
	noErr(t, err)
	if len(opts) != 3 || opts[0].ID != w.chen.ID || opts[1] != (SponsorOption{Sponsor: institution(w.uw.ID), Title: "UW"}) || opts[2].ID != w.solo.ID {
		t.Errorf("options %+v", opts)
	}

	h, err := x.claimFor(w.mei, "spark", "", team(w.chen.ID))
	noErr(t, err)
	if h.State != StateAwaiting || h.Sponsor != team(w.chen.ID) || len(x.sponsorsOf(h.ID)) != 0 {
		t.Fatalf("waiting: %+v %v", h, x.sponsorsOf(h.ID))
	}
	noErr(t, x.ApproveHostAs(ctx, w.ana, h.ID, time.Hour, BasisTeam))
	if got := x.sponsorsOf(h.ID); !slices.Equal(got, []Sponsor{institution(w.uw.ID), team(w.chen.ID)}) {
		t.Errorf("sponsors %v", got)
	}
	if got := x.teamOf(h.ID); got != w.chen.ID {
		t.Errorf("counts toward %q", got)
	}

	// The owner cannot take it out of the team; staff can.
	if err := x.SetMachineTeam(ctx, w.mei, h.ID, w.solo.ID, 0, false); !errors.Is(err, ErrSponsored) {
		t.Errorf("to another team: %v", err)
	}
	if err := x.SetMachineTeam(ctx, w.mei, h.ID, "", 0, false); !errors.Is(err, ErrSponsored) {
		t.Errorf("to none: %v", err)
	}
	noErr(t, x.SetMachineTeam(ctx, w.stan, h.ID, w.solo.ID, 0, true))
	got, _ := x.Host(ctx, h.ID)
	if s := x.sponsorsOf(h.ID); got.Sponsor != team(w.solo.ID) || len(s) != 3 || !slices.Contains(s, team(w.chen.ID)) ||
		!slices.Contains(s, team(w.solo.ID)) || !slices.Contains(s, institution(w.uw.ID)) {
		t.Errorf("after staff moved it: %+v %v", got.Sponsor, x.sponsorsOf(h.ID))
	}

	// Unenrolled, it waits again, from now, and nobody holds it.
	x.at = x.at.Add(30 * 24 * time.Hour)
	noErr(t, x.Unenroll(ctx, w.ana, h.ID))
	got, _ = x.Host(ctx, h.ID)
	if got.State != StateAwaiting || !got.Sponsor.IsZero() || len(x.sponsorsOf(h.ID)) != 0 || x.teamOf(h.ID) != "" ||
		!got.ApprovalEnds(time.Hour).Equal(x.at.Add(time.Hour)) {
		t.Errorf("unenrolled: %+v %v", got, x.sponsorsOf(h.ID))
	}
	if waiting, _ := x.HostsAwaiting(ctx, time.Hour); len(waiting) != 1 {
		t.Errorf("waiting %d", len(waiting))
	}
	if err := x.Unenroll(ctx, w.ana, h.ID); !errors.Is(err, ErrState) {
		t.Errorf("unenrolled twice: %v", err)
	}
	// Its owner asks the institution this time.
	if err := x.AskSponsor(ctx, w.mei, h.ID, team("t-none")); !errors.Is(err, ErrNotMember) {
		t.Errorf("a team that is not there: %v", err)
	}
	noErr(t, x.AskSponsor(ctx, w.mei, h.ID, institution(w.uw.ID)))
	noErr(t, x.ApproveHostAs(ctx, w.ana, h.ID, time.Hour, BasisInstitution))
	if got := x.teamOf(h.ID); got != w.chen.ID {
		t.Errorf("mei's one team in the institution: %q", got)
	}
	if err := x.SetMachineTeam(ctx, w.mei, h.ID, w.solo.ID, 0, false); !errors.Is(err, ErrSponsored) {
		t.Errorf("to a team outside the institution: %v", err)
	}
	if err := x.AskSponsor(ctx, w.mei, h.ID, Sponsor{}); !errors.Is(err, ErrState) {
		t.Errorf("an approved machine asks nobody: %v", err)
	}
}

// A machine approved with a basis is approved at once, and held.
func TestClaimApprovedBySponsor(t *testing.T) {
	x := openTimed(t)
	w := newSponsorWorld(x)
	h, err := x.claimFor(w.mei, "spark", BasisTeam, team(w.solo.ID))
	noErr(t, err)
	if h.State != StateActive || x.teamOf(h.ID) != w.solo.ID || !slices.Equal(x.sponsorsOf(h.ID), []Sponsor{team(w.solo.ID)}) {
		t.Errorf("%+v %v", h, x.sponsorsOf(h.ID))
	}
}

// Machines go with their team when it leaves an institution, and those the
// institution vouched for stay with the team; the institution may still
// unenroll them. The approvers its admins gave the team end; those of staff
// stay.
func TestTeamLeavesInstitution(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	w := newSponsorWorld(x)
	h, err := x.claimFor(w.mei, "spark", BasisInstitution, institution(w.uw.ID))
	noErr(t, err)
	noErr(t, x.Appoint(ctx, w.ana, Appointment{Role: RoleApprover, Scope: team(w.chen.ID), Kind: "person", Value: w.mei.Principal, Ends: x.at.Add(time.Hour)}, false))
	noErr(t, x.Appoint(ctx, w.stan, Appointment{Role: RoleApprover, Scope: team(w.chen.ID), Kind: "group", Value: "chen", Ends: x.at.Add(time.Hour)}, true))

	noErr(t, x.LeaveInstitution(ctx, w.mei, w.chen.ID, w.uw.ID))
	got, _ := x.Host(ctx, h.ID)
	if got.Sponsor != team(w.chen.ID) || x.teamOf(h.ID) != w.chen.ID {
		t.Errorf("after the team left: %+v team %q", got.Sponsor, x.teamOf(h.ID))
	}
	if s := x.sponsorsOf(h.ID); !slices.Contains(s, institution(w.uw.ID)) || !slices.Contains(s, team(w.chen.ID)) {
		t.Errorf("sponsors %v", s)
	}
	all, _ := x.Appointments(ctx)
	var approvers []string
	for _, a := range all {
		if a.Role == RoleApprover {
			approvers = append(approvers, a.Value)
		}
	}
	if !slices.Equal(approvers, []string{"chen"}) {
		t.Errorf("approvers left %v", approvers)
	}

	// A new institution may unenroll the team's machines too.
	mir, err := x.CreateInstitution(ctx, w.stan, "Morgridge", nil, nil)
	noErr(t, err)
	noErr(t, x.AskInstitution(ctx, w.mei, w.chen.ID, mir.ID, ""))
	noErr(t, x.DecideInstitutionRequest(ctx, w.stan, mir.ID, w.chen.ID, true))
	if s := x.sponsorsOf(h.ID); !slices.Contains(s, institution(mir.ID)) || !slices.Contains(s, institution(w.uw.ID)) {
		t.Errorf("sponsors after joining %v", s)
	}
}

// A machine whose owner leaves its team leaves the team too, and stays held
// by it; one whose team is deleted is staff's.
func TestSponsorGoesAway(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	w := newSponsorWorld(x)
	h, err := x.claimFor(w.mei, "spark", BasisTeam, team(w.solo.ID))
	noErr(t, err)
	// Mei is the only one in it: Ana joins and leads, so Mei may leave.
	noErr(t, x.AskToJoin(ctx, w.ana, w.solo.ID, ""))
	reqs, _ := x.TeamRequests(ctx, w.solo.ID)
	noErr(t, x.DecideTeamRequest(ctx, w.mei, w.solo.ID, reqs[0].ID, true))
	members, _ := x.TeamMembers(ctx, w.solo.ID)
	for _, m := range members {
		if m.Principal == w.ana.Principal {
			noErr(t, x.SetTeamLead(ctx, w.mei, w.solo.ID, m.ID, true))
		}
	}
	noErr(t, x.LeaveTeam(ctx, w.mei, w.solo.ID))
	got, _ := x.Host(ctx, h.ID)
	if got.State != StateActive || got.Sponsor != team(w.solo.ID) || x.teamOf(h.ID) != "" {
		t.Errorf("after its owner left: %+v team %q", got, x.teamOf(h.ID))
	}
	if err := x.SetMachineTeam(ctx, w.mei, h.ID, w.chen.ID, 0, false); !errors.Is(err, ErrSponsored) {
		t.Errorf("into another team: %v", err)
	}
	noErr(t, x.DeleteTeam(ctx, w.stan, w.solo.ID))
	got, _ = x.Host(ctx, h.ID)
	if got.State != StateActive || !got.Sponsor.IsZero() {
		t.Errorf("after its team was deleted: %+v", got)
	}
	noErr(t, x.SetMachineTeam(ctx, w.mei, h.ID, w.chen.ID, 0, false))
}
