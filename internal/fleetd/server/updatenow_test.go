package server

import (
	"strings"
	"testing"
	"testing/synctest"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/internal/fleetd/testhost"
)

func updateNowPath(h *testhost.Host) string {
	return webPrefix + "/machines/" + h.Token.HostID + "/update-now"
}

// expectRefused checks that p may not have the update offered to h now, for
// the reason code.
func expectRefused(t *testing.T, p *browser, h *testhost.Host, code string) {
	t.Helper()
	if got, body := p.request("POST", updateNowPath(h), map[string]any{}); got != 409 || !strings.Contains(body, `"`+code+`"`) {
		t.Errorf("%s: %d %s, want 409 %s", h.Token.HostID, got, body, code)
	}
}

func updateNowEvents(f *fleet, h *testhost.Host) []store.AuditEntry {
	f.t.Helper()
	return f.audit(store.AuditFilter{HostID: h.Token.HostID, Events: []string{store.MachineUpdateNow.Name}})
}

// The owner and staff have the update offered to a machine that waits for
// its turn, without moving the turns of the others; nobody else can.
func TestUpdateNow(t *testing.T) { synctest.Test(t, testUpdateNow) }

func testUpdateNow(t *testing.T) {
	f := newFleet(t, withUpdate)
	ctx := t.Context()
	olive, otto, stan := f.owner(), f.signIn("otto"), f.staff()
	var hosts []*testhost.Host
	for _, name := range []string{"a", "b", "c", "d"} {
		h := f.joined(olive, name)
		f.report(h, api.SelfUpdateOn, "v1", "")
		hosts = append(hosts, h)
	}
	must(t, f.srv.advanceUpdate(ctx))
	var queued []*testhost.Host
	for _, h := range hosts {
		if f.desired(h).Update == nil {
			queued = append(queued, h)
		}
	}
	if len(queued) != 3 {
		t.Fatalf("%d wait for their turn", len(queued))
	}
	st := f.srv.update.Load()
	rollout := func() *store.Rollout {
		r, err := f.srv.store.Rollout(ctx, st.update.Digest, st.update.Version)
		must(t, err)
		return r
	}
	last := rollout().LastOffer
	if last.IsZero() {
		t.Fatal("no last offer")
	}
	mine, theirs := queued[0], queued[1]
	m := olive.machine(mine.Token.HostID)
	if !m.MayUpdateNow || m.Agent.Text != "Queued for the update to v2." {
		t.Errorf("before: %v %q", m.MayUpdateNow, m.Agent.Text)
	}

	// Another person is not told that the machine is there.
	if status, body := otto.request("POST", updateNowPath(mine), map[string]any{}); status != 404 || !strings.Contains(body, "belongs to someone else") {
		t.Errorf("another person: %d %s", status, body)
	}
	if f.desired(mine).Update != nil || len(updateNowEvents(f, mine)) != 0 {
		t.Fatal("another person had it offered")
	}

	olive.post("/machines/"+mine.Token.HostID+"/update-now", map[string]any{})
	if f.desired(mine).Update == nil || f.srv.offer(mustHost(f, mine)) == nil {
		t.Error("not offered after the owner asked")
	}
	if m := olive.machine(mine.Token.HostID); m.MayUpdateNow || m.Agent.Text != "Offered the update to v2." {
		t.Errorf("after: %v %q", m.MayUpdateNow, m.Agent.Text)
	}
	log := updateNowEvents(f, mine)
	if len(log) != 1 || log[0].Actor.Principal != principalOf(f, olive) || log[0].Detail != "Version v2." {
		t.Errorf("audit: %+v", log)
	}
	expectRefused(t, olive, mine, "already_offered")

	if m := stan.machine(theirs.Token.HostID); !m.MayUpdateNow {
		t.Error("staff may not")
	}
	stan.post("/machines/"+theirs.Token.HostID+"/update-now", map[string]any{})
	if f.desired(theirs).Update == nil {
		t.Error("not offered after staff asked")
	}
	if log := updateNowEvents(f, theirs); len(log) != 1 || log[0].Actor.Principal != principalOf(f, stan) {
		t.Errorf("audit: %+v", log)
	}

	// The turns of the others are where they were.
	if got := rollout().LastOffer; !got.Equal(last) {
		t.Errorf("last offer moved from %v to %v", last, got)
	}
	must(t, f.srv.advanceUpdate(ctx))
	if f.desired(queued[2]).Update != nil {
		t.Error("the next machine was offered it before its turn")
	}

	// A machine that runs the update, or does not install updates itself.
	current := f.joined(olive, "current")
	f.report(current, api.SelfUpdateOn, "v2", "")
	expectRefused(t, olive, current, "current")
	off := f.joined(olive, "off")
	f.report(off, api.SelfUpdateOff, "v1", "")
	expectRefused(t, olive, off, "not_self_updating")
	if olive.machine(off.Token.HostID).MayUpdateNow {
		t.Error("may for a machine that does not install updates itself")
	}

	// Not while the update is stopped.
	waiting := queued[2]
	must(t, f.srv.store.StopUpdate(ctx, st.rollout, "testing"))
	_, err := f.srv.readUpdate(ctx)
	must(t, err)
	expectRefused(t, olive, waiting, "update_stopped")
	if olive.machine(waiting.Token.HostID).MayUpdateNow {
		t.Error("may while the update is stopped")
	}
	stan.post("/updates/resume", map[string]any{"digest": st.update.Digest})

	// Nor for a machine whose profile the rollout leaves out.
	f.commit(map[string]any{"fleet.json": profile{"updates": profile{"only_profiles": []string{"other"}}}})
	f.srv.Sync(ctx)
	expectRefused(t, olive, waiting, "not_included")
	if olive.machine(waiting.Token.HostID).MayUpdateNow {
		t.Error("may for a machine that is not included")
	}
	f.commit(map[string]any{"fleet.json": profile{"updates": profile{}}})
	f.srv.Sync(ctx)

	// Nor for one that is revoked.
	olive.post("/machines/"+waiting.Token.HostID+"/revoke", map[string]any{})
	expectRefused(t, olive, waiting, "not_active")
	if len(updateNowEvents(f, waiting)) != 0 {
		t.Error("a refusal is in the audit trail")
	}
}

// Without an update there is nothing to offer.
func TestUpdateNowWithoutUpdate(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.joined(olive, "a")
	f.report(h, api.SelfUpdateOn, "v1", "")
	if olive.machine(h.Token.HostID).MayUpdateNow {
		t.Error("may without an update")
	}
	expectRefused(t, olive, h, "no_update")
}

// Those who approve for the machine's team, lead it, or run its institution
// cannot.
func TestUpdateNowNotForApprovers(t *testing.T) { synctest.Test(t, testUpdateNowNotForApprovers) }

func testUpdateNowNotForApprovers(t *testing.T) {
	x := newSponsorFleet(t, withUpdate)
	f := x.f
	x.ana.post("/appointments", x.approver(x.chen))
	h := f.host("one")
	if state := x.olive.claimFor(h.Enrolled.UserCode, map[string]any{"kind": "team", "id": x.chen}); state != "awaiting" {
		t.Fatal(state)
	}
	must(t, h.Poll(t.Context()))
	x.pat.post("/approvals/"+h.Token.HostID, map[string]any{"approve": true})
	f.report(h, api.SelfUpdateOn, "v1", "")
	if !x.olive.machine(h.Token.HostID).MayUpdateNow {
		t.Fatal("the owner may not")
	}
	for _, p := range []*browser{x.pat, x.mei, x.ana, x.dan} {
		if status, _ := p.request("POST", updateNowPath(h), map[string]any{}); status != 404 {
			t.Errorf("%s: %d", p.who.Name, status)
		}
	}
	if f.desired(h).Update != nil || len(updateNowEvents(f, h)) != 0 {
		t.Error("offered at the request of someone else")
	}
}
