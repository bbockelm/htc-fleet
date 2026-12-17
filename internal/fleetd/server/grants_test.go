package server

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

func TestGrants(t *testing.T) {
	f := newFleet(t)
	otto := f.signInAs("https://idp.example.org,otto", "Otto", "otto@example.org")
	stan := f.signInAs("https://idp.example.org,stan", "Stan", "stan@example.org", "staff")
	n := 0
	claim := func() string {
		t.Helper()
		n++
		h := f.host("h" + strconv.Itoa(n))
		var out struct{ State string }
		otto.expect(200, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true, "label": ""}, &out)
		return out.State
	}
	mayEnroll := func() bool {
		t.Helper()
		var s webSessionInfo
		otto.get("/session", &s)
		return s.MayEnroll
	}
	if mayEnroll() || claim() != "awaiting" {
		t.Fatal("otto may enroll before the grant")
	}

	stan.expect(404, "POST", "/grants", map[string]any{"principal": "https://idp.example.org,nobody"}, nil)
	stan.expect(422, "POST", "/grants", map[string]any{"principal": otto.who.Principal, "expires": time.Now().Add(-time.Minute)}, nil)
	otto.expect(403, "POST", "/grants", map[string]any{"principal": otto.who.Principal}, nil)
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)
	stan.post("/grants", map[string]any{"principal": otto.who.Principal, "expires": until})

	// At the next request, without signing in again.
	if !mayEnroll() || claim() != "joined" {
		t.Error("otto may not enroll after the grant")
	}
	// The log says why it joined: not as a member of a group.
	var basis struct{ Basis string }
	joined := f.audit(store.AuditFilter{Events: []string{store.MachineAuthorized.Name}})
	if len(joined) != 1 || json.Unmarshal(joined[0].Fields, &basis) != nil || basis.Basis != store.BasisGrant {
		t.Errorf("%+v", joined)
	}
	// Changing it is not another grant.
	stan.post("/grants", map[string]any{"principal": otto.who.Principal, "expires": until})
	m := otto.me()
	if m.Staff || !m.MayEnroll || m.Grant == nil || m.Grant.By != (webPerson{Name: "Stan"}) || m.Grant.ExpiresAt == nil || !m.Grant.ExpiresAt.Equal(until) {
		t.Errorf("%+v %+v", m, m.Grant)
	}
	otto.expect(403, "GET", "/fleet", nil, nil) // not staff

	var list struct{ Grants []webGrantInfo }
	stan.get("/grants", &list)
	if len(list.Grants) != 1 || list.Grants[0].Person != (webPerson{otto.who.Principal, "Otto", "otto@example.org", "same@example.edu"}) ||
		list.Grants[0].By.Principal != stan.who.Principal || !list.Grants[0].Live {
		t.Errorf("%+v", list)
	}

	stan.post("/grants/withdraw", map[string]any{"principal": otto.who.Principal})
	stan.expect(404, "POST", "/grants/withdraw", map[string]any{"principal": otto.who.Principal}, nil)
	if mayEnroll() || claim() != "awaiting" || otto.me().Grant != nil {
		t.Error("otto may enroll after the withdrawal")
	}

	for _, e := range []store.Event{store.EnrollGranted, store.EnrollGrantChanged, store.EnrollGrantWithdrawn} {
		log := stan.auditPage("/audit", url.Values{"event": {e.Name}})
		if log.Total != 1 || log.Entries[0].WhoPerson == nil || log.Entries[0].WhoPerson.Principal != stan.who.Principal {
			t.Errorf("%s: %+v", e.Name, log.Entries)
		}
	}
}

// Members of an enroll group have no use for a grant, and are not looked up.
func TestGrantForMembers(t *testing.T) {
	f := newFleet(t)
	olive, stan := f.owner(), f.staff()
	stan.post("/grants", map[string]any{"principal": olive.who.Principal})
	if m := olive.me(); m.Grant != nil || !m.MayEnroll {
		t.Errorf("%+v", m)
	}
}

func TestFindPeople(t *testing.T) {
	f := newFleet(t)
	f.signInAs("https://idp.example.org,1", "Olive", "a@example.org")
	f.signInAs("https://idp.example.org,2", "Olive", "b@example.org")
	stan := f.staff()
	var out struct {
		People []webPerson
		More   bool
	}
	stan.get("/people?q=olive", &out)
	if len(out.People) != 2 || out.People[0].Principal == out.People[1].Principal || out.More {
		t.Errorf("%+v", out)
	}
	stan.get("/people?q=b@example", &out)
	if len(out.People) != 1 || out.People[0].Principal != "https://idp.example.org,2" {
		t.Errorf("%+v", out)
	}
	f.owner().expect(403, "GET", "/people?q=olive", nil, nil)

	// At most maxFound, and whether there are more.
	sign := func(principal string) {
		t.Helper()
		if _, err := f.srv.store.CreateSession(t.Context(), store.Actor{Principal: principal, Name: "Pat"}, nil, store.Sent{}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range maxFound - 1 {
		sign("https://idp.example.org,p" + strconv.Itoa(i))
	}
	stan.get("/people?q=pat", &out)
	if len(out.People) != maxFound-1 || out.More {
		t.Errorf("%d %v", len(out.People), out.More)
	}
	sign("https://idp.example.org,p-last")
	stan.get("/people?q=pat", &out)
	if len(out.People) != maxFound || out.More {
		t.Errorf("%d %v", len(out.People), out.More)
	}
	sign("https://idp.example.org,p-more")
	stan.get("/people?q=pat", &out)
	if len(out.People) != maxFound || !out.More {
		t.Errorf("%d %v", len(out.People), out.More)
	}

	// The words are as long as a field.
	stan.get("/people?q="+strings.Repeat("o", maxField), &out)
	stan.expect(400, "GET", "/people?q="+strings.Repeat("o", maxField+1), nil, nil)
}

// A grant ends within five years, or never.
func TestGrantLimit(t *testing.T) {
	f := newFleet(t)
	otto := f.signInAs("https://idp.example.org,otto", "Otto", "otto@example.org")
	stan := f.staff()
	const year = 365 * 24 * time.Hour
	stan.expect(422, "POST", "/grants", map[string]any{"principal": otto.who.Principal, "expires": time.Now().Add(maxGrant + time.Hour)}, nil)
	stan.post("/grants", map[string]any{"principal": otto.who.Principal, "expires": time.Now().Add(maxGrant - time.Hour)})
	stan.post("/grants", map[string]any{"principal": otto.who.Principal, "expires": time.Now().Add(4 * year)})
	stan.post("/grants", map[string]any{"principal": otto.who.Principal})
}

// A grant is for the machines a person adds next. Those that wait for staff
// go on waiting, and staff approve them, or their owner withdraws them, as
// before. The log names who did it.
func TestGrantLeavesWaitingMachines(t *testing.T) {
	f := newFleet(t)
	first, second := f.awaiting("first"), f.awaiting("second")
	otto, stan := f.signIn("otto"), f.staff()
	stan.post("/grants", map[string]any{"principal": otto.who.Principal})
	var info webSessionInfo
	if otto.get("/session", &info); !info.MayEnroll {
		t.Error("the grant does not count")
	}
	var waiting struct{ Machines []struct{ ID string } }
	stan.get("/approvals", &waiting)
	if len(waiting.Machines) != 2 {
		t.Errorf("%+v", waiting)
	}
	stan.post("/approvals/"+first.Token.HostID, map[string]any{"approve": true})
	otto.post("/machines/"+second.Token.HostID+"/revoke", map[string]any{})
	if a, b := mustHost(f, first), mustHost(f, second); a.State != store.StateActive || b.State != store.StateRevoked {
		t.Errorf("%s %s", a.State, b.State)
	}
	if third := f.joined(otto, "third"); third.Token.HostState != api.HostActive {
		t.Errorf("%+v", third.Token)
	}
	stan.get("/approvals", &waiting)
	if len(waiting.Machines) != 0 {
		t.Errorf("%+v", waiting)
	}
	for e, who := range map[string]*browser{store.MachineApproved.Name: stan, store.MachineRevoked.Name: otto} {
		log := stan.auditPage("/audit", url.Values{"event": {e}})
		if log.Total != 1 || log.Entries[0].WhoPerson == nil || log.Entries[0].WhoPerson.Principal != who.who.Principal {
			t.Errorf("%s: %+v", e, log.Entries)
		}
	}
}
