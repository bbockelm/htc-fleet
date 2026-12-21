package server

import (
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
	"github.com/bbockelm/htc-fleet/release"
)

// putUpdate puts a build and its signed update in the service's directory.
func (f *fleet) putUpdate(version string, key *mldsa.PrivateKey) {
	f.t.Helper()
	body := []byte("build " + version)
	sum := sha256.Sum256(body)
	e, err := release.SignUpdate(&release.Update{Format: release.Format, Version: version, Epoch: 1,
		Builds: map[string]string{"linux/arm64": hex.EncodeToString(sum[:])}}, key)
	if err != nil {
		f.t.Fatal(err)
	}
	b, err := json.Marshal(e)
	if err != nil {
		f.t.Fatal(err)
	}
	for name, data := range map[string][]byte{"htc-zygote-linux-arm64": body, "update.json": b} {
		if err := os.WriteFile(filepath.Join(f.cfg.ZygoteDir, name), data, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
}

func withUpdate(f *fleet) {
	f.cfg.ZygoteDir = f.t.TempDir()
	f.putUpdate("v2", f.key)
}

// group is hosts that update themselves, all on v1.
type group struct {
	f     *fleet
	hosts []*testhost.Host
}

func (f *fleet) group(n int) *group {
	f.t.Helper()
	g := &group{f: f}
	stan := f.staff()
	for i := range n {
		g.hosts = append(g.hosts, f.joined(stan, fmt.Sprintf("m%02d", i)))
	}
	g.report(api.SelfUpdateOn, "v1", "")
	return g
}

func (f *fleet) report(h *testhost.Host, selfUpdate, version, problem string) {
	f.t.Helper()
	f.reportAbout(h, selfUpdate, version, problem, "")
}

// reportAbout reports a problem with an update, which is the offered one if
// digest is empty.
func (f *fleet) reportAbout(h *testhost.Host, selfUpdate, version, problem, digest string) {
	f.t.Helper()
	h.Machine.Zygote = version
	if err := h.Login(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	h.SelfUpdate, h.UpdateError = selfUpdate, problem
	s, err := h.StatusFor(f.desired(h))
	if err != nil {
		f.t.Fatal(err)
	}
	if digest != "" {
		s.UpdateDigest = digest
	}
	if err := h.Report(f.t.Context(), s); err != nil {
		f.t.Fatal(err)
	}
}

func (g *group) report(selfUpdate, version, problem string) {
	g.f.t.Helper()
	for _, h := range g.hosts {
		g.f.report(h, selfUpdate, version, problem)
	}
}

// offered returns the hosts that are told of an update.
func (g *group) offered() (out []*testhost.Host) {
	g.f.t.Helper()
	if err := g.f.srv.advanceUpdate(g.f.t.Context()); err != nil {
		g.f.t.Fatal(err)
	}
	for _, h := range g.hosts {
		if g.f.desired(h).Update != nil {
			out = append(out, h)
		}
	}
	return out
}

// pass lets time go by in steps, with the hosts in touch all along.
func (g *group) pass(d time.Duration) {
	g.f.t.Helper()
	for ; d > 0; d -= 5 * time.Minute {
		pass(min(d, 5*time.Minute))
		for _, h := range g.hosts {
			if err := g.f.srv.store.Seen(g.f.t.Context(), mustHost(g.f, h), "127.0.0.1"); err != nil {
				g.f.t.Fatal(err)
			}
		}
		if err := g.f.srv.advanceUpdate(g.f.t.Context()); err != nil {
			g.f.t.Fatal(err)
		}
	}
	for _, h := range g.hosts {
		if err := h.Login(g.f.t.Context()); err != nil {
			g.f.t.Fatal(err)
		}
	}
}

func (f *fleet) updates() (u webUpdateInfo) {
	f.t.Helper()
	f.staff().get("/updates", &u)
	return u
}

func TestUpdateIsSpreadOut(t *testing.T) { synctest.Test(t, testUpdateIsSpreadOut) }

func testUpdateIsSpreadOut(t *testing.T) {
	f := newFleet(t, withUpdate)
	g := f.group(8) // one every three hours
	before := f.desired(g.hosts[0]).Generation
	first := g.offered()
	if len(first) != 1 {
		t.Fatalf("%d were offered it at once", len(first))
	}
	d := f.desired(first[0])
	u, err := release.OpenUpdate(d.Update, f.srv.cfg.Keys())
	if err != nil || u.Version != "v2" || d.Generation == before && first[0] == g.hosts[0] {
		t.Errorf("%+v %v", d, err)
	}
	g.pass(6*time.Hour + 10*time.Minute)
	if n := len(g.offered()); n != 3 {
		t.Errorf("after six hours: %d", n)
	}
	if u := f.updates(); u.Behind != 8 || u.Offered != 3 || u.Current != 0 || u.Version != "v2" {
		t.Errorf("updates = %+v", u)
	}
	// A restart neither forgets nor hurries.
	f.stop()
	f.start()
	if n := len(g.offered()); n != 3 {
		t.Errorf("after a restart: %d", n)
	}
	g.pass(18 * time.Hour)
	if n := len(g.offered()); n != 8 {
		t.Errorf("after a day: %d", n)
	}
	g.report(api.SelfUpdateOn, "v2", "")
	if u := f.updates(); u.Behind != 0 || u.Current != 8 {
		t.Errorf("updates = %+v", u)
	}
	if m := f.staff().machine(g.hosts[0].Token.HostID); m.Agent.Version != "v2" || !*m.Agent.Current || m.Agent.Offered != "" || m.State.Key != "running" {
		t.Errorf("%+v %+v", m.Agent, m.State)
	}
}

// After a long silence of the service, hosts still take turns.
func TestNoBurstAfterSilence(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		last  time.Duration // ago
		total int
		want  int
	}{
		{0, 24, 0}, {59 * time.Minute, 24, 0}, {time.Hour, 24, 1}, {1000 * time.Hour, 24, 1}, {time.Hour, 0, 0},
		{time.Minute, 14400, 10}, {1000 * time.Hour, 14400, 21},
	} {
		if n, _ := due(now, now.Add(-tc.last), 24*time.Hour, tc.total); n != tc.want {
			t.Errorf("%+v: %d", tc, n)
		}
	}
	// A minute at a time, a large fleet is done when it should be.
	last, n := now, 0
	for i := range 24 * 60 {
		var k int
		k, last = due(now.Add(time.Duration(i+1)*time.Minute), last, 24*time.Hour, 1000)
		n += k
	}
	if n < 999 || n > 1001 {
		t.Errorf("%d of 1000 in a day", n)
	}
}

// A last offer after now, as when the clock went back, neither stops the
// service nor the update.
func TestUpdateAfterTheClockWentBack(t *testing.T) { synctest.Test(t, testUpdateAfterTheClockWentBack) }

func testUpdateAfterTheClockWentBack(t *testing.T) {
	f := newFleet(t, withUpdate)
	g := f.group(8) // one every three hours
	if n := len(g.offered()); n != 1 {
		t.Fatalf("%d were offered it at once", n)
	}
	st := f.srv.update.Load()
	must(t, f.srv.store.Offer(t.Context(), st.update.Digest, st.update.Version, nil, time.Now().Add(24*time.Hour)))
	f.stop()
	f.start()
	if n := len(g.offered()); n > 2 {
		t.Errorf("after the clock went back: %d", n)
	}
	g.pass(6*time.Hour + 10*time.Minute)
	if n := len(g.offered()); n < 3 || n > 4 {
		t.Errorf("six hours later: %d", n)
	}
	for _, last := range []time.Duration{time.Minute, time.Hour, 1000 * time.Hour} {
		now := time.Now()
		if n, next := due(now, now.Add(last), 24*time.Hour, 24); n < 0 || n > 1 || next.After(now) {
			t.Errorf("last offer %v from now: %d, next %v", last, n, next.Sub(now))
		}
	}
}

func TestUpdateStopsAfterFailures(t *testing.T) { synctest.Test(t, testUpdateStopsAfterFailures) }

func testUpdateStopsAfterFailures(t *testing.T) {
	f := newFleet(t, withUpdate)
	g := f.group(6)
	g.pass(13 * time.Hour)
	offered := g.offered()
	if len(offered) != 4 {
		t.Fatalf("offered %d", len(offered))
	}
	f.report(offered[0], api.SelfUpdateOn, "v1", "the download failed")
	f.report(offered[1], api.SelfUpdateOn, "v1", "the new version did not start")
	// Errors of hosts that were not offered it, or do not update, do not count.
	for _, h := range g.hosts {
		if !slices.Contains(offered, h) {
			f.report(h, api.SelfUpdateOn, "v1", "an old error")
			break
		}
	}
	f.report(offered[2], api.SelfUpdatePackage, "v1", "a package manager looks after this")
	// Nor does one about another update, from a host that was offered this one.
	f.reportAbout(offered[2], api.SelfUpdateOn, "v1", "that one failed, too", "sha256:another")
	if n := len(g.offered()); n != 4 {
		t.Fatalf("stopped too early: %d", n)
	}
	if u := f.updates(); len(u.Failing) != 3 {
		t.Errorf("failing = %+v", u.Failing)
	}
	waiting := f.wait(offered[3], f.desired(offered[3]).Generation)
	f.report(offered[2], api.SelfUpdateOn, "v1", "no space")
	if a := get(t, waiting); a.err != nil || a.d == nil || a.d.Update != nil {
		t.Errorf("a host that waited: %+v %v", a.d, a.err)
	}
	if n := len(g.offered()); n != 0 {
		t.Fatalf("%d are still offered it", n)
	}
	u := f.updates()
	if u.StoppedAt == nil || !strings.HasPrefix(u.Reason, "3 machines could not install it: ") || len(u.Failing) != 4 {
		t.Errorf("updates = %+v", u)
	}
	stan := f.staff()
	if m := stan.machine(offered[3].Token.HostID); !strings.Contains(m.Agent.Text, "is stopped") {
		t.Errorf("agent = %+v", m.Agent)
	}
	f.stop()
	f.start()
	g.pass(6 * time.Hour)
	if n := len(g.offered()); n != 0 {
		t.Fatalf("offered to %d after a restart", n)
	}
	stan = f.staff()
	stan.expect(409, "POST", "/updates/resume", map[string]any{"digest": "another"}, nil)
	stan.post("/updates/resume", map[string]any{"digest": u.Digest})
	stan.expect(409, "POST", "/updates/resume", map[string]any{"digest": u.Digest}, nil)
	// It starts over, and the old reports do not stop it again.
	g.pass(5 * time.Minute)
	if n := len(g.offered()); n == 0 || n > 2 {
		t.Errorf("after resuming: %d", n)
	}
	if u := f.updates(); u.StoppedAt != nil {
		t.Errorf("updates = %+v", u)
	}
	var actions []string
	for _, e := range f.audit(store.AuditFilter{Events: []string{"fleet.update.found", "fleet.update.stopped", "fleet.update.resumed"}}) {
		actions = append(actions, e.Actor.Name+" "+e.Action)
	}
	if !slices.Equal(actions, []string{"stan resumed an update of htc-zygote", "this service stopped an update of htc-zygote",
		"this service found an update of htc-zygote"}) {
		t.Errorf("%q", actions)
	}
	// The next update starts with a clean slate.
	f.putUpdate("v3", f.key)
	g.pass(5 * time.Minute)
	if u := f.updates(); u.Version != "v3" || u.StoppedAt != nil || u.Offered == 0 {
		t.Errorf("updates = %+v", u)
	}
}

func TestUpdateInstalledWithAProblem(t *testing.T) { synctest.Test(t, testUpdateInstalledWithAProblem) }

// A host that runs the update and says what is wrong with its installation
// has not failed to install it.
func testUpdateInstalledWithAProblem(t *testing.T) {
	f := newFleet(t, withUpdate)
	g := f.group(6)
	g.pass(13 * time.Hour)
	offered := g.offered()
	if len(offered) != 4 {
		t.Fatalf("offered %d", len(offered))
	}
	const stale = "version v2 is in use, but /etc/systemd/system/htc-zygote.service is from another version; run the installer again"
	// Hosts from before InstallProblem say it as an UpdateError, as many as
	// would stop the update.
	for _, h := range []*testhost.Host{offered[0], offered[2], offered[3]} {
		f.report(h, api.SelfUpdateOn, "v2", stale)
	}
	// A newer one says it as InstallProblem.
	offered[1].Machine.Zygote = "v2"
	s, err := offered[1].StatusFor(f.desired(offered[1]))
	if err != nil {
		t.Fatal(err)
	}
	s.InstallProblem = stale
	if err := offered[1].Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if n := len(g.offered()); n == 0 {
		t.Fatal("the update stopped")
	}
	if u := f.updates(); u.StoppedAt != nil || len(u.Failing) != 0 {
		t.Errorf("updates = %+v", u)
	}
	stan := f.staff()
	for _, h := range offered {
		m := stan.machine(h.Token.HostID)
		if m.InstallProblem != stale || m.Agent.Error != "" {
			t.Errorf("%s: install problem %q, agent %+v", h.Token.HostID, m.InstallProblem, m.Agent)
		}
	}
	// The same words from a host that does not run the update are a failure.
	f.report(offered[0], api.SelfUpdateOn, "v1", stale)
	if u := f.updates(); len(u.Failing) != 1 {
		t.Errorf("failing = %+v", u.Failing)
	}
	if m := stan.machine(offered[0].Token.HostID); m.InstallProblem != "" || m.Agent.Error != stale {
		t.Errorf("install problem %q, agent %+v", m.InstallProblem, m.Agent)
	}
}

func TestUpdateRules(t *testing.T) { synctest.Test(t, testUpdateRules) }

func testUpdateRules(t *testing.T) {
	f := newFleet(t, withUpdate, func(f *fleet) {
		f.commit(map[string]any{"fleet.json": profile{"updates": profile{"only_profiles": []string{"other"}, "spread": "1h"}}})
	})
	stan := f.staff()
	g := f.group(6)
	for _, h := range g.hosts[:2] {
		stan.post("/machines/"+h.Token.HostID+"/profile", map[string]any{"profile": "other"})
	}
	g.pass(2 * time.Hour)
	if got := g.offered(); len(got) != 2 || got[0] != g.hosts[0] || got[1] != g.hosts[1] {
		t.Fatalf("with one profile: %d", len(got))
	}
	if m := f.staff().machine(g.hosts[5].Token.HostID); !strings.Contains(m.Agent.Text, "Not included in the rollout") {
		t.Errorf("agent = %+v", m.Agent)
	}
	// Opening it to the others does not reach them all at once.
	f.commit(map[string]any{"fleet.json": profile{"updates": profile{"spread": "1h"}}})
	f.srv.Sync(t.Context())
	if n := len(g.offered()); n > 3 {
		t.Errorf("at once: %d", n)
	}
	g.pass(time.Hour)
	if n := len(g.offered()); n != 6 {
		t.Errorf("after an hour: %d", n)
	}
	f.commit(map[string]any{"fleet.json": profile{"updates": profile{"offer": false}}})
	waiting := f.wait(g.hosts[0], f.desired(g.hosts[0]).Generation)
	f.srv.Sync(t.Context())
	if a := get(t, waiting); a.err != nil || a.d == nil || a.d.Update != nil {
		t.Errorf("switched off: %+v %v", a.d, a.err)
	}
	if n := len(g.offered()); n != 0 {
		t.Errorf("switched off: %d", n)
	}
	if u := f.updates(); u.Offer || u.Behind != 6 || u.Offered != 0 {
		t.Errorf("updates = %+v", u)
	}
}

// Hosts that will not act on an update are told of it without a turn, and
// silent ones are left out until they are back.
func TestUpdateTurns(t *testing.T) { synctest.Test(t, testUpdateTurns) }

func testUpdateTurns(t *testing.T) {
	f := newFleet(t, withUpdate)
	g := f.group(5)
	f.report(g.hosts[0], api.SelfUpdatePackage, "v1", "")
	f.report(g.hosts[1], api.SelfUpdateOff, "v1", "")
	if n := len(g.offered()); n != 3 {
		t.Errorf("offered %d", n)
	}
	u := f.updates()
	if u.Package != 1 || u.Off != 1 || u.Offered != 1 || u.Behind != 5 {
		t.Errorf("updates = %+v", u)
	}
	stan := f.staff()
	for i, want := range []string{"Updated by the package manager.", "Updates turned off by the owner."} {
		if m := stan.machine(g.hosts[i].Token.HostID); m.Agent.Text != want || m.Agent.Offered != "v2" {
			t.Errorf("agent = %+v", m.Agent)
		}
	}
	pass(20 * time.Hour)
	if err := f.srv.advanceUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if u := f.updates(); u.Offered != 1 {
		t.Errorf("silent machines were offered it: %+v", u)
	}
}

// Without a good update the builds are served as before.
func TestBadUpdate(t *testing.T) {
	stranger := testhost.New("", "").Key
	for name, tc := range map[string]struct {
		change func(f *fleet)
		want   string
	}{
		"missing":        {func(f *fleet) { _ = os.Remove(filepath.Join(f.cfg.ZygoteDir, "update.json")) }, "there is no update.json"},
		"another key":    {func(f *fleet) { f.putUpdate("v2", stranger) }, "not signed by a trusted key"},
		"not JSON":       {func(f *fleet) { f.overwrite("update.json", "{") }, "update.json: "},
		"another build":  {func(f *fleet) { f.overwrite("htc-zygote-linux-arm64", "other") }, "not for exactly the builds"},
		"one build more": {func(f *fleet) { f.overwrite("htc-zygote-linux-amd64", "other") }, "not for exactly the builds"},
		"a signed release": {func(f *fleet) {
			f.overwrite("update.json", string(readFile(f.t, filepath.Join(f.repo, "releases/1.json"))))
		}, "not signed"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFleet(t, withUpdate, func(f *fleet) {
				f.opts.Installer = func(InstallerParams) ([]byte, error) { return []byte("#!/bin/sh\n"), nil }
				tc.change(f)
			})
			g := f.group(1)
			if len(g.offered()) != 0 {
				t.Error("it was offered")
			}
			if u := f.updates(); !strings.Contains(u.Problem, tc.want) || u.Version != "" {
				t.Errorf("updates = %+v", u)
			}
			nobody := &browser{f: f}
			for _, p := range []string{"/install.sh", "/download/htc-zygote-linux-arm64"} {
				if status, _ := nobody.request("GET", p, nil); status != 200 {
					t.Errorf("%s: %d", p, status)
				}
			}
			// Put right without a restart.
			_ = os.Remove(filepath.Join(f.cfg.ZygoteDir, "htc-zygote-linux-amd64"))
			f.putUpdate("v2", f.key)
			if len(g.offered()) != 1 {
				t.Error("not offered after the repair")
			}
		})
	}
	f := newFleet(t)
	if u := f.updates(); !strings.Contains(u.Problem, "without builds") {
		t.Errorf("updates = %+v", u)
	}
}

func (f *fleet) overwrite(name, data string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.cfg.ZygoteDir, name), []byte(data), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // in a test's directory
	if err != nil {
		t.Fatal(err)
	}
	return b
}
