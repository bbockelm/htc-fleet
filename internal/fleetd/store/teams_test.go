package store

import (
	"errors"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/release"
)

// ownedHost registers a machine that a owns.
func (x *timed) ownedHost(a Actor, label string) string {
	x.t.Helper()
	key, err := release.GenerateKey()
	noErr(x.t, err)
	h, err := x.Register(x.t.Context(), a, key.PublicKey(), label, "p")
	noErr(x.t, err)
	return h.ID
}

// sameSpan compares spans, whatever the time zone of their times.
func sameSpan(a, b CountingSpan) bool {
	return a.HostID == b.HostID && a.TeamID == b.TeamID && a.InstitutionID == b.InstitutionID && a.From.Equal(b.From) && a.To.Equal(b.To)
}

func (x *timed) signedIn(a Actor) Actor {
	x.t.Helper()
	_, err := x.CreateSession(x.t.Context(), a, nil, Sent{})
	noErr(x.t, err)
	return a
}

func TestCreateTeam(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	mei := x.signedIn(Actor{Principal: "i,mei", Name: "Mei"})
	team, err := x.CreateTeam(ctx, mei, "Chen Lab")
	noErr(t, err)
	got, err := x.Team(ctx, team.ID)
	if err != nil || got.Title != "Chen Lab" || got.Visible || got.InstitutionID != "" || got.CreatedBy.Principal != "i,mei" {
		t.Errorf("%+v %v", got, err)
	}
	if m, err := x.Memberships(ctx, "i,mei"); err != nil || len(m) != 1 || !m[team.ID] {
		t.Errorf("the creator leads it: %v %v", m, err)
	}
	// Titles differ by more than case and spacing.
	if _, err := x.CreateTeam(ctx, mei, "  chen   LAB "); !errors.Is(err, ErrNameTaken) {
		t.Errorf("same title: %v", err)
	}
	// At most MaxHiddenTeams that are not visible yet.
	for i := 1; i < MaxHiddenTeams; i++ {
		_, err := x.CreateTeam(ctx, mei, "Team "+string(rune('A'+i)))
		noErr(t, err)
	}
	if _, err := x.CreateTeam(ctx, mei, "One more"); !errors.Is(err, ErrTooMany) {
		t.Errorf("too many hidden: %v", err)
	}
	stan := Actor{Principal: "i,stan", Name: "Stan"}
	noErr(t, x.SetTeamVisible(ctx, stan, team.ID, true))
	noErr(t, x.SetTeamVisible(ctx, stan, team.ID, true)) // no change, no entry
	if _, err := x.CreateTeam(ctx, mei, "One more"); err != nil {
		t.Errorf("after one is visible: %v", err)
	}
	if len(x.audited(TeamShown)) != 1 || len(x.audited(TeamCreated)) != MaxHiddenTeams+1 {
		t.Error("audit")
	}
	if err := x.SetTeamVisible(ctx, stan, "t-none", true); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
}

func TestTeamMembership(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	mei := x.signedIn(Actor{Principal: "i,mei", Name: "Mei"})
	olive := x.signedIn(Actor{Principal: "i,olive", Name: "Olive"})
	team, err := x.CreateTeam(ctx, mei, "Chen Lab")
	noErr(t, err)

	if err := x.AskToJoin(ctx, mei, team.ID, ""); !errors.Is(err, ErrMember) {
		t.Errorf("a member asks: %v", err)
	}
	noErr(t, x.AskToJoin(ctx, olive, team.ID, "first"))
	noErr(t, x.AskToJoin(ctx, olive, team.ID, "second")) // replaces the note
	reqs, err := x.TeamRequests(ctx, team.ID)
	if err != nil || len(reqs) != 1 || reqs[0].Note != "second" || reqs[0].Principal != "i,olive" {
		t.Fatalf("%+v %v", reqs, err)
	}
	if err := x.DecideTeamRequest(ctx, mei, "t-other", reqs[0].ID, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("another team's request: %v", err)
	}
	noErr(t, x.DecideTeamRequest(ctx, mei, team.ID, reqs[0].ID, true))
	if err := x.DecideTeamRequest(ctx, mei, team.ID, reqs[0].ID, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("twice: %v", err)
	}
	members, err := x.TeamMembers(ctx, team.ID)
	if err != nil || len(members) != 2 || !members[0].Lead || members[1].Principal != "i,olive" || members[1].Lead {
		t.Fatalf("%+v %v", members, err)
	}
	noErr(t, x.SetTeamLead(ctx, mei, team.ID, members[1].ID, true))
	if m, _ := x.Memberships(ctx, "i,olive"); !m[team.ID] {
		t.Error("olive leads")
	}
	if len(x.audited(TeamLead)) != 1 || fields(t, x.audited(TeamJoined)[0])["Person"] != "i,olive" {
		t.Error("audit")
	}

	// Declining, withdrawing.
	dan := x.signedIn(Actor{Principal: "i,dan", Name: "Dan"})
	noErr(t, x.AskToJoin(ctx, dan, team.ID, ""))
	reqs, _ = x.TeamRequests(ctx, team.ID)
	noErr(t, x.DecideTeamRequest(ctx, olive, team.ID, reqs[0].ID, false))
	if m, _ := x.Memberships(ctx, "i,dan"); len(m) != 0 {
		t.Error("dan joined")
	}
	noErr(t, x.AskToJoin(ctx, dan, team.ID, ""))
	noErr(t, x.WithdrawRequest(ctx, dan, team.ID))
	if err := x.WithdrawRequest(ctx, dan, team.ID); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}

	noErr(t, x.LeaveTeam(ctx, olive, team.ID))
	if err := x.LeaveTeam(ctx, olive, team.ID); !errors.Is(err, ErrNotMember) {
		t.Errorf("leaving twice: %v", err)
	}
	if err := x.RemoveTeamMember(ctx, mei, team.ID, members[1].ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("removing who left: %v", err)
	}

	// Members, requesters and admins keep their names; others lose them.
	x.at = x.at.Add(1000 * time.Hour)
	keep := Lifetimes{SessionIdle: time.Hour, Session: time.Hour, Approval: time.Hour, RoutineAudit: time.Hour, Trail: time.Hour, People: time.Hour}
	noErr(t, x.Prune(ctx, keep))
	p, err := x.People(ctx, []string{"i,mei", "i,olive", "i,dan"})
	if err != nil || p["i,mei"] == nil || p["i,olive"] != nil || p["i,dan"] != nil {
		t.Errorf("%v %v", p, err)
	}
}

func TestMachineTeam(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	mei := x.signedIn(Actor{Principal: "i,mei", Name: "Mei"})
	olive := x.signedIn(Actor{Principal: "i,olive", Name: "Olive"})
	chen, err := x.CreateTeam(ctx, mei, "Chen Lab")
	noErr(t, err)
	mine, err := x.CreateTeam(ctx, olive, "Olive's")
	noErr(t, err)
	spark := x.ownedHost(olive, "spark")
	week := 7 * 24 * time.Hour

	if err := x.SetMachineTeam(ctx, olive, spark, chen.ID, week, false); !errors.Is(err, ErrNotMember) {
		t.Errorf("not a member: %v", err)
	}
	// A team that is not there is one the owner is not in.
	if err := x.SetMachineTeam(ctx, olive, spark, "t-none", week, false); !errors.Is(err, ErrNotMember) {
		t.Errorf("no team: %v", err)
	}
	t0 := x.at
	noErr(t, x.SetMachineTeam(ctx, olive, spark, mine.ID, week, false))
	noErr(t, x.SetMachineTeam(ctx, olive, spark, mine.ID, week, false)) // no change
	noErr(t, x.AskToJoin(ctx, olive, chen.ID, ""))
	reqs, _ := x.TeamRequests(ctx, chen.ID)
	noErr(t, x.DecideTeamRequest(ctx, mei, chen.ID, reqs[0].ID, true))

	x.at = t0.Add(24 * time.Hour)
	var soon *TooSoonError
	if err := x.SetMachineTeam(ctx, olive, spark, chen.ID, week, false); !errors.As(err, &soon) || !soon.Until.Equal(t0.Add(week)) {
		t.Fatalf("within a week: %v", err)
	}
	if err := x.SetMachineTeam(ctx, olive, spark, "", week, false); !errors.As(err, &soon) {
		t.Errorf("none within a week: %v", err)
	}
	t1 := x.at
	noErr(t, x.SetMachineTeam(ctx, Actor{Principal: "i,stan"}, spark, chen.ID, week, true)) // staff, at any time
	if m, err := x.MachineTeam(ctx, spark); err != nil || m.TeamID != chen.ID || !m.Since.Equal(t1) {
		t.Errorf("%+v %v", m, err)
	}
	if got, _ := x.Team(ctx, chen.ID); got.Machines != 1 {
		t.Errorf("machines: %d", got.Machines)
	}
	if members, _ := x.TeamMembers(ctx, chen.ID); members[1].Machines != 1 {
		t.Errorf("%+v", members[1])
	}
	changed := x.audited(MachineTeamChanged)
	if len(changed) != 2 || changed[0].HostID != spark || fields(t, changed[0])["Previous"] != mine.ID {
		t.Errorf("%+v", changed)
	}

	// Leaving the team stops the machine counting, from then.
	x.at = t1.Add(time.Hour)
	noErr(t, x.LeaveTeam(ctx, olive, chen.ID))
	if m, _ := x.MachineTeam(ctx, spark); m.TeamID != "" || !m.ChangedAt.Equal(t1) {
		t.Errorf("after leaving: %+v", m)
	}
	spans, err := x.CountingSpans(ctx, t0, x.at.Add(time.Hour))
	if err != nil || len(spans) != 2 ||
		!sameSpan(spans[0], CountingSpan{HostID: spark, TeamID: mine.ID, From: t0, To: t1}) ||
		!sameSpan(spans[1], CountingSpan{HostID: spark, TeamID: chen.ID, From: t1, To: t1.Add(time.Hour)}) {
		t.Errorf("%+v %v", spans, err)
	}
	if m, _ := x.MachineTeams(ctx, "i,olive"); len(m) != 1 || m[spark].TeamID != "" {
		t.Errorf("%+v", m)
	}
}

func TestInstitutions(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	stan := Actor{Principal: "i,stan", Name: "Stan"}
	ana := x.signedIn(Actor{Principal: "i,ana", Name: "Ana"})
	mei := x.signedIn(Actor{Principal: "i,mei", Name: "Mei"})

	if _, err := x.CreateInstitution(ctx, stan, "UW", []string{"i,nobody"}, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("an admin who never signed in: %v", err)
	}
	uw, err := x.CreateInstitution(ctx, stan, "UW", []string{ana.Principal}, []string{"uw-admins"})
	noErr(t, err)
	if _, err := x.CreateInstitution(ctx, stan, "uw", nil, nil); !errors.Is(err, ErrNameTaken) {
		t.Errorf("same title: %v", err)
	}
	mir, err := x.CreateInstitution(ctx, stan, "Morgridge", nil, []string{"mir"})
	noErr(t, err)
	got, err := x.Institution(ctx, uw.ID)
	if err != nil || len(got.People) != 1 || len(got.Groups) != 1 || !got.IsAdmin("i,ana", nil) || !got.IsAdmin("i,x", []string{"a", "uw-admins"}) ||
		got.IsAdmin("i,mei", []string{"mir"}) {
		t.Errorf("%+v %v", got, err)
	}
	noErr(t, x.SetInstitutionAdmins(ctx, stan, mir.ID, []string{mei.Principal}, nil))
	if got, _ := x.Institution(ctx, mir.ID); len(got.People) != 1 || len(got.Groups) != 0 {
		t.Errorf("%+v", got)
	}

	team, err := x.CreateTeam(ctx, mei, "Chen Lab")
	noErr(t, err)
	spark := x.ownedHost(mei, "spark")
	t0 := x.at
	noErr(t, x.SetMachineTeam(ctx, mei, spark, team.ID, 0, false))

	noErr(t, x.AskInstitution(ctx, mei, team.ID, mir.ID, ""))
	noErr(t, x.AskInstitution(ctx, mei, team.ID, uw.ID, "biology")) // replaces it
	if r, _ := x.InstitutionRequests(ctx, mir.ID); len(r) != 0 {
		t.Errorf("%+v", r)
	}
	if err := x.DecideInstitutionRequest(ctx, ana, mir.ID, team.ID, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("another institution decides: %v", err)
	}
	x.at = t0.Add(time.Hour)
	t1 := x.at
	noErr(t, x.DecideInstitutionRequest(ctx, ana, uw.ID, team.ID, true))
	if got, _ := x.Team(ctx, team.ID); got.InstitutionID != uw.ID {
		t.Errorf("%+v", got)
	}
	if err := x.AskInstitution(ctx, mei, team.ID, mir.ID, ""); !errors.Is(err, ErrInstituted) {
		t.Errorf("already in one: %v", err)
	}
	x.at = t1.Add(time.Hour)
	t2 := x.at
	if err := x.LeaveInstitution(ctx, mei, team.ID, mir.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("the wrong institution: %v", err)
	}
	noErr(t, x.LeaveInstitution(ctx, mei, team.ID, uw.ID))

	spans, err := x.CountingSpans(ctx, t0, t2.Add(time.Hour))
	want := []CountingSpan{
		{HostID: spark, TeamID: team.ID, From: t0, To: t1},
		{HostID: spark, TeamID: team.ID, InstitutionID: uw.ID, From: t1, To: t2},
		{HostID: spark, TeamID: team.ID, From: t2, To: t2.Add(time.Hour)},
	}
	if err != nil || len(spans) != len(want) {
		t.Fatalf("%+v %v", spans, err)
	}
	for i := range want {
		if !sameSpan(spans[i], want[i]) {
			t.Errorf("%d: %+v, want %+v", i, spans[i], want[i])
		}
	}
	// Cut to the window asked for.
	spans, _ = x.CountingSpans(ctx, t1.Add(30*time.Minute), t1.Add(45*time.Minute))
	if len(spans) != 1 || spans[0].InstitutionID != uw.ID || !spans[0].From.Equal(t1.Add(30*time.Minute)) || !spans[0].To.Equal(t1.Add(45*time.Minute)) {
		t.Errorf("%+v", spans)
	}
	for _, e := range []Event{InstitutionCreated, InstitutionAdmins, InstitutionAsked, InstitutionJoined, InstitutionLeft} {
		if len(x.audited(e)) == 0 {
			t.Errorf("no %s", e.Name)
		}
	}
	noErr(t, x.AskInstitution(ctx, mei, team.ID, mir.ID, ""))
	noErr(t, x.DecideInstitutionRequest(ctx, mei, mir.ID, team.ID, false))
	if len(x.audited(InstitutionDeclined)) != 1 {
		t.Error("declined")
	}
}

func TestTitles(t *testing.T) {
	for _, same := range [][2]string{
		{"Chen Lab", "  chen   LAB "},
		{"Chen Lab", "\u0421hen L\u0430b"}, // Cyrillic Es and a
		{"Chen Lab", "Chen \u0399ab"},      // Greek Iota
		{"Chen Lab", "Chen 1ab"},
		{"UW-Madison", "UW\u2013Madison"}, // en dash
		{"UW-Madison", "ＵＷ-Ｍａｄｉｓｏｎ"},      // full width
		{"Modern", "rnodern"},
		{"Cool", "C00l"},
	} {
		if TitleKey(same[0]) != TitleKey(same[1]) {
			t.Errorf("%q and %q: %q, %q", same[0], same[1], TitleKey(same[0]), TitleKey(same[1]))
		}
	}
	for _, other := range [][2]string{{"Chen Lab", "Chen Labs"}, {"UW Madison", "UW-Madison"}, {"Café", "Cafe"}} {
		if TitleKey(other[0]) == TitleKey(other[1]) {
			t.Errorf("%q and %q are the same", other[0], other[1])
		}
	}
	for _, ok := range []string{"Chen Lab", "Équipe 7", "東京大学", "R2-D2"} {
		if !TitleOK(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", " Chen", "Chen\u3164Lab", "\u3164", "\u115f", "\u1160x", "\u2800", "\uffa0", "a\u200bb", "a\u2060b",
		"a\u202eb", "a\nb", "a\tb", "a\u00a0b", "...", "-", string(make([]rune, MaxTitle+1))} {
		if TitleOK(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Titles are taken among visible teams, and among one creator's hidden ones.
func TestTeamTitlesTaken(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	stan := Actor{Principal: "i,stan", Name: "Stan"}
	mei := x.signedIn(Actor{Principal: "i,mei", Name: "Mei"})
	olive := x.signedIn(Actor{Principal: "i,olive", Name: "Olive"})
	chen, err := x.CreateTeam(ctx, mei, "Chen Lab")
	noErr(t, err)
	theirs, err := x.CreateTeam(ctx, olive, "Chen Lab")
	noErr(t, err)
	if _, err := x.CreateTeam(ctx, olive, "chen lab"); !errors.Is(err, ErrNameTaken) {
		t.Errorf("her own: %v", err)
	}
	noErr(t, x.SetTeamVisible(ctx, stan, chen.ID, true))
	if err := x.SetTeamVisible(ctx, stan, theirs.ID, true); !errors.Is(err, ErrNameTaken) {
		t.Errorf("visible twice: %v", err)
	}
	if same, err := x.TitleLookalikes(ctx, theirs.ID, theirs.Title); err != nil || len(same) != 1 || same[0].ID != chen.ID {
		t.Errorf("%+v %v", same, err)
	}
	if _, err := x.CreateTeam(ctx, olive, "Chen Lab"); !errors.Is(err, ErrNameTaken) {
		t.Errorf("a visible one's: %v", err)
	}
	noErr(t, x.RenameTeam(ctx, stan, theirs.ID, "Souza"))
	noErr(t, x.SetTeamVisible(ctx, stan, theirs.ID, true))
	if err := x.RenameTeam(ctx, stan, chen.ID, "SOUZA"); !errors.Is(err, ErrNameTaken) {
		t.Errorf("renamed to a visible one's: %v", err)
	}
	if err := x.RenameTeam(ctx, stan, "t-none", "X"); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
}

// A team with others in it keeps a lead; a hidden one nobody is in goes,
// and frees its creator's place.
func TestTeamLeads(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	mei := x.signedIn(Actor{Principal: "i,mei", Name: "Mei"})
	olive := x.signedIn(Actor{Principal: "i,olive", Name: "Olive"})
	chen, err := x.CreateTeam(ctx, mei, "Chen Lab")
	noErr(t, err)
	noErr(t, x.AskToJoin(ctx, olive, chen.ID, ""))
	reqs, _ := x.TeamRequests(ctx, chen.ID)
	noErr(t, x.DecideTeamRequest(ctx, mei, chen.ID, reqs[0].ID, true))
	members, _ := x.TeamMembers(ctx, chen.ID)
	if err := x.LeaveTeam(ctx, mei, chen.ID); !errors.Is(err, ErrLastLead) {
		t.Errorf("leave: %v", err)
	}
	if err := x.SetTeamLead(ctx, mei, chen.ID, members[0].ID, false); !errors.Is(err, ErrLastLead) {
		t.Errorf("step down: %v", err)
	}
	if err := x.RemoveTeamMember(ctx, mei, chen.ID, members[0].ID); !errors.Is(err, ErrLastLead) {
		t.Errorf("remove: %v", err)
	}
	noErr(t, x.RemoveTeamMember(ctx, mei, chen.ID, members[1].ID))
	// Alone, the lead may leave; the hidden team goes.
	noErr(t, x.LeaveTeam(ctx, mei, chen.ID))
	if _, err := x.Team(ctx, chen.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("an empty hidden team: %v", err)
	}
	if len(x.audited(TeamDeleted)) != 1 {
		t.Error("its deletion is not noted")
	}
	for i := range MaxHiddenTeams {
		_, err := x.CreateTeam(ctx, mei, "Team "+string(rune('A'+i)))
		noErr(t, err)
	}
}

// Asks are limited to MaxAsksPerDay a day; asking the same again is none.
// Requests lapse after RequestLifetime.
func TestAsks(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	stan := Actor{Principal: "i,stan", Name: "Stan"}
	mei := x.signedIn(Actor{Principal: "i,mei", Name: "Mei"})
	dan := x.signedIn(Actor{Principal: "i,dan", Name: "Dan"})
	chen, err := x.CreateTeam(ctx, mei, "Chen Lab")
	noErr(t, err)
	uw, err := x.CreateInstitution(ctx, stan, "UW", nil, nil)
	noErr(t, err)

	noErr(t, x.AskToJoin(ctx, dan, chen.ID, "hi"))
	noErr(t, x.AskToJoin(ctx, dan, chen.ID, "hi"))
	if n := len(x.audited(TeamAsked)); n != 1 {
		t.Errorf("%d noted", n)
	}
	noErr(t, x.AskInstitution(ctx, mei, chen.ID, uw.ID, "bio"))
	noErr(t, x.AskInstitution(ctx, mei, chen.ID, uw.ID, "bio"))
	if n := len(x.audited(InstitutionAsked)); n != 1 {
		t.Errorf("%d noted", n)
	}
	for i := 1; i < MaxAsksPerDay; i++ {
		noErr(t, x.AskToJoin(ctx, dan, chen.ID, string(rune('a'+i))))
	}
	if err := x.AskToJoin(ctx, dan, chen.ID, "more"); !errors.Is(err, ErrAskLimit) {
		t.Errorf("over the limit: %v", err)
	}
	x.at = x.at.Add(24*time.Hour + time.Second)
	noErr(t, x.AskToJoin(ctx, dan, chen.ID, "next day"))

	noErr(t, x.WithdrawInstitutionRequest(ctx, mei, chen.ID))
	if err := x.WithdrawInstitutionRequest(ctx, mei, chen.ID); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
	noErr(t, x.AskInstitution(ctx, mei, chen.ID, uw.ID, "again"))

	x.at = x.at.Add(RequestLifetime + time.Hour)
	keep := Lifetimes{SessionIdle: time.Hour, Session: time.Hour, Approval: time.Hour, RoutineAudit: time.Hour, Trail: time.Hour, People: time.Hour}
	noErr(t, x.Prune(ctx, keep))
	if r, _ := x.TeamRequests(ctx, chen.ID); len(r) != 0 {
		t.Errorf("%+v", r)
	}
	if r, _ := x.InstitutionRequests(ctx, uw.ID); len(r) != 0 {
		t.Errorf("%+v", r)
	}
	// With the request gone, dan's name goes too.
	if p, _ := x.People(ctx, []string{"i,dan"}); p["i,dan"] != nil {
		t.Error("dan is kept")
	}
}

// A machine that stops counting toward a team, for whatever reason, says so;
// a revoked one stops.
func TestMachineTeamEnds(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	stan := Actor{Principal: "i,stan", Name: "Stan"}
	mei := x.signedIn(Actor{Principal: "i,mei", Name: "Mei"})
	chen, err := x.CreateTeam(ctx, mei, "Chen Lab")
	noErr(t, err)
	a, b := x.ownedHost(mei, "a"), x.ownedHost(mei, "b")
	week := 7 * 24 * time.Hour
	noErr(t, x.SetMachineTeam(ctx, mei, a, chen.ID, week, false))
	noErr(t, x.SetMachineTeam(ctx, mei, b, chen.ID, week, false))
	t0 := x.at
	x.at = t0.Add(time.Hour)
	noErr(t, x.Revoke(ctx, stan, a))
	if m, _ := x.MachineTeam(ctx, a); m.TeamID != "" {
		t.Errorf("revoked: %+v", m)
	}
	if err := x.SetMachineTeam(ctx, stan, a, chen.ID, week, true); !errors.Is(err, ErrState) {
		t.Errorf("a revoked machine: %v", err)
	}
	x.at = t0.Add(2 * time.Hour)
	noErr(t, x.DeleteTeam(ctx, stan, chen.ID))
	changed := x.audited(MachineTeamChanged)
	// Newest first: b as the team went, a as it was revoked.
	if len(changed) != 4 || changed[0].HostID != b || changed[1].HostID != a || fields(t, changed[0])["Previous"] != chen.ID {
		t.Errorf("%+v", changed)
	}
	// Spans come by machine, and machines' identifiers are random.
	spans, err := x.CountingSpans(ctx, t0, t0.Add(3*time.Hour))
	if err == nil && len(spans) == 2 && spans[0].HostID != a {
		spans[0], spans[1] = spans[1], spans[0]
	}
	if err != nil || len(spans) != 2 || !sameSpan(spans[0], CountingSpan{HostID: a, TeamID: chen.ID, From: t0, To: t0.Add(time.Hour)}) ||
		!sameSpan(spans[1], CountingSpan{HostID: b, TeamID: chen.ID, From: t0, To: t0.Add(2 * time.Hour)}) {
		t.Errorf("%+v %v", spans, err)
	}
}
