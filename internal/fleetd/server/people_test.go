package server

import (
	"net/url"
	"testing"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// signInAs starts a session for a person with labels, as a sign-in does.
func (f *fleet) signInAs(principal, name, email string, groups ...string) *browser {
	f.t.Helper()
	p := &browser{f: f, who: store.Actor{Principal: principal, Name: name}}
	id, err := f.srv.store.CreateSession(f.t.Context(), p.who, groups, store.Sent{Groups: groups, Email: email, EPPN: "same@example.edu"})
	if err != nil {
		f.t.Fatal(err)
	}
	p.cookie = id
	var s webSessionInfo
	p.get("/session", &s)
	p.csrf = s.CSRF
	return p
}

// Two people with one name, and one eduPersonPrincipalName that passed from
// one to the other, are told apart by their principals.
func TestPeopleWithOneName(t *testing.T) {
	f := newFleet(t)
	first := f.signInAs("https://idp.example.org,1", "Olive", "olive@example.org", "members")
	second := f.signInAs("https://idp.example.org,2", "Olive", "olive2@example.org", "members")
	stan := f.staff()
	f.joined(first, "one")
	f.joined(second, "two")

	var fleet struct{ Machines []webHost }
	stan.get("/fleet", &fleet)
	got := map[string]webPerson{}
	for _, m := range fleet.Machines {
		got[m.Label] = m.OwnerWho
	}
	if got["one"] != (webPerson{"https://idp.example.org,1", "Olive", "olive@example.org", "same@example.edu"}) ||
		got["two"] != (webPerson{"https://idp.example.org,2", "Olive", "olive2@example.org", "same@example.edu"}) {
		t.Errorf("%+v", got)
	}

	f.signInAs("https://idp.example.org,3", "Olive", "olive3@example.org").claim(f.host("three"))
	var waiting struct {
		Machines []struct {
			OwnerWho webPerson `json:"owner_person"`
		}
	}
	stan.get("/approvals", &waiting)
	if len(waiting.Machines) != 1 || waiting.Machines[0].OwnerWho.Principal != "https://idp.example.org,3" || waiting.Machines[0].OwnerWho.Email != "olive3@example.org" {
		t.Errorf("%+v", waiting)
	}

	// An owner sees their own principal and labels.
	var mine struct{ Machines []webHost }
	second.get("/machines", &mine)
	if len(mine.Machines) != 1 || mine.Machines[0].OwnerWho.Principal != "https://idp.example.org,2" || mine.Machines[0].OwnerWho.Email != "olive2@example.org" {
		t.Errorf("%+v", mine)
	}
}

// Who set a value, and who did what, is shown to staff with what identifies
// them, and to an owner by name only.
func TestPeopleAsOthersSeeThem(t *testing.T) {
	f := newFleet(t)
	olive := f.signInAs("https://idp.example.org,olive", "Olive", "olive@example.org", "members")
	stan := f.signInAs("https://idp.example.org,stan", "Stan", "stan@example.org", "staff")
	id := f.joined(olive, "one").Token.HostID
	stan.set(200, id, map[string]any{"a": "staff"})
	olive.set(200, id, map[string]any{"b": "4"})

	setBy := func(b *browser) map[string]webPerson {
		out := map[string]webPerson{}
		for _, s := range b.machine(id).Settings {
			if s.SetByWho != nil {
				out[s.Name] = *s.SetByWho
			}
		}
		return out
	}
	if got := setBy(stan); got["a"] != (webPerson{"https://idp.example.org,stan", "Stan", "stan@example.org", "same@example.edu"}) ||
		got["b"].Principal != "https://idp.example.org,olive" {
		t.Errorf("as staff: %+v", got)
	}
	if got := setBy(olive); got["a"] != (webPerson{Name: "Stan"}) || got["b"].Email != "olive@example.org" {
		t.Errorf("as the owner: %+v", got)
	}

	whoDid := func(b *browser, path string) map[string]webPerson {
		out := map[string]webPerson{}
		for _, e := range b.auditPage(path, url.Values{}).Entries {
			if e.WhoPerson != nil {
				out[e.WhoPerson.Name] = *e.WhoPerson
			}
		}
		return out
	}
	if got := whoDid(stan, "/audit"); got["Stan"].Email != "stan@example.org" || got["Olive"].Principal != "https://idp.example.org,olive" {
		t.Errorf("as staff: %+v", got)
	}
	if got := whoDid(olive, "/machines/"+id+"/audit"); got["Stan"] != (webPerson{Name: "Stan"}) || got["Olive"].Email != "olive@example.org" {
		t.Errorf("as the owner: %+v", got)
	}
}
