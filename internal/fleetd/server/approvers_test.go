package server

import (
	"slices"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

type approvalsPage struct {
	Machines  []webWaiting
	Sponsored []webSponsored
}

func (p *browser) approvals() approvalsPage {
	p.f.t.Helper()
	var out approvalsPage
	p.get("/approvals", &out)
	return out
}

// claimFor accepts a host's request, asking sp, and returns the state.
func (p *browser) claimFor(code string, sp map[string]any) string {
	p.f.t.Helper()
	var out struct {
		State string `json:"state"`
	}
	p.expect(200, "POST", "/enrollments/"+code, map[string]any{"accept": true, "sponsor": sp}, &out)
	return out.State
}

// sponsorFleet has the team Chen Lab in the institution UW, whose admin is
// ana; olive is in Chen Lab, and mei leads it and Solo, in no institution.
type sponsorFleet struct {
	f                          *fleet
	stan, mei, olive, ana, pat *browser
	dan                        *browser // in nothing
	chen, solo, uw             string
}

func newSponsorFleet(t *testing.T, change ...func(*fleet)) *sponsorFleet {
	f := newFleet(t, change...)
	x := &sponsorFleet{f: f, stan: f.staff(), mei: f.signIn("mei"), olive: f.signIn("olive"), ana: f.signIn("ana"), pat: f.signIn("pat"), dan: f.signIn("dan")}
	x.chen = x.mei.createTeam("Chen Lab")
	x.solo = x.mei.createTeam("Solo")
	x.stan.post("/teams/"+x.chen+"/visible", map[string]any{"visible": true})
	join(x.olive, x.mei, x.chen)
	var made struct{ Institution webRef }
	x.stan.expect(200, "POST", "/institutions", map[string]any{"title": "UW", "people": []string{x.ana.who.Principal}}, &made)
	x.uw = made.Institution.ID
	x.mei.post("/teams/"+x.chen+"/institution", map[string]any{"institution": x.uw})
	x.ana.post("/institutions/"+x.uw+"/decide", map[string]any{"team": x.chen, "accept": true})
	return x
}

// approver appoints pat to approve for team.
func (x *sponsorFleet) approver(team string) map[string]any {
	return map[string]any{"role": "approver", "scope_kind": "team", "scope_id": team, "kind": "person", "value": x.pat.who.Principal}
}

// An institution's admins appoint approvers of its teams, not of others;
// only staff appoint admins.
func TestAppointments(t *testing.T) {
	x := newSponsorFleet(t)
	stan, mei, ana, pat, dan, chen, solo, uw, approver := x.stan, x.mei, x.ana, x.pat, x.dan, x.chen, x.solo, x.uw, x.approver
	ana.expect(403, "POST", "/appointments", approver(solo), nil)
	ana.expect(403, "POST", "/appointments", map[string]any{"role": "admin", "scope_kind": "institution", "scope_id": uw,
		"kind": "person", "value": pat.who.Principal}, nil)
	mei.expect(403, "POST", "/appointments", approver(chen), nil)
	tooLong := approver(chen)
	tooLong["ends"] = time.Now().Add(2 * 365 * 24 * time.Hour)
	ana.expect(422, "POST", "/appointments", tooLong, nil)
	ana.post("/appointments", approver(chen))
	dan.expect(403, "GET", "/appointments", nil, nil)
	var appts webAppointments
	ana.get("/appointments", &appts)
	if len(appts.Institutions) != 1 || len(appts.Institutions[0].Teams) != 1 || len(appts.Institutions[0].Teams[0].Approvers) != 1 ||
		len(appts.Teams) != 0 || !appts.Institutions[0].Teams[0].Approvers[0].Live {
		t.Fatalf("%+v", appts)
	}
	stan.get("/appointments", &appts)
	if len(appts.Teams) != 1 || appts.Teams[0].ID != solo {
		t.Errorf("staff see the teams in no institution: %+v", appts.Teams)
	}
	var s webSessionInfo
	pat.get("/session", &s)
	if !s.Approves || s.Admin {
		t.Errorf("%+v", s)
	}

	// An admin sees names only, and names people by ref.
	var mine webAppointments
	ana.get("/appointments", &mine)
	got := mine.Institutions[0].Teams[0].Approvers[0]
	if got.Value != "" || got.Ref == "" || got.Person == nil || *got.Person != (webPerson{Name: "pat"}) || got.By != "ana" {
		t.Errorf("an admin sees %+v %+v", got, got.Person)
	}
	var found struct {
		People []struct{ Name, Ref string }
	}
	mei.expect(403, "GET", "/appointments/people?scope_kind=team&scope_id="+chen, nil, nil)
	ana.get("/appointments/people?scope_kind=team&scope_id="+chen+"&q=OL", &found)
	if len(found.People) != 1 || found.People[0].Name != "olive" {
		t.Fatalf("%+v", found)
	}
	ana.post("/appointments", map[string]any{"role": "approver", "scope_kind": "team", "scope_id": chen, "kind": "person", "ref": found.People[0].Ref})
	ana.expect(404, "POST", "/appointments", map[string]any{"role": "approver", "scope_kind": "team", "scope_id": chen, "kind": "person", "ref": "00"}, nil)
	ana.post("/appointments/end", map[string]any{"role": "approver", "scope_kind": "team", "scope_id": chen, "kind": "person", "ref": got.Ref})
	pat.expect(403, "GET", "/approvals", nil, nil)
}

func TestDelegatedApproval(t *testing.T) {
	x := newSponsorFleet(t)
	f, ctx := x.f, t.Context()
	stan, mei, olive, ana, pat, dan, chen, solo, uw := x.stan, x.mei, x.olive, x.ana, x.pat, x.dan, x.chen, x.solo, x.uw
	ana.post("/appointments", x.approver(chen))

	// The owner asks the team, and those who approve for it see the machine.
	h := f.host("one")
	var info webEnrollmentInfo
	olive.get("/enrollments/"+h.Enrolled.UserCode, &info)
	if len(info.Sponsors) != 2 || slices.ContainsFunc(info.Sponsors, func(o webSponsorOption) bool { return o.Approves }) {
		t.Fatalf("%+v", info.Sponsors)
	}
	olive.expect(409, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true, "sponsor": map[string]any{"kind": "team", "id": solo}}, nil)
	if state := olive.claimFor(h.Enrolled.UserCode, map[string]any{"kind": "team", "id": chen}); state != "awaiting" {
		t.Fatal(state)
	}
	must(t, h.Poll(ctx))
	other := f.awaiting("two") // asks staff
	dan.expect(403, "GET", "/approvals", nil, nil)
	page := pat.approvals()
	if len(page.Machines) != 1 || page.Machines[0].ID != h.Token.HostID || page.Machines[0].Sponsor == nil || page.Machines[0].Sponsor.ID != chen ||
		page.Machines[0].Principal != "" {
		t.Fatalf("%+v", page.Machines)
	}
	if len(stan.approvals().Machines) != 2 {
		t.Error("staff see every machine that waits")
	}
	var s webSessionInfo
	pat.get("/session", &s)
	if s.Awaiting != 1 {
		t.Errorf("%+v", s)
	}
	pat.expect(404, "POST", "/approvals/"+other.Token.HostID, map[string]any{"approve": true}, nil)
	pat.post("/approvals/"+h.Token.HostID, map[string]any{"approve": true})
	if got := mustHost(f, h); got.State != store.StateActive {
		t.Fatal(got.State)
	}
	m := olive.machine(h.Token.HostID)
	if len(m.Sponsors) != 2 || m.Asked != nil {
		t.Errorf("%+v %+v", m.Sponsors, m.Asked)
	}
	if page := pat.approvals(); len(page.Sponsored) != 1 || page.Sponsored[0].Team == nil || page.Sponsored[0].Team.ID != chen {
		t.Errorf("%+v", page.Sponsored)
	}

	// The owner cannot take it out of the team; staff can.
	olive.expect(409, "POST", "/machines/"+h.Token.HostID+"/team", map[string]any{"team": ""}, nil)

	// Those who approve for it unenroll it; others are not told it is there.
	dan.expect(404, "POST", "/machines/"+h.Token.HostID+"/unenroll", map[string]any{}, nil)
	pat.post("/machines/"+h.Token.HostID+"/unenroll", map[string]any{})
	if got := mustHost(f, h); got.State != store.StateAwaiting || !got.Sponsor.IsZero() {
		t.Fatalf("%s %+v", got.State, got.Sponsor)
	}
	pat.expect(404, "POST", "/machines/"+h.Token.HostID+"/unenroll", map[string]any{}, nil) // no longer theirs
	olive.expect(409, "POST", "/machines/"+h.Token.HostID+"/unenroll", map[string]any{}, nil)

	// The owner asks again from the machine's page.
	if m := olive.machine(h.Token.HostID); len(m.SponsorOptions) != 2 {
		t.Errorf("%+v", m.SponsorOptions)
	}
	dan.expect(404, "POST", "/machines/"+h.Token.HostID+"/sponsor", map[string]any{"sponsor": map[string]any{"kind": "institution", "id": uw}}, nil)
	olive.post("/machines/"+h.Token.HostID+"/sponsor", map[string]any{"sponsor": map[string]any{"kind": "institution", "id": uw}})
	if got := mustHost(f, h); got.Sponsor != (store.Sponsor{Kind: store.SponsorInstitution, ID: uw}) {
		t.Errorf("%+v", got.Sponsor)
	}
	if len(pat.approvals().Machines) != 0 {
		t.Error("an approver of a team approves for the team only")
	}

	// An owner who approves for the team has their machine join at once.
	join(pat, mei, chen)
	mine := f.host("three")
	pat.get("/enrollments/"+mine.Enrolled.UserCode, &info)
	if i := slices.IndexFunc(info.Sponsors, func(o webSponsorOption) bool { return o.ID == chen }); i < 0 || !info.Sponsors[i].Approves {
		t.Errorf("%+v", info.Sponsors)
	}
	if state := pat.claimFor(mine.Enrolled.UserCode, map[string]any{"kind": "team", "id": chen}); state != "joined" {
		t.Errorf("an approver's own machine: %s", state)
	}
}
