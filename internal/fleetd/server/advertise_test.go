package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
	"github.com/bbockelm/htc-fleet/release"
)

// sending is what a fake collector was sent at once.
type sending struct {
	cmd commands.CommandType
	ads []*classad.ClassAd
}

// fakeCollector records what it is sent.
type fakeCollector struct {
	mu   sync.Mutex
	got  []sending
	fail bool
}

func (c *fakeCollector) send(_ context.Context, ads []*classad.ClassAd, cmd commands.CommandType) []error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, sending{cmd, ads})
	errs := make([]error, len(ads))
	if c.fail {
		for i := range errs {
			errs[i] = context.DeadlineExceeded
		}
	}
	return errs
}

// take returns what was sent since it was last called.
func (c *fakeCollector) take() []sending {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.got
	c.got = nil
	return out
}

// names are the Names of the ads of a type.
func names(ads []*classad.ClassAd, myType string) []string {
	var out []string
	for _, ad := range ads {
		if t, _ := ad.EvaluateAttrString("MyType"); t == myType {
			n, _ := ad.EvaluateAttrString("Name")
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

func adNamed(t *testing.T, ads []*classad.ClassAd, name string) *classad.ClassAd {
	t.Helper()
	for _, ad := range ads {
		if n, _ := ad.EvaluateAttrString("Name"); n == name {
			return ad
		}
	}
	t.Fatalf("no ad named %s", name)
	return nil
}

// withPools adds a release with a pool and profiles that use it.
func withPools(f *fleet) {
	r := testRelease("p")
	r.Variables["pool"] = release.Variable{Type: "string", Default: ptr("cm.example.org")}
	f.commit(map[string]any{
		"releases/p.json":       r,
		"profiles/here.json":    profile{"release": "r/p"},
		"profiles/port.json":    profile{"release": "r/p", "values": profile{"pool": "CM.Example.org.:9618"}},
		"profiles/there.json":   profile{"release": "r/p", "values": profile{"pool": "cm.example.org:9619"}},
		"profiles/garbage.json": profile{"release": "r/p", "values": profile{"pool": "cm.example.org/x"}},
	})
}

// reportWith sends a status that matches what the host is told, changed by
// change.
func reportWith(f *fleet, h *testhost.Host, change func(*api.Status)) {
	f.t.Helper()
	s, err := h.StatusFor(f.desired(h))
	if err != nil {
		f.t.Fatal(err)
	}
	if change != nil {
		change(s)
	}
	if err := h.Report(f.t.Context(), s); err != nil {
		f.t.Fatal(err)
	}
}

func testAdvertiser(f *fleet, c *fakeCollector) *advertiser {
	return &advertiser{s: f.srv, pools: map[string]bool{"cm.example.org:9618": true}, interval: 5 * time.Minute,
		prompt: make(chan struct{}, 1), send: c.send, sent: map[string]string{}}
}

func TestHostAds(t *testing.T) {
	f := newFleet(t, withPools)
	olive, stan := f.owner(), f.staff()
	hosts := map[string]*testhost.Host{}
	for _, p := range []string{"default", "here", "port", "there", "garbage"} {
		h := f.joined(olive, p)
		if p != "default" {
			stan.post("/machines/"+h.Token.HostID+"/profile", map[string]any{"profile": p})
		}
		reportWith(f, h, nil)
		hosts[p] = h
	}
	quiet := f.joined(olive, "quiet") // never reports
	waiting := f.awaiting("waiting")
	id := func(p string) string { return hosts[p].Token.HostID }

	c := &fakeCollector{}
	a := testAdvertiser(f, c)
	a.round(t.Context(), true)
	got := c.take()
	if len(got) != 1 || got[0].cmd != commands.UPDATE_AD_GENERIC {
		t.Fatalf("sent %+v", got)
	}
	checkFirstRound(t, got[0].ads, hosts, quiet.Token.HostID, waiting.Token.HostID, f.url)

	// Nothing changed, so nothing is sent.
	a.round(t.Context(), false)
	if got := c.take(); len(got) != 0 {
		t.Errorf("sent %d times without a change", len(got))
	}
	// Counts and the time it was last heard from are no change.
	reportWith(f, hosts["here"], func(s *api.Status) { s.LogsWaiting = 40 })
	a.round(t.Context(), false)
	if got := c.take(); len(got) != 0 {
		t.Errorf("sent %d times for a count", len(got))
	}
	// A problem is.
	reportWith(f, hosts["here"], func(s *api.Status) { s.DockerProblem, s.LogsWaiting = "cannot reach Docker", 40 })
	a.round(t.Context(), false)
	got = c.take()
	if len(got) != 1 || !slices.Equal(names(got[0].ads, HostAdType), []string{id("here")}) || len(names(got[0].ads, SelfAdType)) != 1 {
		t.Fatalf("after a problem, sent %+v", got)
	}
	if v, _ := got[0].ads[0].EvaluateAttrString("FleetDockerProblem"); v != "cannot reach Docker" {
		t.Errorf("FleetDockerProblem = %q", v)
	}
	if v, _ := got[0].ads[0].EvaluateAttrInt("FleetLogsWaiting"); v != 40 {
		t.Errorf("FleetLogsWaiting = %d", v)
	}

	// A revoked machine, and one that moved to another pool, are removed
	// once.
	olive.post("/machines/"+id("here")+"/revoke", map[string]any{})
	stan.post("/machines/"+id("port")+"/profile", map[string]any{"profile": "there"})
	a.round(t.Context(), false)
	got = c.take()
	if len(got) != 2 || got[0].cmd != commands.UPDATE_AD_GENERIC || got[1].cmd != commands.INVALIDATE_ADS_GENERIC {
		t.Fatalf("sent %+v", got)
	}
	if n := names(got[0].ads, HostAdType); len(n) != 0 {
		t.Errorf("sent %v", n)
	}
	gone := []string{id("here"), id("port")}
	slices.Sort(gone)
	if n := names(got[1].ads, "Query"); !slices.Equal(n, gone) {
		t.Errorf("invalidated %v, want %v", n, gone)
	}
	q := got[1].ads[0]
	if tt, _ := q.EvaluateAttrString("TargetType"); tt != HostAdType {
		t.Errorf("TargetType = %q", tt)
	}
	if req, ok := q.Lookup("Requirements"); !ok || strings.Trim(req.String(), "()") != `Name == "`+gone[0]+`"` {
		t.Errorf("Requirements = %v", req)
	}
	a.round(t.Context(), false)
	if got := c.take(); len(got) != 0 {
		t.Errorf("sent %d more times", len(got))
	}

	// After a restart, a machine revoked lately is removed again, in case
	// that did not reach the collector.
	b := testAdvertiser(f, c)
	b.round(t.Context(), true)
	got = c.take()
	if len(got) != 2 || !slices.Equal(names(got[1].ads, "Query"), []string{id("here")}) {
		t.Errorf("after a restart, sent %+v", got)
	}

	// What failed to go is sent again in the next round.
	c.fail = true
	reportWith(f, hosts["default"], func(s *api.Status) { s.SendProblem = "the service answered: trouble" })
	b.round(t.Context(), false)
	c.fail = false
	b.round(t.Context(), false)
	b.round(t.Context(), false)
	got = c.take()
	if len(got) != 2 || !slices.Equal(names(got[1].ads, HostAdType), []string{id("default")}) {
		t.Errorf("after a failure, sent %+v", got)
	}
}

// checkFirstRound checks the ads of TestHostAds's machines.
func checkFirstRound(t *testing.T, ads []*classad.ClassAd, hosts map[string]*testhost.Host, quiet, waiting, url string) {
	t.Helper()
	id := func(p string) string { return hosts[p].Token.HostID }
	want := []string{id("default"), id("here"), id("port"), quiet}
	slices.Sort(want)
	if n := names(ads, HostAdType); !slices.Equal(n, want) {
		t.Errorf("advertised %v, want %v (not %s, %s, %s)", n, want, id("there"), id("garbage"), waiting)
	}
	if n := names(ads, SelfAdType); !slices.Equal(n, []string{fleetAddr}) {
		t.Errorf("its own ad: %v", n)
	}

	checkHostAd(t, adNamed(t, ads, id("here")), id("here"))
	if _, ok := adNamed(t, ads, id("default")).Lookup("FleetPool"); ok {
		t.Error("a machine without a pool has FleetPool")
	}
	if st, _ := adNamed(t, ads, quiet).EvaluateAttrString("FleetState"); st != "updating" {
		t.Errorf("a machine that never reported is %q", st)
	}
	// Nothing about its owner, whom every user of the pool would see.
	for _, ad := range ads {
		if s := strings.ToLower(ad.String()); strings.Contains(s, "olive") || strings.Contains(s, "otto") {
			t.Errorf("an ad names the owner: %s", ad)
		}
	}

	checkSelfAd(t, adNamed(t, ads, fleetAddr), url)
}

// checkHostAd checks the ad of a machine of profile "here" that runs.
func checkHostAd(t *testing.T, ad *classad.ClassAd, id string) {
	t.Helper()
	for name, want := range map[string]any{
		"MyType": HostAdType, "Name": id, "ClassAdLifetime": int64(900), "FleetState": "running",
		"FleetStateText": "It runs what it should.", "Machine": "here", "FleetProfile": "here", "FleetPool": "cm.example.org",
		"FleetSuspended": false, "FleetZygoteVersion": "test", "FleetProduct": "Test Machine", "FleetGPU": "Test GPU",
		"FleetArch": "arm64", "FleetOS": "Test Linux 1", "FleetRolledBack": false, "FleetOwnerPaused": false,
		"FleetSelfUpdate": api.SelfUpdateOn, "FleetSendsLogs": true, "FleetAuditWaiting": int64(0), "FleetLogsWaiting": int64(0),
	} {
		v := ad.EvaluateAttr(name)
		var have any
		switch want.(type) {
		case string:
			have, _ = v.StringValue()
		case bool:
			have, _ = v.BoolValue()
		case int64:
			have, _ = v.IntValue()
		}
		if have != want {
			t.Errorf("%s = %v, want %#v", name, v, want)
		}
	}
	if v, ok := ad.EvaluateAttrInt("FleetLastHeardFrom"); !ok || time.Since(time.Unix(v, 0)) > time.Minute {
		t.Errorf("FleetLastHeardFrom = %d", v)
	}
	if v := ad.EvaluateAttr("MyAddress"); !v.IsUndefined() {
		t.Errorf("MyAddress = %v", v)
	}
	if _, ok := ad.EvaluateAttrString("FleetGeneration"); !ok {
		t.Error("no FleetGeneration")
	}
	for _, absent := range []string{"FleetRefused", "FleetUpdateError", "FleetFailedComponents", "FleetDockerProblem", "FleetSendProblem"} {
		if _, ok := ad.Lookup(absent); ok {
			t.Errorf("%s is there, and empty", absent)
		}
	}
}

// checkSelfAd checks htc-fleetd's own ad.
func checkSelfAd(t *testing.T, self *classad.ClassAd, url string) {
	t.Helper()
	for name, want := range map[string]int64{"FleetHostsRunning": 5, "FleetHostsUpdating": 1, "FleetHostsNew": 0, "FleetHostsAwaiting": 1, "FleetHostsRolledBack": 0,
		"FleetHostsAdvertised": 4, "ClassAdLifetime": 900} {
		if v, ok := self.EvaluateAttrInt(name); !ok || v != want {
			t.Errorf("%s = %d, want %d", name, v, want)
		}
	}
	if u, _ := self.EvaluateAttrString("FleetURL"); u != url {
		t.Errorf("FleetURL = %q", u)
	}
	if v, ok := self.EvaluateAttrString("FleetCommit"); !ok || len(v) != 40 {
		t.Errorf("FleetCommit = %q", v)
	}
}

func TestAdvertisingRuns(t *testing.T) {
	condorConfig := filepath.Join(t.TempDir(), "condor_config")
	must(t, os.WriteFile(condorConfig, nil, 0o600))
	// Reading HTCondor's configuration looks up the host's names, and the
	// resolver must not be set up first in a bubble, which would keep it.
	if _, err := (&config.Config{Audit: config.Audit{CondorConfig: condorConfig}}).HTCondor(); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) { testAdvertisingRuns(t, condorConfig) })
}

func testAdvertisingRuns(t *testing.T, condorConfig string) {
	c := &fakeCollector{}
	f := newFleet(t, func(f *fleet) {
		f.cfg.Advertise = config.Advertise{Collectors: []string{"cm.example.org"}, Interval: config.Duration(5 * time.Minute)}
		f.cfg.Audit.CondorConfig = condorConfig
		f.opts.advertise = c.send
	})
	synctest.Wait()
	got := c.take()
	if len(got) != 1 || len(got[0].ads) != 1 {
		t.Fatalf("at the start, sent %+v", got)
	}

	start := time.Now()
	olive := f.owner()
	h := f.joined(olive, "one")
	reportWith(f, h, nil)
	time.Sleep(time.Minute)
	got = c.take()
	if len(got) != 1 || !slices.Equal(names(got[0].ads, HostAdType), []string{h.Token.HostID}) {
		t.Fatalf("after a machine joined, sent %+v", got)
	}
	// The ad says it runs: the changes went together.
	if st, _ := got[0].ads[0].EvaluateAttrString("FleetState"); st != "running" {
		t.Errorf("sent %q", st)
	}

	// The machine falls silent: it is offline within a minute or two.
	time.Sleep(offlineAfter + 2*time.Minute)
	var states []string
	for _, s := range c.take() {
		for _, ad := range s.ads {
			if st, ok := ad.EvaluateAttrString("FleetState"); ok {
				states = append(states, st)
			}
		}
	}
	// Full rounds every five minutes, and one change.
	if n := len(states); n < int((offlineAfter+time.Minute)/(5*time.Minute)) || states[len(states)-1] != "offline" || !slices.Contains(states, "running") {
		t.Errorf("sent %v in %v", states, time.Since(start))
	}

	// Many changes at once go together, and not more than twice a minute.
	must(t, h.Login(t.Context()))
	for i := range 20 {
		reportWith(f, h, func(s *api.Status) { s.DockerProblem = fmt.Sprint("problem ", i) })
		time.Sleep(time.Second)
	}
	time.Sleep(time.Minute)
	got = c.take()
	if len(got) == 0 || len(got) > 4 {
		t.Fatalf("sent %d times for 20 changes in 20s", len(got))
	}
	if p, _ := adNamed(t, got[len(got)-1].ads, h.Token.HostID).EvaluateAttrString("FleetDockerProblem"); p != "problem 19" {
		t.Errorf("sent %q last", p)
	}

	// On stopping, the ads are left to expire.
	f.stop()
	for _, s := range c.take() {
		if s.cmd == commands.INVALIDATE_ADS_GENERIC {
			t.Error("invalidated on stopping")
		}
	}
}
