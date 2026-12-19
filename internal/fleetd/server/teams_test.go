package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// teamPage is what GET /teams/{team} answers. Members and Requests are nil
// when they are left out.
type teamPage struct {
	Team               webTeam
	Members            *[]webTeamMember
	Requests           *[]webTeamRequest
	InstitutionRequest *webInstitutionAsk `json:"institution_request"`
}

func (p *browser) team(id string) teamPage {
	p.f.t.Helper()
	var out teamPage
	p.get("/teams/"+id, &out)
	return out
}

func (p *browser) teams() map[string]webTeam {
	p.f.t.Helper()
	var out struct{ Teams []webTeam }
	p.get("/teams", &out)
	m := map[string]webTeam{}
	for _, t := range out.Teams {
		m[t.ID] = t
	}
	return m
}

func (p *browser) createTeam(title string) string {
	p.f.t.Helper()
	var out struct{ Team webTeam }
	p.expect(200, "POST", "/teams", map[string]any{"title": title}, &out)
	return out.Team.ID
}

// join has p ask to join a team and lead let them in.
func join(p, lead *browser, team string) {
	p.f.t.Helper()
	p.post("/teams/"+team+"/ask", map[string]any{"note": "hello"})
	for _, x := range *lead.team(team).Requests {
		if x.Person.Name == p.who.Name {
			lead.post("/teams/"+team+"/decide", map[string]any{"request": x.ID, "accept": true})
			return
		}
	}
	p.f.t.Fatalf("no request of %s", p.who.Name)
}

func TestTeamVisibility(t *testing.T) {
	f := newFleet(t)
	mei, olive, stan := f.signIn("mei"), f.signIn("olive"), f.staff()
	chen := mei.createTeam("Chen Lab")

	mei.expect(409, "POST", "/teams", map[string]any{"title": "chen  lab"}, nil)
	for _, bad := range []string{"", "   ", strings.Repeat("x", 81), "a\nb", "a\u202eb"} {
		mei.expect(422, "POST", "/teams", map[string]any{"title": bad}, nil)
	}

	// Hidden: only its members and staff see it.
	if _, ok := olive.teams()[chen]; ok {
		t.Error("olive sees a hidden team in the list")
	}
	olive.expect(404, "GET", "/teams/"+chen, nil, nil)
	olive.expect(404, "POST", "/teams/"+chen+"/ask", map[string]any{"note": ""}, nil)
	if x := mei.teams()[chen]; !x.Member || !x.Lead || x.Visible {
		t.Errorf("%+v", x)
	}
	if x, ok := stan.teams()[chen]; !ok || x.Member {
		t.Errorf("staff: %+v", x)
	}
	if p := stan.team(chen); p.Members == nil || len(*p.Members) != 1 || p.Requests == nil {
		t.Errorf("staff see members and requests: %+v", p)
	}

	// Only staff make it visible.
	mei.expect(403, "POST", "/teams/"+chen+"/visible", map[string]any{"visible": true}, nil)
	stan.expect(404, "POST", "/teams/t-none/visible", map[string]any{"visible": true}, nil)
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": true})

	// Hidden again: those outside no longer see it.
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": false})
	olive.expect(404, "GET", "/teams/"+chen, nil, nil)
	for _, e := range []store.Event{store.TeamCreated, store.TeamShown, store.TeamHidden} {
		if len(f.audit(store.AuditFilter{Events: []string{e.Name}})) == 0 {
			t.Errorf("no %s", e.Name)
		}
	}
}

func TestTeamMembershipRules(t *testing.T) {
	f := newFleet(t)
	mei, olive, dan, stan := f.signIn("mei"), f.signIn("olive"), f.signIn("dan"), f.staff()
	chen := mei.createTeam("Chen Lab")
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": true})

	// Visible: anybody sees the team, not who is in it.
	if p := olive.team(chen); p.Members != nil || p.Requests != nil || !p.Team.Visible || p.Team.Member {
		t.Errorf("an outsider: %+v", p)
	}
	_, text := olive.request("GET", webPrefix+"/teams/"+chen, nil)
	if strings.Contains(text, "mei") {
		t.Errorf("an outsider learns who is in it: %s", text)
	}
	olive.post("/teams/"+chen+"/ask", map[string]any{"note": "postdoc"})
	if !olive.teams()[chen].Asked || !olive.team(chen).Team.Asked {
		t.Error("asked")
	}
	olive.expect(403, "POST", "/teams/"+chen+"/decide", map[string]any{"request": 1, "accept": true}, nil)
	olive.expect(409, "POST", "/teams/"+chen+"/leave", struct{}{}, nil)

	// A lead sees requests by name and number, not principal; staff see more.
	reqs := *mei.team(chen).Requests
	if len(reqs) != 1 || reqs[0].Person != (webPerson{Name: "olive"}) || reqs[0].Note != "postdoc" {
		t.Errorf("%+v", reqs)
	}
	if r := (*stan.team(chen).Requests)[0]; r.Person.Principal != olive.who.Principal {
		t.Errorf("staff: %+v", r)
	}
	mei.expect(404, "POST", "/teams/"+chen+"/decide", map[string]any{"request": reqs[0].ID + 100, "accept": true}, nil)
	mei.post("/teams/"+chen+"/decide", map[string]any{"request": reqs[0].ID, "accept": true})
	olive.expect(409, "POST", "/teams/"+chen+"/ask", map[string]any{"note": ""}, nil)

	// A member sees the members, not the requests, and cannot manage.
	p := olive.team(chen)
	if p.Members == nil || len(*p.Members) != 2 || p.Requests != nil || !p.Team.Member || p.Team.Lead {
		t.Fatalf("a member: %+v", p)
	}
	oliveID := (*p.Members)[1].ID
	if (*p.Members)[0].Person.Principal != "" {
		t.Errorf("a member sees a principal: %+v", (*p.Members)[0])
	}
	olive.expect(403, "POST", "/teams/"+chen+"/remove", map[string]any{"member": oliveID}, nil)
	olive.expect(403, "POST", "/teams/"+chen+"/lead", map[string]any{"member": oliveID, "lead": true}, nil)
	olive.expect(403, "POST", "/teams/"+chen+"/institution", map[string]any{"institution": "i-x"}, nil)
	if p := dan.team(chen); p.Members != nil {
		t.Error("another person sees the members")
	}

	// A lead makes another; that one decides.
	mei.post("/teams/"+chen+"/lead", map[string]any{"member": oliveID, "lead": true})
	dan.post("/teams/"+chen+"/ask", map[string]any{"note": ""})
	dan.post("/teams/"+chen+"/ask", map[string]any{"withdraw": true})
	dan.expect(404, "POST", "/teams/"+chen+"/ask", map[string]any{"withdraw": true}, nil)
	dan.post("/teams/"+chen+"/ask", map[string]any{"note": ""})
	r := (*olive.team(chen).Requests)[0]
	olive.post("/teams/"+chen+"/decide", map[string]any{"request": r.ID, "accept": false})
	if dan.team(chen).Team.Member {
		t.Error("dan joined")
	}
	// Leaving, and removal by staff.
	join(dan, olive, chen)
	var danID int64
	for _, m := range *mei.team(chen).Members {
		if m.Person.Name == "dan" {
			danID = m.ID
		}
	}
	stan.post("/teams/"+chen+"/remove", map[string]any{"member": danID})
	mei.expect(404, "POST", "/teams/"+chen+"/remove", map[string]any{"member": danID}, nil)
	olive.post("/teams/"+chen+"/leave", struct{}{})
	if olive.team(chen).Members != nil {
		t.Error("who left still sees the members")
	}

	for _, e := range []store.Event{store.TeamAsked, store.TeamWithdrawn,
		store.TeamJoined, store.TeamDeclined, store.TeamLeft, store.TeamRemoved, store.TeamLead} {
		if len(f.audit(store.AuditFilter{Events: []string{e.Name}})) == 0 {
			t.Errorf("no %s", e.Name)
		}
	}
	refused := f.audit(store.AuditFilter{Events: []string{store.AccessRefused.Name}})
	if len(refused) < 4 {
		t.Errorf("%d refusals", len(refused))
	}
}

func TestMachineTeamRules(t *testing.T) {
	f := newFleet(t)
	mei, olive, dan, stan := f.signIn("mei"), f.owner(), f.signIn("dan"), f.staff()
	chen, other := mei.createTeam("Chen Lab"), mei.createTeam("Other")
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": true})
	stan.post("/teams/"+other+"/visible", map[string]any{"visible": true})
	spark := mustHost(f, f.joined(olive, "spark")).ID
	path := "/machines/" + spark + "/team"
	team := func() string {
		m, err := f.srv.store.MachineTeam(t.Context(), spark)
		if err != nil {
			t.Fatal(err)
		}
		return m.TeamID
	}

	dan.expect(404, "POST", path, map[string]any{"team": chen}, nil) // not the owner
	olive.expect(404, "POST", path, map[string]any{"team": "t-none"}, nil)
	olive.expect(409, "POST", path, map[string]any{"team": chen}, nil) // not a member
	stan.expect(409, "POST", path, map[string]any{"team": chen}, nil)  // nor for staff
	join(olive, mei, chen)
	join(olive, mei, other)
	olive.post(path, map[string]any{"team": chen})
	if team() != chen {
		t.Fatal(team())
	}
	var info webMachineTeamInfo
	olive.get(path, &info)
	if info.Team == nil || info.Team.ID != chen || info.NextChange == nil || len(info.Choices) != 2 || info.Choices[0].Lead {
		t.Errorf("%+v", info)
	}
	stan.get(path, &info) // staff see the owner's choices
	if len(info.Choices) != 2 {
		t.Errorf("%+v", info)
	}
	dan.expect(404, "GET", path, nil, nil)
	text := olive.expect(409, "POST", path, map[string]any{"team": other}, nil)
	if !strings.Contains(text, "too_soon") {
		t.Error(text)
	}
	olive.expect(409, "POST", path, map[string]any{"team": ""}, nil)
	stan.post(path, map[string]any{"team": other}) // staff at any time
	if team() != other {
		t.Fatal(team())
	}
	if p := mei.team(other); p.Team.Machines != 1 || (*p.Members)[1].Machines != 1 {
		t.Errorf("%+v", p)
	}
	// Leaving the team stops the machine counting.
	olive.post("/teams/"+other+"/leave", struct{}{})
	if team() != "" {
		t.Error(team())
	}
	if e := f.audit(store.AuditFilter{Events: []string{store.MachineTeamChanged.Name}}); len(e) != 2 || e[0].HostID != spark {
		t.Errorf("%+v", e)
	}
}

func TestInstitutionRules(t *testing.T) {
	f := newFleet(t)
	mei, olive, ana, gina, dan, stan := f.signIn("mei"), f.signIn("olive"), f.signIn("ana"), f.signIn("gina", "uw-admins"), f.signIn("dan"), f.staff()
	chen := mei.createTeam("Chen Lab")
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": true})
	join(olive, mei, chen)

	body := map[string]any{"title": "UW", "people": []string{ana.who.Principal}, "groups": []string{"uw-admins"}}
	mei.expect(403, "POST", "/institutions", body, nil)
	stan.expect(404, "POST", "/institutions", map[string]any{"title": "X", "people": []string{"https://idp.example.org,nobody"}}, nil)
	stan.expect(422, "POST", "/institutions", map[string]any{"title": "X", "groups": []string{" "}}, nil)
	var made struct{ Institution webRef }
	stan.expect(200, "POST", "/institutions", body, &made)
	uw := made.Institution.ID
	stan.expect(409, "POST", "/institutions", body, nil)

	type instPage struct {
		Institution webInstitution
		Teams       []webTeam
		Requests    *[]webInstitutionAsk
		Admins      *webAdmins
	}
	page := func(p *browser) instPage {
		t.Helper()
		var out instPage
		p.get("/institutions/"+uw, &out)
		return out
	}
	if p := page(dan); p.Requests != nil || p.Admins != nil || p.Institution.Admin {
		t.Errorf("an outsider: %+v", p)
	}
	if p := page(gina); p.Requests == nil || !p.Institution.Admin || p.Admins.People[0] != (webPerson{Name: "ana"}) {
		t.Errorf("an admin by group: %+v", p)
	}

	// Only a lead asks; only an admin or staff decides.
	olive.expect(403, "POST", "/teams/"+chen+"/institution", map[string]any{"institution": uw}, nil)
	mei.expect(404, "POST", "/teams/"+chen+"/institution", map[string]any{"institution": "i-none"}, nil)
	mei.post("/teams/"+chen+"/institution", map[string]any{"institution": uw, "note": "biology"})
	if p := mei.team(chen); p.InstitutionRequest == nil || p.InstitutionRequest.Institution.ID != uw || p.InstitutionRequest.Note != "biology" {
		t.Errorf("%+v", p.InstitutionRequest)
	}
	if p := olive.team(chen); p.InstitutionRequest != nil {
		t.Error("a member who is not a lead sees the request")
	}
	dan.expect(403, "POST", "/institutions/"+uw+"/decide", map[string]any{"team": chen, "accept": true}, nil)
	mei.expect(403, "POST", "/institutions/"+uw+"/decide", map[string]any{"team": chen, "accept": true}, nil)
	if p := page(ana); len(*p.Requests) != 1 || (*p.Requests)[0].Team.ID != chen || (*p.Requests)[0].AskedBy != (webPerson{Name: "mei"}) {
		t.Errorf("%+v", p.Requests)
	}
	gina.post("/institutions/"+uw+"/decide", map[string]any{"team": chen, "accept": true})
	if p := dan.team(chen); p.Team.Institution == nil || p.Team.Institution.ID != uw {
		t.Errorf("anybody sees the institution: %+v", p.Team)
	}
	if p := page(dan); len(p.Teams) != 1 || p.Institution.Teams != 1 {
		t.Errorf("%+v", p)
	}
	mei.expect(409, "POST", "/teams/"+chen+"/institution", map[string]any{"institution": uw}, nil)

	// Admins remove a team; leads take it out; only staff change admins.
	dan.expect(403, "POST", "/institutions/"+uw+"/remove", map[string]any{"team": chen}, nil)
	ana.post("/institutions/"+uw+"/remove", map[string]any{"team": chen})
	ana.expect(404, "POST", "/institutions/"+uw+"/remove", map[string]any{"team": chen}, nil)
	mei.expect(409, "POST", "/teams/"+chen+"/institution", map[string]any{"institution": ""}, nil)
	mei.post("/teams/"+chen+"/institution", map[string]any{"institution": uw})
	stan.post("/institutions/"+uw+"/decide", map[string]any{"team": chen, "accept": true})
	mei.post("/teams/"+chen+"/institution", map[string]any{"institution": ""})
	ana.expect(403, "POST", "/institutions/"+uw+"/admins", map[string]any{"people": []string{}}, nil)
	stan.post("/institutions/"+uw+"/admins", map[string]any{"people": []string{}, "groups": []string{}})
	if p := page(gina); p.Institution.Admin {
		t.Error("gina is still an admin")
	}
	var list struct{ Institutions []webInstitution }
	ana.get("/institutions", &list)
	if len(list.Institutions) != 1 || list.Institutions[0].Admin {
		t.Errorf("%+v", list)
	}
}

// fakeSums gives a span the totals of its machine and institution, as
// "host/institution".
type fakeSums map[string]Sum

func (f fakeSums) SumSpans(_ context.Context, spans []store.CountingSpan) ([]Sum, error) {
	out := make([]Sum, len(spans))
	for i, s := range spans {
		out[i] = f[s.HostID+"/"+s.InstitutionID]
	}
	return out, nil
}

func TestTeamBoard(t *testing.T) {
	sums := fakeSums{}
	f := newFleet(t, func(f *fleet) { f.opts.sums = sums })
	mei, olive, stan := f.signIn("mei"), f.owner(), f.staff()
	chen, souza, hidden := mei.createTeam("Chen Lab"), olive.createTeam("Souza group"), olive.createTeam("Hidden")
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": true})
	stan.post("/teams/"+souza+"/visible", map[string]any{"visible": true})
	join(olive, mei, chen)
	a, b, c := mustHost(f, f.joined(olive, "a")).ID, mustHost(f, f.joined(olive, "b")).ID, mustHost(f, f.joined(olive, "c")).ID
	sums[a+"/"], sums[b+"/"], sums[c+"/"] = Sum{GPUSeconds: 3600, CoreSeconds: 7200}, Sum{GPUSeconds: 3 * 3600}, Sum{GPUSeconds: 36000}
	olive.post("/machines/"+a+"/team", map[string]any{"team": chen})
	olive.post("/machines/"+b+"/team", map[string]any{"team": souza})
	olive.post("/machines/"+c+"/team", map[string]any{"team": hidden})

	var made struct{ Institution webRef }
	stan.expect(200, "POST", "/institutions", map[string]any{"title": "UW"}, &made)
	mei.post("/teams/"+chen+"/institution", map[string]any{"institution": made.Institution.ID})
	stan.post("/institutions/"+made.Institution.ID+"/decide", map[string]any{"team": chen, "accept": true})
	// What machine a did while Chen Lab was in UW.
	sums[a+"/"+made.Institution.ID] = Sum{GPUSeconds: 3600}

	type board struct {
		Totals  string
		Entries []webBoardEntry
	}
	get := func(q string) board {
		t.Helper()
		var out board
		olive.get("/leaderboard/teams?"+q, &out)
		return out
	}
	got := get("unit=teams")
	if got.Totals != "ready" || len(got.Entries) != 2 || got.Entries[0].ID != souza || *got.Entries[0].Rank != 1 ||
		*got.Entries[1].GPUHours != 2 || got.Entries[1].Institution == nil {
		raw, _ := json.Marshal(got)
		t.Errorf("by GPU: %s", raw)
	}
	got = get("unit=teams&by=cpu&period=all")
	if got.Entries[0].ID != chen || *got.Entries[0].CoreHours != 2 || *got.Entries[0].Rank != 1 {
		raw, _ := json.Marshal(got)
		t.Errorf("by CPU: %s", raw)
	}
	// An institution adds up the spans of its teams while they were in it.
	got = get("unit=institutions")
	if len(got.Entries) != 1 || *got.Entries[0].GPUHours != 1 || got.Entries[0].Teams != 1 || got.Entries[0].Machines != 1 {
		raw, _ := json.Marshal(got)
		t.Errorf("institutions: %s", raw)
	}
	for _, bad := range []string{"", "unit=people", "unit=teams&by=x", "unit=teams&period=1d"} {
		olive.expect(400, "GET", "/leaderboard/teams?"+bad, nil, nil)
	}
}

// Without the machines' activity, the totals are pending.
func TestTeamBoardPending(t *testing.T) {
	f := newFleet(t)
	mei, stan := f.signIn("mei"), f.staff()
	chen := mei.createTeam("Chen Lab")
	mei.createTeam("Hidden")
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": true})
	var out struct {
		Totals  string
		Entries []map[string]any
	}
	mei.get("/leaderboard/teams?unit=teams", &out)
	if out.Totals != "pending" || len(out.Entries) != 1 || out.Entries[0]["rank"] != nil || out.Entries[0]["gpu_hours"] != nil {
		t.Errorf("%+v", out)
	}
}
