package server

import (
	"crypto/mldsa"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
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

// The machines are sent a revocation, and the commit that has it cannot
// assign a release of the revoked key.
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
		"profiles/other.json":       profile{"release": "ex-r/e1"},
	})
	f.srv.Sync(t.Context())
	if f.srv.snapshot().Commit != good {
		t.Fatalf("sync: %+v", f.srv.syncState())
	}
	revoke := func(en *release.Endorsement) {
		en.Names, en.Expires, en.Revoked, en.Issued = nil, time.Time{}, true, time.Now().UTC().Truncate(time.Second)
	}
	revoked := f.commit(map[string]any{"endorsements/example-end.json": f.endorse(fleetPub, revoke)})
	f.srv.Sync(t.Context())
	if st := f.srv.syncState(); !strings.Contains(st.BadReason, "was withdrawn") {
		t.Errorf("a commit with a release of a revoked key: %+v", st)
	}
	f.commit(map[string]any{"releases/e1.json": nil, "profiles/other.json": profile{"release": "r/1"}})
	f.srv.Sync(t.Context())
	if c := f.srv.snapshot().Commit; c == good || c == revoked {
		t.Fatalf("sync: %+v", f.srv.syncState())
	}
	d := f.desired(h)
	if len(d.Endorsements) != 1 {
		t.Fatalf("%d endorsements", len(d.Endorsements))
	}
	got, err := release.OpenEndorsements(d.Endorsements, f.srv.cfg.Keys(), time.Now())
	if err != nil || len(got) != 1 || !got[0].Revoked {
		t.Errorf("sent %+v, %v", got, err)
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
