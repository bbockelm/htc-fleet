package server

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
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
	// A team that is not there, a hidden one and a visible one the owner is
	// not in answer alike.
	hidden := mei.createTeam("Hidden")
	none := olive.expect(409, "POST", path, map[string]any{"team": "t-none"}, nil)
	if got := olive.expect(409, "POST", path, map[string]any{"team": hidden}, nil); got != none {
		t.Errorf("a hidden team: %s, not %s", got, none)
	}
	if got := olive.expect(409, "POST", path, map[string]any{"team": chen}, nil); got != none { // not a member
		t.Errorf("a visible team: %s, not %s", got, none)
	}
	stan.expect(409, "POST", path, map[string]any{"team": chen}, nil) // nor for staff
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
	// Each change is on the machine, that of leaving too.
	if e := f.audit(store.AuditFilter{Events: []string{store.MachineTeamChanged.Name}, HostID: spark}); len(e) != 3 {
		t.Errorf("%+v", e)
	}
	// A revoked machine stops counting.
	stan.post("/machines/"+spark+"/team", map[string]any{"team": chen})
	stan.post("/machines/"+spark+"/revoke", struct{}{})
	if team() != "" {
		t.Error("a revoked machine counts:", team())
	}
	olive.expect(409, "POST", path, map[string]any{"team": chen}, nil)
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
	// An admin outside the team is not told who in it asked; staff are.
	if p := page(ana); len(*p.Requests) != 1 || (*p.Requests)[0].Team.ID != chen || (*p.Requests)[0].AskedBy != nil {
		t.Errorf("%+v", p.Requests)
	}
	if p := page(stan); (*p.Requests)[0].AskedBy == nil || (*p.Requests)[0].AskedBy.Principal != mei.who.Principal {
		t.Errorf("staff: %+v", p.Requests)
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

// Staff put a team into an institution at once, when they create it or
// later, and move it from one to another.
func TestStaffPlacesTeam(t *testing.T) {
	f := newFleet(t)
	mei, ana, stan := f.signIn("mei"), f.signIn("ana"), f.staff()
	var made struct{ Institution webRef }
	stan.expect(200, "POST", "/institutions", map[string]any{"title": "UW", "people": []string{ana.who.Principal}}, &made)
	uw := made.Institution.ID
	stan.expect(200, "POST", "/institutions", map[string]any{"title": "Morgridge"}, &made)
	mir := made.Institution.ID

	// Only staff, and only into an institution that there is. Only staff
	// make a team visible as they create it.
	mei.expect(403, "POST", "/teams", map[string]any{"title": "Chen Lab", "institution": uw}, nil)
	mei.expect(403, "POST", "/teams", map[string]any{"title": "Chen Lab", "visible": true}, nil)
	stan.expect(404, "POST", "/teams", map[string]any{"title": "Chen Lab", "institution": "i-none"}, nil)
	if len(stan.teams()) != 0 {
		t.Error("a team was created for an institution that is not there")
	}
	var created struct{ Team webTeam }
	stan.expect(200, "POST", "/teams", map[string]any{"title": "Staff Lab", "institution": uw}, &created)
	if created.Team.Institution == nil || created.Team.Institution.ID != uw || stan.team(created.Team.ID).Team.Institution.ID != uw {
		t.Errorf("created: %+v", created.Team)
	}
	if created.Team.Visible || stan.team(created.Team.ID).Team.Visible {
		t.Error("a team that staff created without visible is visible")
	}
	stan.expect(200, "POST", "/teams", map[string]any{"title": "Open Lab", "institution": mir, "visible": true}, &created)
	if p := stan.team(created.Team.ID).Team; !created.Team.Visible || !p.Visible || p.Institution == nil || p.Institution.ID != mir {
		t.Errorf("created visible: %+v %+v", created.Team, p)
	}
	if p := mei.team(created.Team.ID).Team; !p.Visible {
		t.Errorf("others do not see the visible team: %+v", p)
	}

	chen := mei.createTeam("Chen Lab")
	mei.post("/teams/"+chen+"/institution", map[string]any{"institution": mir})
	mei.expect(403, "POST", "/teams/"+chen+"/place", map[string]any{"institution": uw}, nil)
	stan.expect(422, "POST", "/teams/"+chen+"/place", map[string]any{"institution": ""}, nil)
	stan.expect(404, "POST", "/teams/"+chen+"/place", map[string]any{"institution": "i-none"}, nil)
	stan.expect(404, "POST", "/teams/t-none/place", map[string]any{"institution": uw}, nil)
	stan.post("/teams/"+chen+"/place", map[string]any{"institution": uw})
	if p := mei.team(chen); p.Team.Institution == nil || p.Team.Institution.ID != uw || p.InstitutionRequest != nil {
		t.Errorf("placed: %+v %+v", p.Team, p.InstitutionRequest)
	}
	stan.post("/teams/"+chen+"/place", map[string]any{"institution": mir})
	if p := mei.team(chen); p.Team.Institution == nil || p.Team.Institution.ID != mir {
		t.Errorf("moved: %+v", p.Team)
	}
	var page struct{ Requests *[]webInstitutionAsk }
	stan.get("/institutions/"+mir, &page)
	if page.Requests == nil || len(*page.Requests) != 0 {
		t.Errorf("requests %+v", page.Requests)
	}
}

func TestTeamBoard(t *testing.T) { synctest.Test(t, testTeamBoard) }

func testTeamBoard(t *testing.T) {
	f := newFleet(t)
	mei, olive, stan := f.signIn("mei"), f.owner(), f.staff()
	chen, souza, hidden := mei.createTeam("Chen Lab"), olive.createTeam("Souza group"), olive.createTeam("Hidden")
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": true})
	stan.post("/teams/"+souza+"/visible", map[string]any{"visible": true})
	join(olive, mei, chen)
	a, b, c := f.joined(olive, "a"), f.joined(olive, "b"), f.joined(olive, "c")
	for h, team := range map[*testhost.Host]string{a: chen, b: souza, c: hidden} {
		olive.post("/machines/"+h.Token.HostID+"/team", map[string]any{"team": team})
	}
	var made struct{ Institution webRef }
	stan.expect(200, "POST", "/institutions", map[string]any{"title": "UW"}, &made)
	// works has a host run jobs for the last hour, on gpu GPUs and cores
	// cores; as many jobs end as there are cores.
	sent := map[*testhost.Host]int64{}
	works := func(h *testhost.Host, gpu, cores int64) {
		t.Helper()
		end := time.Now()
		records := []api.ActivityRecord{
			{Interval: &api.ActivityInterval{Start: end.Add(-30 * time.Minute), End: end, State: api.ActivityWorking}},
			{Interval: &api.ActivityInterval{Start: end.Add(-time.Hour), End: end.Add(-30 * time.Minute), State: api.ActivityReady}},
			{Hour: &api.ActivityHour{Start: end.Add(-time.Hour).Truncate(time.Hour), Source: "a", GPUSeconds: gpu * 3600, CPUCoreSeconds: cores * 3600, JobsDone: cores}},
		}
		slices.Reverse(records[:2])
		if err := h.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := h.SendActivity(t.Context(), api.ActivityBatch{StreamID: "s", First: sent[h] + 1, Records: records}); err != nil {
			t.Fatal(err)
		}
		sent[h] += int64(len(records))
	}
	time.Sleep(time.Hour)
	works(a, 1, 2)
	works(b, 1, 0)
	works(c, 1, 9)
	// What machine a does from now on, it does while Chen Lab is in UW.
	mei.post("/teams/"+chen+"/institution", map[string]any{"institution": made.Institution.ID})
	stan.post("/institutions/"+made.Institution.ID+"/decide", map[string]any{"team": chen, "accept": true})
	time.Sleep(time.Hour)
	works(a, 0, 3)
	works(b, 1, 0)

	get := func(p *browser, q string) []webBoardEntry {
		t.Helper()
		var out struct{ Entries []webBoardEntry }
		p.get("/leaderboard/teams?"+q, &out)
		return out.Entries
	}
	show := func(entries []webBoardEntry) string {
		var out []string
		for _, e := range entries {
			rank := 0
			if e.Rank != nil {
				rank = *e.Rank
			}
			out = append(out, fmt.Sprintf("%d %s: %g GPU %g core %g of %g h, %d jobs, %d machines, mine %v", rank, e.Title, e.GPUHours, e.CoreHours, e.Hours,
				e.OfferedHours, e.Jobs, e.Machines, e.Mine))
		}
		return strings.Join(out, "; ")
	}
	want := func(name string, p *browser, q, want string) []webBoardEntry {
		t.Helper()
		got := get(p, q)
		if s := show(got); s != want {
			t.Errorf("%s:\n got %s\nwant %s", name, s, want)
		}
		return got
	}
	got := want("by GPU", olive, "unit=teams",
		"1 Souza group: 2 GPU 0 core 1 of 2 h, 0 jobs, 1 machines, mine true; 2 Chen Lab: 1 GPU 5 core 1 of 2 h, 5 jobs, 1 machines, mine true")
	if got[1].Institution == nil || !got[1].GPUs || !slices.Equal(got[1].Products, []string{"Test Machine"}) {
		t.Errorf("%+v", got[1])
	}
	want("by CPU", mei, "unit=teams&by=cpu&period=all",
		"1 Chen Lab: 1 GPU 5 core 1 of 2 h, 5 jobs, 1 machines, mine true; 2 Souza group: 2 GPU 0 core 1 of 2 h, 0 jobs, 1 machines, mine false")
	want("staff", stan, "unit=teams&by=cpu", "1 Chen Lab: 1 GPU 5 core 1 of 2 h, 5 jobs, 1 machines, mine false; "+
		"2 Souza group: 2 GPU 0 core 1 of 2 h, 0 jobs, 1 machines, mine false; 0 Hidden: 1 GPU 9 core 0.5 of 1 h, 9 jobs, 1 machines, mine false")
	// An institution adds up what its visible teams did while they were in
	// it; a hidden team in it counts for nothing.
	olive.post("/teams/"+hidden+"/institution", map[string]any{"institution": made.Institution.ID})
	stan.post("/institutions/"+made.Institution.ID+"/decide", map[string]any{"team": hidden, "accept": true})
	time.Sleep(time.Hour)
	works(c, 1, 1)
	for _, p := range []*browser{olive, stan} {
		got = want("institutions", p, "unit=institutions", fmt.Sprintf("1 UW: 0 GPU 3 core 0.5 of 1 h, 3 jobs, 1 machines, mine %v", p == olive))
		if got[0].Teams != 1 {
			t.Errorf("%d teams", got[0].Teams)
		}
	}
	// A team that staff hide takes what it did off the board.
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": false})
	want("institutions, once hidden", olive, "unit=institutions", "1 UW: 0 GPU 0 core 0 of 0 h, 0 jobs, 0 machines, mine false")
	want("teams, once hidden", olive, "unit=teams", "1 Souza group: 2 GPU 0 core 1 of 2 h, 0 jobs, 1 machines, mine true")
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": true})
	for _, bad := range []string{"", "unit=people", "unit=teams&by=x", "unit=teams&period=1d"} {
		olive.expect(400, "GET", "/leaderboard/teams?"+bad, nil, nil)
	}
}

func TestRankBoard(t *testing.T) {
	type entry struct {
		name      string
		gpu, core float64
		out       bool
		rank      *int
	}
	entries := []entry{{name: "c", gpu: 1, core: 5}, {name: "out", gpu: 9, out: true}, {name: "b", gpu: 2}, {name: "a", gpu: 2}, {name: "d"}}
	rankBoard(entries, "gpu", func(e *entry) ranked {
		return ranked{webContribution{GPUHours: e.gpu, CoreHours: e.core}, e.name, e.out, &e.rank}
	})
	var got []string
	for _, e := range entries {
		rank := "-"
		if e.rank != nil {
			rank = fmt.Sprint(*e.rank)
		}
		got = append(got, rank+e.name)
	}
	if s := strings.Join(got, " "); s != "1a 1b 3c 4d -out" {
		t.Error(s)
	}
}

// Titles are taken among visible teams only, and among one creator's hidden
// teams; titles that look alike are the same.
func TestTeamTitles(t *testing.T) {
	f := newFleet(t)
	mei, olive, dan, stan := f.signIn("mei"), f.signIn("olive"), f.signIn("dan"), f.staff()
	chen := mei.createTeam("Chen Lab")
	// Another's hidden team neither shows nor reserves its title.
	theirs := olive.createTeam("Chen Lab")
	olive.expect(409, "POST", "/teams", map[string]any{"title": "chen  LAB"}, nil) // her own
	for _, bad := range []string{"Chen\u3164Lab", "\u3164", "\u2800\u2800", "Lab\u200b", "\u115f\u1160", "...", "a\u00a0b"} {
		mei.expect(422, "POST", "/teams", map[string]any{"title": bad}, nil)
	}

	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": true})
	for _, same := range []string{"Chen Lab", "CHEN   lab", "\u0421hen L\u0430b", "Chen \u0399ab", "Ch\u0435n Lab"} {
		dan.expect(409, "POST", "/teams", map[string]any{"title": same}, nil)
	}
	dan.createTeam("Chen Labs")

	// Staff see what keeps a team from being made visible.
	var page struct{ Lookalikes []webRef }
	stan.get("/teams/"+theirs, &page)
	if len(page.Lookalikes) != 1 || page.Lookalikes[0].ID != chen {
		t.Errorf("%+v", page)
	}
	var mine struct{ Lookalikes *[]webRef }
	olive.get("/teams/"+theirs, &mine)
	if mine.Lookalikes != nil {
		t.Error("a lead is told of lookalikes")
	}
	text := stan.expect(409, "POST", "/teams/"+theirs+"/visible", map[string]any{"visible": true}, nil)
	if !strings.Contains(text, "title_taken") {
		t.Error(text)
	}

	// Staff rename and delete teams.
	mei.expect(403, "POST", "/teams/"+theirs+"/rename", map[string]any{"title": "Souza group"}, nil)
	// dan's "Chen Labs" is hidden: its title is free.
	stan.post("/teams/"+chen+"/rename", map[string]any{"title": "chen labs"})
	stan.post("/teams/"+chen+"/rename", map[string]any{"title": "Chen Lab"})
	stan.post("/teams/"+theirs+"/rename", map[string]any{"title": "Souza group"})
	stan.post("/teams/"+theirs+"/visible", map[string]any{"visible": true})
	stan.expect(409, "POST", "/teams/"+chen+"/rename", map[string]any{"title": "souza GROUP"}, nil)
	stan.expect(422, "POST", "/teams/"+chen+"/rename", map[string]any{"title": "\u3164"}, nil)
	stan.post("/teams/"+chen+"/delete", struct{}{})
	mei.expect(404, "GET", "/teams/"+chen, nil, nil)
	stan.expect(404, "POST", "/teams/"+chen+"/delete", struct{}{}, nil)
	dan.createTeam("Chen Lab") // free again

	// Institutions too.
	var made struct{ Institution webRef }
	stan.expect(200, "POST", "/institutions", map[string]any{"title": "UW"}, &made)
	stan.expect(409, "POST", "/institutions", map[string]any{"title": "U\u051c"}, nil)
	uw := made.Institution.ID
	olive.post("/teams/"+theirs+"/institution", map[string]any{"institution": uw})
	stan.post("/institutions/"+uw+"/decide", map[string]any{"team": theirs, "accept": true})
	stan.post("/institutions/"+uw+"/rename", map[string]any{"title": "UW-Madison"})
	if x := olive.team(theirs).Team.Institution; x == nil || x.Title != "UW-Madison" {
		t.Errorf("%+v", x)
	}
	stan.post("/institutions/"+uw+"/delete", struct{}{})
	if x := olive.team(theirs).Team.Institution; x != nil {
		t.Errorf("in a deleted institution: %+v", x)
	}
	stan.expect(404, "GET", "/institutions/"+uw, nil, nil)
	for _, e := range []store.Event{store.TeamRenamed, store.TeamDeleted, store.InstitutionRenamed, store.InstitutionDeleted} {
		if len(f.audit(store.AuditFilter{Events: []string{e.Name}})) == 0 {
			t.Errorf("no %s", e.Name)
		}
	}
}

// A team with members always has a lead; a hidden team nobody is in goes.
func TestLastLead(t *testing.T) {
	f := newFleet(t)
	mei, olive, stan := f.signIn("mei"), f.signIn("olive"), f.staff()
	chen := mei.createTeam("Chen Lab")
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": true})
	join(olive, mei, chen)
	members := *mei.team(chen).Members
	meiID, oliveID := members[0].ID, members[1].ID

	for _, try := range []struct {
		p    *browser
		path string
		body any
	}{
		{mei, "/leave", struct{}{}},
		{mei, "/lead", map[string]any{"member": meiID, "lead": false}},
		{mei, "/remove", map[string]any{"member": meiID}},
		{stan, "/lead", map[string]any{"member": meiID, "lead": false}},
	} {
		if text := try.p.expect(409, "POST", "/teams/"+chen+try.path, try.body, nil); !strings.Contains(text, "last_lead") {
			t.Errorf("%s: %s", try.path, text)
		}
	}
	mei.post("/teams/"+chen+"/lead", map[string]any{"member": oliveID, "lead": true})
	mei.post("/teams/"+chen+"/leave", struct{}{})
	// The last one out of a visible team leaves it be, for staff.
	olive.post("/teams/"+chen+"/leave", struct{}{})
	if x, ok := stan.teams()[chen]; !ok || x.Machines != 0 {
		t.Errorf("%+v", x)
	}

	// A hidden team that its only member leaves is deleted.
	solo := olive.createTeam("Solo")
	olive.post("/teams/"+solo+"/leave", struct{}{})
	stan.expect(404, "GET", "/teams/"+solo, nil, nil)
	olive.createTeam("Solo")
}

// Requests: one's own is withdrawn whatever became of the team; asking is
// limited, and asking again the same changes nothing.
func TestTeamRequests(t *testing.T) {
	f := newFleet(t)
	mei, dan, eve, stan := f.signIn("mei"), f.signIn("dan"), f.signIn("eve"), f.staff()
	chen := mei.createTeam("Chen Lab")
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": true})

	dan.post("/teams/"+chen+"/ask", map[string]any{"note": "hi"})
	asked := func() int { return len(f.audit(store.AuditFilter{Events: []string{store.TeamAsked.Name}})) }
	before := asked()
	dan.post("/teams/"+chen+"/ask", map[string]any{"note": "hi"})
	if asked() != before {
		t.Error("asking again the same was noted")
	}

	// Hidden since: who asked still sees it, and withdraws.
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": false})
	if p := dan.team(chen); !p.Team.Asked || p.Members != nil {
		t.Errorf("%+v", p)
	}
	if x, ok := dan.teams()[chen]; !ok || !x.Asked {
		t.Errorf("%+v", x)
	}
	// Somebody else: the same answer as for a team that is not there.
	none := eve.expect(404, "POST", "/teams/t-none/ask", map[string]any{"withdraw": true}, nil)
	if got := eve.expect(404, "POST", "/teams/"+chen+"/ask", map[string]any{"withdraw": true}, nil); got != none {
		t.Errorf("%s, not %s", got, none)
	}
	eve.expect(404, "GET", "/teams/"+chen, nil, nil)
	dan.post("/teams/"+chen+"/ask", map[string]any{"withdraw": true})
	dan.expect(404, "GET", "/teams/"+chen, nil, nil)

	// At most MaxAsksPerDay asks, of teams and institutions together.
	stan.post("/teams/"+chen+"/visible", map[string]any{"visible": true})
	n := 0
	for i := range store.MaxAsksPerDay {
		if code, _ := eve.request("POST", webPrefix+"/teams/"+chen+"/ask", map[string]any{"note": fmt.Sprint(i)}); code == 200 {
			n++
		}
	}
	if n != store.MaxAsksPerDay {
		t.Errorf("%d asks", n)
	}
	if text := eve.expect(429, "POST", "/teams/"+chen+"/ask", map[string]any{"note": "more"}, nil); !strings.Contains(text, "too_many_asks") {
		t.Error(text)
	}
	eve.post("/teams/"+chen+"/ask", map[string]any{"note": fmt.Sprint(store.MaxAsksPerDay - 1)}) // the same: not an ask

	// A lead withdraws the team's request to join an institution.
	var made struct{ Institution webRef }
	stan.expect(200, "POST", "/institutions", map[string]any{"title": "UW"}, &made)
	mei.post("/teams/"+chen+"/institution", map[string]any{"institution": made.Institution.ID})
	dan.expect(403, "POST", "/teams/"+chen+"/institution", map[string]any{"withdraw": true}, nil)
	mei.post("/teams/"+chen+"/institution", map[string]any{"withdraw": true})
	if p := mei.team(chen); p.InstitutionRequest != nil {
		t.Errorf("%+v", p.InstitutionRequest)
	}
	mei.expect(404, "POST", "/teams/"+chen+"/institution", map[string]any{"withdraw": true}, nil)
	if len(f.audit(store.AuditFilter{Events: []string{store.InstitutionWithdrawn.Name}})) != 1 {
		t.Error("no withdrawal noted")
	}
}

// Admin groups are kept whole, and matched whole.
func TestInstitutionAdminGroups(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	long := strings.Repeat("g", maxAdminGroup+1)
	stan.expect(422, "POST", "/institutions", map[string]any{"title": "UW", "groups": []string{long}}, nil)
	stan.expect(200, "POST", "/institutions", map[string]any{"title": "UW", "groups": []string{long[:maxAdminGroup]}}, nil)
	// A group cut short at sign-in matches no admin group.
	gus := f.signIn("gus", strings.Repeat("g", maxField+10))
	var list struct{ Institutions []webInstitution }
	gus.get("/institutions", &list)
	if len(list.Institutions) != 1 || list.Institutions[0].Admin {
		t.Errorf("%+v", list)
	}
}
