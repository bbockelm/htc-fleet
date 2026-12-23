package server

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/testhost"
	"github.com/htcondor/htc-fleet/release"
)

// A release with a report command goes only to machines whose htc-zygote
// knows it. Another keeps what it runs, and is offered the update of
// htc-zygote, after which it is sent the release.
func TestReportGoesToHostsThatKnowIt(t *testing.T) { synctest.Test(t, testReportGoesToHostsThatKnowIt) }

func testReportGoesToHostsThatKnowIt(t *testing.T) {
	f := newFleet(t, withUpdate)
	stan := f.staff()
	old, knows := f.joined(stan, "old"), f.joined(stan, "knows")
	old.Features = nil // as htc-zygote did before it reported any
	f.report(old, api.SelfUpdateOn, "v1", "")
	f.report(knows, api.SelfUpdateOn, "v2", "")
	before := f.desired(old)

	r := knobRelease()
	r.Components[0].Report = []string{"report"}
	f.commit(map[string]any{
		"releases/k1.json":      r,
		"profiles/default.json": nil,
		"profiles/default.conf": "FLEET_RELEASE = k/1\n",
	})
	f.srv.Sync(t.Context())
	if d := f.desired(knows); d.Release.Digest() == before.Release.Digest() {
		t.Error("a machine that knows reports was not sent the release")
	}
	g := &group{f: f, hosts: []*testhost.Host{old}}
	// Updates are offered in turn, over a day.
	for i := 0; len(g.offered()) == 0; i++ {
		if i == 25 {
			t.Fatal("the old machine is not offered the update")
		}
		g.pass(time.Hour)
	}
	d := f.desired(old)
	if d.Release.Digest() != before.Release.Digest() {
		t.Error("the old machine was sent a release that it refuses")
	}
	if u, err := release.OpenUpdate(d.Update, f.srv.cfg.Keys()); err != nil || u.Version != "v2" {
		t.Errorf("update %+v, %v", u, err)
	}
	if m := stan.machine(old.Token.HostID); m.Held != "k 1 because its htc-zygote is too old for it" ||
		m.State.Text != "It keeps its previous configuration: its htc-zygote is too old for k 1." {
		t.Errorf("machine = %+v, held %q", m.State, m.Held)
	}

	old.Features = release.Features
	f.report(old, api.SelfUpdateOn, "v2", "")
	if d := f.desired(old); d.Release.Digest() == before.Release.Digest() {
		t.Error("still held after the update")
	}
	if m := stan.machine(old.Token.HostID); m.Held != "" {
		t.Errorf("held %q", m.Held)
	}
}
