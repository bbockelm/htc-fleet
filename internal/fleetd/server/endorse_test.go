package server

import (
	"crypto/mldsa"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
)

// endorse signs an endorsement of pub with the fleet's own key.
func (f *fleet) endorse(pub *mldsa.PublicKey, change func(*release.Endorsement)) string {
	f.t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	en := &release.Endorsement{Format: release.EndorsementFormat, Key: release.FormatPublicKey(pub), Names: []string{"ex-*"},
		Issued: now.Add(-time.Minute), Expires: now.Add(30 * 24 * time.Hour), Note: "Example"}
	if change != nil {
		change(en)
	}
	e, err := release.SignEndorsement(en, f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	data, err := json.Marshal(e)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

// signedBy is a release signed by key, as a file of the repository.
func signedBy(t *testing.T, r *release.Release, key *mldsa.PrivateKey) string {
	t.Helper()
	e, err := release.Sign(r, key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A release signed by a key that the repository's endorsement endorses goes
// with the endorsement to machines whose htc-zygote knows endorsements. The
// others keep what they run, and say why.
func TestEndorsedRelease(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	old, knows := f.joined(stan, "old"), f.joined(stan, "knows")
	old.Features = []string{release.FeatureReport, release.FeatureDNS} // as rc.18 reports
	f.report(old, api.SelfUpdateOn, "v1", "")
	f.report(knows, api.SelfUpdateOn, "v2", "")
	before := f.desired(old)
	if len(before.Endorsements) != 0 {
		t.Fatalf("%d endorsements before there were any", len(before.Endorsements))
	}

	fleetPub, fleetKey := newKey(t)
	r := testRelease("e1")
	r.Name = "ex-r"
	commit := f.commit(map[string]any{
		"endorsements/example.json": f.endorse(fleetPub, nil),
		"releases/e1.json":          signedBy(t, r, fleetKey),
		"profiles/default.json":     profile{"release": "ex-r/e1", "values": profile{"a": "a1"}, "owner_may_set": []string{"b"}},
	})
	f.srv.Sync(t.Context())
	if got := f.srv.snapshot(); got == nil || got.Commit != commit {
		t.Fatalf("the commit was not taken: %+v", f.srv.syncState())
	}

	d := f.desired(knows)
	if d.Release == nil || d.Release.KeyID != release.KeyID(fleetPub) || len(d.Endorsements) != 1 {
		t.Fatalf("sent %+v", d)
	}
	// What the service sends, a machine verifies with its own key alone.
	got, err := release.OpenEndorsements(d.Endorsements, f.srv.cfg.Keys(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := release.NewTrust(f.srv.cfg.Keys(), f.url, time.Now(), got...).Open(d.Release); err != nil {
		t.Errorf("the release that was sent: %v", err)
	}
	f.report(knows, api.SelfUpdateOn, "v2", "")
	if m := stan.machine(knows.Token.HostID); m.Held != "" || !strings.HasPrefix(m.State.Text, "Running") {
		t.Errorf("knows: held %q, %+v", m.Held, m.State)
	}

	d = f.desired(old)
	if d.Release.Digest() != before.Release.Digest() {
		t.Error("the old machine was sent a release that it refuses")
	}
	if len(d.Endorsements) != 1 {
		t.Errorf("the old machine was sent %d endorsements", len(d.Endorsements))
	}
	if m := stan.machine(old.Token.HostID); m.Held != "ex-r e1 because its htc-zygote is too old for it" {
		t.Errorf("old: held %q, %+v", m.Held, m.State)
	}

	// A release signed by the fleet's key outside the endorsement refuses the
	// commit; what is in force stays.
	outside := testRelease("e2")
	f.commit(map[string]any{"releases/e2.json": signedBy(t, outside, fleetKey)})
	f.srv.Sync(t.Context())
	if st := f.srv.syncState(); !strings.Contains(st.BadReason, "may sign only releases named ex-*") || f.srv.snapshot().Commit != commit {
		t.Errorf("sync: %+v", st)
	}
}

// A revocation reaches the machines that run a release of the revoked key:
// they are told to run nothing, with the revocation, and their page says why.
// The commit that has it is good, and says which releases cannot be sent.
func TestRevokedEndorsement(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	h := f.joined(stan, "h")
	f.report(h, api.SelfUpdateOn, "v2", "")
	fleetPub, fleetKey := newKey(t)
	r := testRelease("e1")
	r.Name = "ex-r"
	good := f.commit(map[string]any{
		"endorsements/example.json": f.endorse(fleetPub, nil),
		"releases/e1.json":          signedBy(t, r, fleetKey),
		"profiles/default.json":     profile{"release": "ex-r/e1", "values": profile{"a": "a1"}},
	})
	f.srv.Sync(t.Context())
	if f.srv.snapshot().Commit != good {
		t.Fatalf("sync: %+v", f.srv.syncState())
	}
	if d := f.desired(h); d.Release == nil || d.Release.KeyID != release.KeyID(fleetPub) {
		t.Fatalf("sent %+v", d)
	}
	f.report(h, api.SelfUpdateOn, "v2", "")

	revoke := func(en *release.Endorsement) {
		en.Names, en.Expires, en.Revoked, en.Issued = nil, time.Time{}, true, time.Now().UTC().Truncate(time.Second)
	}
	revoked := f.commit(map[string]any{"endorsements/example-end.json": f.endorse(fleetPub, revoke)})
	f.srv.Sync(t.Context())
	if c := f.srv.snapshot().Commit; c != revoked {
		t.Fatalf("the commit with the revocation was refused: %+v", f.srv.syncState())
	}
	d := f.desired(h)
	if d.Release != nil || len(d.Endorsements) != 1 {
		t.Fatalf("sent %+v", d)
	}
	got, err := release.OpenEndorsements(d.Endorsements, f.srv.cfg.Keys(), time.Now())
	if err != nil || len(got) != 1 || !got[0].Revoked {
		t.Errorf("sent %+v, %v", got, err)
	}
	f.report(h, api.SelfUpdateOn, "v2", "")
	m := stan.machine(h.Token.HostID)
	if m.State.Key != "stopped" || !strings.Contains(m.State.Text, "release ex-r e1 is no longer trusted: the endorsement of key "+
		release.KeyID(fleetPub)+" was withdrawn") {
		t.Errorf("state %+v", m.State)
	}
	var conf struct {
		Notes    []string     `json:"notes"`
		Releases []webRelease `json:"releases"`
	}
	stan.get("/configuration", &conf)
	if len(conf.Notes) != 1 || !strings.Contains(conf.Notes[0], "release ex-r e1 cannot be sent to machines") {
		t.Errorf("notes %q", conf.Notes)
	}
	if i := slices.IndexFunc(conf.Releases, func(r webRelease) bool { return r.Name == "ex-r" }); i < 0 || !strings.Contains(conf.Releases[i].Problem, "was withdrawn") {
		t.Errorf("releases %+v", conf.Releases)
	}
	// It stays so after a restart of the service.
	f.stop()
	f.start()
	stan = f.staff()
	if d := f.desired(h); d.Release != nil || len(d.Endorsements) != 1 {
		t.Errorf("after a restart, sent %+v", d)
	}
	if m := stan.machine(h.Token.HostID); m.State.Key != "stopped" {
		t.Errorf("after a restart, state %+v", m.State)
	}

	// Its profile gets another release: it runs that, and still has the
	// revocation.
	f.commit(map[string]any{"profiles/default.json": profile{"release": "r/1", "values": profile{"a": "a1"}}})
	f.srv.Sync(t.Context())
	d = f.desired(h)
	if d.Release == nil || d.Release.KeyID == release.KeyID(fleetPub) || len(d.Endorsements) != 1 {
		t.Errorf("sent %+v", d)
	}
	f.report(h, api.SelfUpdateOn, "v2", "")
	if m := stan.machine(h.Token.HostID); m.State.Key == "stopped" {
		t.Errorf("state %+v", m.State)
	}
}

// An endorsement that has expired leaves the commit good, also after a
// restart: only the releases of its key cannot be sent, and the machines on
// other releases are told as before.
func TestExpiredEndorsement(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	h := f.joined(stan, "h")
	f.report(h, api.SelfUpdateOn, "v2", "")
	before := f.desired(h)
	fleetPub, fleetKey := newKey(t)
	r := testRelease("e1")
	r.Name = "ex-r"
	expired := func(en *release.Endorsement) {
		en.Issued, en.Expires = en.Issued.Add(-60*24*time.Hour), en.Issued.Add(-24*time.Hour)
	}
	commit := f.commit(map[string]any{
		"endorsements/example.json": f.endorse(fleetPub, expired),
		"releases/e1.json":          signedBy(t, r, fleetKey),
		"profiles/other.json":       profile{"release": "ex-r/e1"},
	})
	f.srv.Sync(t.Context())
	for _, restart := range []bool{false, true} {
		if restart {
			f.stop()
			f.start()
			stan = f.staff()
		}
		if snap := f.srv.snapshot(); snap == nil || snap.Commit != commit {
			t.Fatalf("restart %t: %+v", restart, f.srv.syncState())
		}
		d := f.desired(h)
		if d.Release.Digest() != before.Release.Digest() || len(d.Endorsements) != 0 {
			t.Errorf("restart %t: sent %+v", restart, d)
		}
		var conf struct {
			Notes []string `json:"notes"`
		}
		stan.get("/configuration", &conf)
		if len(conf.Notes) != 1 || !strings.Contains(conf.Notes[0], "expired on") {
			t.Errorf("restart %t: notes %q", restart, conf.Notes)
		}
	}
	// A machine given the profile keeps what it runs, and its page says why.
	stan.post("/machines/"+h.Token.HostID+"/profile", map[string]string{"profile": "other"})
	if d := f.desired(h); d.Release.Digest() != before.Release.Digest() {
		t.Errorf("sent %+v", d)
	}
	if m := stan.machine(h.Token.HostID); !strings.Contains(m.Held, "ex-r e1 because it is not trusted: the endorsement of key "+release.KeyID(fleetPub)+" expired on") {
		t.Errorf("held %q, %+v", m.Held, m.State)
	}
}

// Endorsements change what machines are sent, but not what a commit is shown
// to change.
func TestEndorsementIsNoImpact(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	h := f.joined(stan, "h")
	f.report(h, api.SelfUpdateOn, "v2", "")
	before := f.desired(h)
	old := f.srv.snapshot()
	fleetPub, _ := newKey(t)
	f.commit(map[string]any{"endorsements/example.json": f.endorse(fleetPub, nil)})
	f.srv.Sync(t.Context())
	next := f.srv.snapshot()
	if next == old {
		t.Fatalf("sync: %+v", f.srv.syncState())
	}
	if d := f.desired(h); d.Generation == before.Generation || d.Release.Digest() != before.Release.Digest() || len(d.Endorsements) != 1 {
		t.Errorf("sent %+v", d)
	}
	hosts, err := f.srv.store.Hosts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if i := impacts(old, next, hosts); slices.ContainsFunc(i, func(i impact) bool { return i.Changed }) {
		t.Errorf("impacts %+v", i)
	}
}
