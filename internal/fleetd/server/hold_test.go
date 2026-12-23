package server

import (
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/fleetrepo"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/internal/fleetd/testhost"
	"github.com/htcondor/htc-fleet/policy"
	"github.com/htcondor/htc-fleet/release"
)

// binding is release r 2, which writes to /run/htc-ep.
func binding() *release.Release {
	r := testRelease("2")
	r.Components[0].Mounts = []release.Mount{{Type: "bind", Source: "/run/htc-ep", Target: "/run/htc-ep"}}
	return r
}

// reportAllow reports that h runs d and allows binds in the settings file.
func reportAllow(t *testing.T, h *testhost.Host, d *api.Desired, binds ...policy.Bind) {
	t.Helper()
	s, err := h.StatusFor(d)
	if err != nil {
		t.Fatal(err)
	}
	s.Settings = &api.Settings{File: "/etc/htc-zygote/config.json", Origins: map[string]string{"allow": api.FromFile},
		Allow: &policy.Policy{Images: []string{"example.org/"}, Binds: binds}}
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
}

const heldReason = "its allow settings in /etc/htc-zygote/config.json refuse it: main: writing to /run/htc-ep is not allowed"

// A machine whose own allow settings would refuse a new release keeps its
// previous configuration, and says why.
func TestHeldByItsAllowSettings(t *testing.T) {
	var logs logBuffer
	f := newFleet(t, withLog(&logs))
	stan := f.staff()
	first := f.git("rev-parse", "HEAD")
	held, older := f.joined(stan, "held"), f.joined(stan, "older")
	before := f.desired(held)
	reportAllow(t, held, before, policy.Bind{Path: "/run/htc-ep"}) // not writable
	s, err := older.StatusFor(f.desired(older))
	if err != nil {
		t.Fatal(err)
	}
	if err := older.Report(t.Context(), s); err != nil { // without settings, as an older version
		t.Fatal(err)
	}

	f.git("checkout", "-q", "-b", "try")
	f.commit(map[string]any{"releases/2.json": binding(),
		"profiles/default.json": profile{"release": "r/2", "values": profile{"a": "a1"}, "owner_may_set": []string{"b"}}})
	var preview struct{ Changed, Held []webImpact }
	stan.expect(200, "POST", "/configuration/preview", map[string]any{"branch": "try"}, &preview)
	if len(preview.Held) != 1 || preview.Held[0].ID != held.Token.HostID || preview.Held[0].Problem != heldReason ||
		len(preview.Changed) != 1 || preview.Changed[0].ID != older.Token.HostID {
		t.Errorf("preview = %+v", preview)
	}
	f.git("checkout", "-q", "main")
	f.git("merge", "-q", "try")
	f.srv.Sync(t.Context())

	if d := f.desired(held); d.Generation != before.Generation {
		t.Error("the machine was sent a release that its settings refuse")
	}
	if d := f.desired(older); d.Values["a"] != "a1" || !strings.Contains(string(d.Release.Payload), "/run/htc-ep") {
		t.Errorf("a machine that reported no settings was held: %+v", d)
	}
	var c struct{ Held []webImpact }
	stan.get("/configuration", &c)
	if len(c.Held) != 1 || c.Held[0].Problem != heldReason {
		t.Errorf("held = %+v", c.Held)
	}
	if m := stan.machine(held.Token.HostID); m.State.Key != "attention" ||
		m.State.Text != "It keeps its previous configuration: its allow settings in /etc/htc-zygote/config.json refuse r 2: main: writing to /run/htc-ep is not allowed." ||
		len(m.Rendered) != 0 || m.Held != "r 2 because "+heldReason {
		t.Errorf("machine = %+v, %d rendered, held %q", m.State, len(m.Rendered), m.Held)
	}
	// What it was told keeps the commit that assigned it.
	if c, err := f.srv.store.DesiredCommit(t.Context(), held.Token.HostID); err != nil || c != first {
		t.Errorf("commit = %q %v, want %s", c, err, first)
	}
	if got := logs.lines("level=WARN", `msg="a machine keeps its previous configuration"`, "host="+held.Token.HostID, "problem=\""+heldReason); len(got) != 1 {
		t.Errorf("log: %q", got)
	}
	if got := f.audit(store.AuditFilter{Events: []string{store.CommitAccepted.Name}, Limit: 10}); len(got) == 0 ||
		!strings.Contains(got[0].Detail, "1 machine kept on the previous configuration") {
		t.Errorf("audit: %+v", got)
	}

	// Once its settings allow it, it gets the release.
	reportAllow(t, held, before, policy.Bind{Path: "/run/htc-ep", Writable: true})
	if d := f.desired(held); d.Generation == before.Generation {
		t.Error("still held")
	}
	stan.get("/configuration", &c)
	if len(c.Held) != 0 {
		t.Errorf("held = %+v", c.Held)
	}
}

// Staff see that a profile would be held, and may choose it all the same.
func TestProfileHeldByAllowSettings(t *testing.T) {
	f := newFleet(t)
	f.commit(map[string]any{"releases/2.json": binding(), "profiles/binding.json": profile{"release": "r/2"}})
	f.srv.Sync(t.Context())
	stan := f.staff()
	h := f.joined(stan, "one")
	id := h.Token.HostID
	before := f.desired(h)
	reportAllow(t, h, before)
	var p webProfileChange
	stan.get("/machines/"+id+"/profile?profile=binding", &p)
	if p.Held != "its allow settings in /etc/htc-zygote/config.json refuse r 2: main: writing to /run/htc-ep is not allowed" || len(p.Problems) != 0 {
		t.Errorf("preview = %+v", p)
	}
	stan.post("/machines/"+id+"/profile", map[string]any{"profile": "binding"})
	if d := f.desired(h); d.Generation != before.Generation {
		t.Error("the machine was sent a release that its settings refuse")
	}
	if m := stan.machine(id); m.Profile != "binding" || m.State.Key != "attention" {
		t.Errorf("machine = %s %+v", m.Profile, m.State)
	}
}

// The machine's built-in policy is named as such, and a machine that said
// nothing refuses nothing.
func TestRefusals(t *testing.T) {
	r := &fleetrepo.Release{Release: binding()}
	allow := &policy.Policy{Images: []string{"example.org/"}}
	if got, by := refusals(r, nil, &api.Settings{Origins: map[string]string{"allow": api.FromDefault}, Allow: allow}); by != "its built-in allow settings" ||
		len(got) != 1 || got[0] != "main: writing to /run/htc-ep is not allowed" {
		t.Errorf("built in: %q %q", got, by)
	}
	if got, by := refusals(r, nil, &api.Settings{Origins: map[string]string{"allow": api.FromFile}, Allow: allow}); by != "its allow settings in its settings file" || len(got) != 1 {
		t.Errorf("from an unnamed file: %q %q", got, by)
	}
	knobs := &api.Settings{File: "/etc/htc-zygote/htc-zygote.conf", Allow: allow, Origins: map[string]string{
		"FLEETD_URL": "/etc/htc-zygote/config.d/00-install.conf:2", "ZYGOTE_ALLOWED_IMAGES": "/etc/htc-zygote/config.d/50-site.conf:3",
		"ZYGOTE_ALLOW_GPUS": "/etc/htc-zygote/config.d/60-gpu.conf:1", "ZYGOTE_ALLOWED_BINDS": api.FromDefault}}
	if _, by := refusals(r, nil, knobs); by != "its ZYGOTE_ALLOW settings in /etc/htc-zygote/config.d/50-site.conf, /etc/htc-zygote/config.d/60-gpu.conf" {
		t.Errorf("from knobs: %q", by)
	}
	if got := allowOf(&api.Status{Settings: knobs}); len(got.Origins) != 3 || got.Origins["FLEETD_URL"] != "" {
		t.Errorf("allowOf: %+v", got.Origins)
	}
	knobs.Origins = map[string]string{"FLEETD_URL": "/etc/x:1", "ZYGOTE_ALLOWED_IMAGES": api.FromDefault}
	if _, by := refusals(r, nil, knobs); by != "its built-in allow settings" {
		t.Errorf("default knobs: %q", by)
	}
	for _, s := range []*api.Settings{nil, {}, {Origins: map[string]string{"allow": api.FromFile}}} {
		if got, by := refusals(r, nil, s); got != nil || by != "" {
			t.Errorf("%+v: %q %q", s, got, by)
		}
	}
	// Values that do not fit are a problem of their own.
	if got, _ := refusals(r, map[string]string{"b": "100"}, &api.Settings{Allow: allow}); got != nil {
		t.Errorf("with a bad value: %q", got)
	}
}

// A verdict is kept until the release, the values or the policy change.
func TestVerdictCache(t *testing.T) {
	c := &verdictCache{max: 3}
	r := &fleetrepo.Release{Release: binding(), Digest: "d2"}
	narrow := &policy.Policy{Images: []string{"example.org/"}}
	wide := &policy.Policy{Images: []string{"example.org/"}, Binds: []policy.Bind{{Path: "/run", Writable: true}}}
	for range 2 {
		if got, ok := c.check(r, nil, narrow); !ok || len(got) != 1 || c.size() != 1 {
			t.Fatalf("%q %t, %d kept", got, ok, c.size())
		}
	}
	if got, ok := c.check(r, nil, wide); !ok || len(got) != 0 || c.size() != 2 {
		t.Errorf("another policy: %q %t, %d kept", got, ok, c.size())
	}
	if got, ok := c.check(r, map[string]string{"b": "100"}, wide); ok || got != nil || c.size() != 3 {
		t.Errorf("other values: %q %t, %d kept", got, ok, c.size())
	}
	if got, ok := c.check(&fleetrepo.Release{Release: binding(), Digest: "d3"}, nil, narrow); !ok || len(got) != 1 || c.size() != 1 {
		t.Errorf("past the bound: %q %t, %d kept", got, ok, c.size())
	}
}
