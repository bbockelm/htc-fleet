package server

import (
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/internal/fleetd/approvals"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/internal/fleetd/testhost"
)

// Machines on a list that staff approved join without a person; one that
// says another serial number waits.
func TestApproveList(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	early := f.host("lab-3") // asks before the list exists
	listed, wrong := f.newHost("lab-1"), f.newHost("lab-2")
	listed.Machine.Serial, wrong.Machine.Serial = "C02X1", "C02X2"
	csv := "Serial,Thumbprint,Hostname,Room\n" +
		"C02X1," + listed.ClientID() + ",LAB-1,120\n" +
		"C02XX," + wrong.ClientID() + ",,120\n" +
		"," + early.ClientID() + ",lab-3,121\n"
	in := map[string]any{"group": "Lab 120", "source": "Jamf inventory", "profile": "other", "expires": time.Now().Add(7 * 24 * time.Hour), "csv": csv}

	f.owner().expect(403, "POST", "/lists/check", in, nil)
	stan.expect(422, "POST", "/lists/check", map[string]any{"group": "g", "source": "s", "profile": "other",
		"expires": time.Now().Add(time.Hour), "csv": "thumbprint\nnot one\n"}, nil)
	stan.expect(422, "POST", "/lists/check", map[string]any{"group": "g", "source": "s", "profile": "nope",
		"expires": time.Now().Add(time.Hour), "csv": csv}, nil)
	var check webListCheck
	stan.expect(200, "POST", "/lists/check", in, &check)
	if check.Counts[approvals.Expected] != 2 || check.Counts[approvals.Ready] != 1 || len(check.Unused) != 1 || check.Unused[0] != "Room" {
		t.Fatalf("%+v", check)
	}
	if c := check.Rows[2].Contact; c == nil || c.FirstSeen.IsZero() || c.Machine.Hostname != "lab-3" {
		t.Errorf("%+v", c)
	}
	stan.expect(400, "POST", "/lists", in, nil)
	in["token"] = "another"
	stan.expect(409, "POST", "/lists", in, nil)
	in["token"], in["accept"] = check.Token, []string{early.ClientID()}
	stan.expect(422, "POST", "/lists", in, nil) // it needs no look
	delete(in, "accept")
	var made struct {
		ID       string
		Approved int
	}
	stan.expect(200, "POST", "/lists", in, &made)
	if made.ID == "" || made.Approved != 3 {
		t.Fatalf("%+v", made)
	}

	if err := early.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if h := mustHost(f, early); h.Owner != stan.who.Principal || h.Profile != "other" || h.State != store.StateActive {
		t.Errorf("%+v", h)
	}
	for _, h := range []*testhost.Host{listed, wrong} {
		if err := h.Enroll(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if err := listed.Poll(t.Context()); err != nil {
		t.Error(err)
	}
	wantCode(t, wrong.Poll(t.Context()), 400, "authorization_pending")

	followList(t, stan, made.ID, wrong.ClientID())
}

// followList reads a list that staff approved, in which the first machine
// joined and the second waits, moves the second to another list, and
// withdraws that.
func followList(t *testing.T, stan *browser, id, waiting string) {
	t.Helper()
	f := stan.f
	var lists struct{ Lists []webList }
	stan.get("/lists", &lists)
	if len(lists.Lists) != 1 || lists.Lists[0].Used != 2 || lists.Lists[0].Unused != 1 || lists.Lists[0].By != "stan" {
		t.Errorf("%+v", lists)
	}
	var detail struct {
		List webList
		Keys []webListKey
	}
	stan.get("/lists/"+id, &detail)
	states := []string{}
	for _, k := range detail.Keys {
		states = append(states, k.State)
	}
	if strings.Join(states, " ") != "used waiting used" || detail.Keys[0].MachineLabel != "lab-1" ||
		len(detail.Keys[1].Disagrees) != 1 || detail.Keys[1].Contact == nil || detail.Keys[1].Contact.FirstSeen.IsZero() {
		t.Errorf("%+v", detail.Keys)
	}
	stan.expect(404, "GET", "/lists/nope", nil, nil)

	stan.expect(409, "POST", "/lists/"+id+"/withdraw-key", map[string]string{"thumbprint": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, nil)

	in := map[string]any{"group": "Lab 121", "source": "Jamf inventory", "profile": "default", "expires": time.Now().Add(time.Hour),
		"csv": "serial,thumbprint\nC02XX," + waiting + "\n"}
	var check webListCheck
	stan.expect(200, "POST", "/lists/check", in, &check)
	if r := check.Rows[0]; r.Outcome != approvals.Look || r.Warnings[0].Kind != approvals.WarnOnList {
		t.Fatalf("%+v", r)
	}
	in["token"], in["accept"] = check.Token, []string{waiting}
	var made struct{ ID string }
	stan.expect(200, "POST", "/lists", in, &made)
	stan.get("/lists/"+id, &detail)
	if k := detail.Keys[1]; k.State != "moved" || k.MovedTo != made.ID {
		t.Errorf("%+v", k)
	}
	stan.expect(409, "POST", "/lists/"+id+"/withdraw", struct{}{}, nil)
	stan.post("/lists/"+made.ID+"/withdraw-key", map[string]string{"thumbprint": waiting})
	stan.expect(409, "POST", "/lists/"+made.ID+"/withdraw", struct{}{}, nil)
	for e, n := range map[string]int{store.ApprovalCreated.Name: 2, store.ApprovalKeyWithdrawn.Name: 2} {
		if log := f.audit(store.AuditFilter{Events: []string{e}}); len(log) != n || log[0].Actor.Principal != stan.who.Principal {
			t.Errorf("%s: %+v", e, log)
		}
	}
}
