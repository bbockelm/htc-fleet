package server

import (
	"context"
	"errors"
	"maps"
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
	collector string
	cmd       commands.CommandType
	ads       []*classad.ClassAd
	at        time.Time
}

// fakeCollector records what it is sent.
type fakeCollector struct {
	mu   sync.Mutex
	got  []sending
	down map[string]bool                 // collectors that cannot be reached
	hang map[string]bool                 // collectors that never answer
	fail map[commands.CommandType]string // the collector that refuses a command
	// dials counts connections. As HTCondor's client does, a collector that
	// is down is dialled again for each ad.
	dials map[string]int
}

func (c *fakeCollector) send(ctx context.Context, collector string, ads []*classad.ClassAd, cmd commands.CommandType) []error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dials == nil {
		c.dials = map[string]int{}
	}
	c.got = append(c.got, sending{collector, cmd, ads, time.Now()})
	errs := make([]error, len(ads))
	if c.hang[collector] {
		c.mu.Unlock()
		<-ctx.Done()
		c.mu.Lock()
		for i := range errs {
			errs[i] = ctx.Err()
		}
		return errs
	}
	switch {
	case c.down[collector]:
		c.dials[collector] += len(ads)
		for i := range errs {
			errs[i] = errors.New("connection refused")
		}
	case c.fail[cmd] == collector:
		c.dials[collector]++
		for i := range errs {
			errs[i] = errors.New("refused")
		}
	default:
		c.dials[collector]++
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

func (c *fakeCollector) setDown(collector string, down bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down == nil {
		c.down = map[string]bool{}
	}
	c.down[collector] = down
}

func (c *fakeCollector) setHang(collector string, hang bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hang == nil {
		c.hang = map[string]bool{}
	}
	c.hang[collector] = hang
}

func (c *fakeCollector) setFail(fail map[commands.CommandType]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fail = fail
}

func (c *fakeCollector) dialled(collector string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dials[collector]
}

// to returns the ads that were sent to a collector with a command.
func to(got []sending, collector string, cmd commands.CommandType) []*classad.ClassAd {
	var out []*classad.ClassAd
	for _, s := range got {
		if s.collector == collector && s.cmd == cmd {
			out = append(out, s.ads...)
		}
	}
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

func sorted(s ...string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}

func adNamed(t *testing.T, ads []*classad.ClassAd, name string) *classad.ClassAd {
	t.Helper()
	for _, ad := range slices.Backward(ads) {
		if n, _ := ad.EvaluateAttrString("Name"); n == name {
			return ad
		}
	}
	t.Fatalf("no ad named %s", name)
	return nil
}

// The collectors of the tests.
const (
	cmA = "cm.example.org:9618"
	cmB = "cm.example.org:9619"
	cmC = "<cm.example.org:9618?sock=collector2>"
)

// withPools adds a release with a pool and profiles that use it.
func withPools(f *fleet) {
	r := testRelease("p")
	r.Variables["pool"] = release.Variable{Type: "string", Default: ptr("cm.example.org"), Pattern: `[A-Za-z0-9._:/@,?=<> -]*`}
	f.commit(map[string]any{
		"releases/p.json":       r,
		"profiles/here.json":    profile{"release": "r/p"},
		"profiles/port.json":    profile{"release": "r/p", "values": profile{"pool": "CM.Example.org.:9618"}},
		"profiles/there.json":   profile{"release": "r/p", "values": profile{"pool": "cm.example.org:9619"}},
		"profiles/garbage.json": profile{"release": "r/p", "values": profile{"pool": "cm.example.org/x"}},
		"profiles/list.json":    profile{"release": "r/p", "values": profile{"pool": "cm.example.org:9619, cm.example.org?sock=collector2"}},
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

func testAdvertiser(f *fleet, c *fakeCollector, collectors ...string) *advertiser {
	a := &advertiser{s: f.srv, interval: 5 * time.Minute, prompt: make(chan struct{}, 1), send: c.send,
		applied: map[string]applied{}, releases: map[string]*release.Release{}}
	for _, s := range collectors {
		addr, err := config.ParseCollector(s)
		if err != nil {
			f.t.Fatal(err)
		}
		a.targets = append(a.targets, &target{addr: addr.String(), jobs: make(chan job, 1), sent: map[string]string{}, failing: true})
	}
	return a
}

// joinedOn is a machine of a profile that runs what it is told.
func joinedOn(f *fleet, owner, staff *browser, profileName string) *testhost.Host {
	f.t.Helper()
	h := f.joined(owner, profileName)
	if profileName != "default" {
		staff.post("/machines/"+h.Token.HostID+"/profile", map[string]any{"profile": profileName})
	}
	reportWith(f, h, nil)
	return h
}

func TestHostAds(t *testing.T) {
	f := newFleet(t, withPools)
	olive, stan := f.owner(), f.staff()
	hosts := map[string]*testhost.Host{}
	for _, p := range []string{"default", "here", "port", "there", "garbage"} {
		hosts[p] = joinedOn(f, olive, stan, p)
	}
	quiet := f.joined(olive, "quiet") // never reports, so what it runs is not known
	waiting := f.awaiting("waiting")
	id := func(p string) string { return hosts[p].Token.HostID }

	c := &fakeCollector{}
	a := testAdvertiser(f, c, "cm.example.org")
	a.round(t.Context(), true)
	ads := to(c.take(), cmA, commands.UPDATE_AD_GENERIC)
	if n := names(ads, HostAdType); !slices.Equal(n, sorted(id("default"), id("here"), id("port"))) {
		t.Errorf("advertised %v (not %s, %s, %s, %s)", n, id("there"), id("garbage"), quiet.Token.HostID, waiting.Token.HostID)
	}
	if n := names(ads, SelfAdType); !slices.Equal(n, []string{fleetAddr}) {
		t.Errorf("its own ad: %v", n)
	}
	checkHostAd(t, adNamed(t, ads, id("here")), id("here"))
	if _, ok := adNamed(t, ads, id("default")).Lookup("FleetPool"); ok {
		t.Error("a machine without a pool has FleetPool")
	}
	// Nothing about its owner, whom every user of the pool would see.
	for _, ad := range ads {
		if s := strings.ToLower(ad.String()); strings.Contains(s, "olive") || strings.Contains(s, "otto") {
			t.Errorf("an ad names the owner: %s", ad)
		}
	}
	checkSelfAd(t, adNamed(t, ads, fleetAddr), f.url)

	// Nothing changed, so nothing is sent.
	a.round(t.Context(), false)
	if got := c.take(); len(got) != 0 {
		t.Errorf("sent %d times without a change", len(got))
	}
	// Counts, and the text of a problem, are no change.
	reportWith(f, hosts["here"], func(s *api.Status) { s.LogsWaiting, s.DockerProblem = 40, "cannot reach Docker at 192.0.2.1" })
	a.round(t.Context(), false)
	reportWith(f, hosts["here"], func(s *api.Status) { s.LogsWaiting, s.DockerProblem = 40, "cannot reach Docker at 192.0.2.2" })
	a.round(t.Context(), false)
	got := c.take()
	if len(got) != 1 || !slices.Equal(names(got[0].ads, HostAdType), []string{id("here")}) {
		t.Fatalf("after a problem, sent %+v", got)
	}
	if v, _ := adNamed(t, got[0].ads, id("here")).EvaluateAttrBool("FleetDockerFailing"); !v {
		t.Error("FleetDockerFailing is false")
	}
	if v, _ := adNamed(t, got[0].ads, id("here")).EvaluateAttrInt("FleetLogsWaiting"); v != 40 {
		t.Errorf("FleetLogsWaiting = %d", v)
	}

	// A revoked machine, and one that moved to another pool, are removed
	// once.
	olive.post("/machines/"+id("here")+"/revoke", map[string]any{})
	stan.post("/machines/"+id("port")+"/profile", map[string]any{"profile": "there"})
	reportWith(f, hosts["port"], nil)
	a.round(t.Context(), false)
	got = c.take()
	if n := names(to(got, cmA, commands.UPDATE_AD_GENERIC), HostAdType); len(n) != 0 {
		t.Errorf("sent %v", n)
	}
	gone := sorted(id("here"), id("port"))
	queries := to(got, cmA, commands.INVALIDATE_ADS_GENERIC)
	if n := names(queries, "Query"); !slices.Equal(n, gone) {
		t.Fatalf("invalidated %v, want %v", n, gone)
	}
	if tt, _ := queries[0].EvaluateAttrString("TargetType"); tt != HostAdType {
		t.Errorf("TargetType = %q", tt)
	}
	if req, ok := queries[0].Lookup("Requirements"); !ok || strings.Trim(req.String(), "()") != `Name == "`+gone[0]+`"` {
		t.Errorf("Requirements = %v", req)
	}
	a.round(t.Context(), false)
	if got := c.take(); len(got) != 0 {
		t.Errorf("sent %d more times", len(got))
	}
}

// After a restart, a machine revoked lately is removed again, in case that
// did not reach the collector; but not before the configuration is known.
func TestRevokedAfterRestart(t *testing.T) {
	f := newFleet(t, withPools)
	olive, stan := f.owner(), f.staff()
	h := joinedOn(f, olive, stan, "default")
	olive.post("/machines/"+h.Token.HostID+"/revoke", map[string]any{})

	c := &fakeCollector{}
	a := testAdvertiser(f, c, "cm.example.org")
	snap := f.srv.snapshot()
	f.srv.snap.Store(nil)
	a.round(t.Context(), true)
	if q := to(c.take(), cmA, commands.INVALIDATE_ADS_GENERIC); len(q) != 0 {
		t.Errorf("invalidated without a configuration: %d", len(q))
	}
	f.srv.snap.Store(snap)
	a.round(t.Context(), false)
	if n := names(to(c.take(), cmA, commands.INVALIDATE_ADS_GENERIC), "Query"); !slices.Equal(n, []string{h.Token.HostID}) {
		t.Errorf("invalidated %v", n)
	}
}

// Only the releases that machines run are kept open.
func TestReleasesForgotten(t *testing.T) {
	f := newFleet(t, func(f *fleet) {
		withPools(f)
		f.commit(map[string]any{"releases/q.json": testRelease("q"), "profiles/q.json": profile{"release": "r/q"}})
	})
	olive, stan := f.owner(), f.staff()
	h := joinedOn(f, olive, stan, "here")
	other := joinedOn(f, olive, stan, "q")
	a := testAdvertiser(f, &fakeCollector{}, "cm.example.org")
	a.round(t.Context(), true)
	if len(a.releases) != 2 {
		t.Fatalf("%d releases", len(a.releases))
	}
	olive.post("/machines/"+other.Token.HostID+"/revoke", map[string]any{})
	a.round(t.Context(), false)
	if len(a.releases) != 1 || a.releases[a.applied[h.Token.HostID].digest] == nil {
		t.Errorf("releases %v", slices.Collect(maps.Keys(a.releases)))
	}
}

// A machine whose profile is gone keeps what it runs, and so its pool.
func TestHostAdOfAMachineWithoutItsProfile(t *testing.T) {
	f := newFleet(t, withPools)
	olive, stan := f.owner(), f.staff()
	h := joinedOn(f, olive, stan, "there")
	c := &fakeCollector{}
	a := testAdvertiser(f, c, "cm.example.org", "cm.example.org:9619")
	a.round(t.Context(), true)
	got := c.take()
	if n := names(to(got, cmA, commands.UPDATE_AD_GENERIC), HostAdType); len(n) != 0 {
		t.Errorf("sent to %s: %v", cmA, n)
	}
	if n := names(to(got, cmB, commands.UPDATE_AD_GENERIC), HostAdType); !slices.Equal(n, []string{h.Token.HostID}) {
		t.Errorf("sent to %s: %v", cmB, n)
	}

	f.commit(map[string]any{"profiles/there.json": nil})
	f.srv.Sync(t.Context())
	reportWith(f, h, nil)
	if m := stan.machine(h.Token.HostID); m.State.Key != "attention" {
		t.Fatalf("the machine is %q", m.State.Key)
	}
	a.round(t.Context(), false)
	got = c.take()
	if len(to(got, cmA, commands.UPDATE_AD_GENERIC)) != 0 || len(to(got, cmA, commands.INVALIDATE_ADS_GENERIC)) != 0 {
		t.Errorf("sent to %s: %+v", cmA, got)
	}
	ads := to(got, cmB, commands.UPDATE_AD_GENERIC)
	if st, _ := adNamed(t, ads, h.Token.HostID).EvaluateAttrString("FleetState"); st != "attention" {
		t.Errorf("FleetState = %q", st)
	}
	if p, _ := adNamed(t, ads, h.Token.HostID).EvaluateAttrString("FleetPool"); p != "cm.example.org:9619" {
		t.Errorf("FleetPool = %q", p)
	}
	if len(to(got, cmB, commands.INVALIDATE_ADS_GENERIC)) != 0 {
		t.Error("invalidated")
	}
}

// A machine goes to the collectors of its pool's list.
func TestHostAdsByPoolList(t *testing.T) {
	f := newFleet(t, withPools)
	olive, stan := f.owner(), f.staff()
	h := joinedOn(f, olive, stan, "list")
	c := &fakeCollector{}
	a := testAdvertiser(f, c, "cm.example.org", "cm.example.org:9619", "cm.example.org:9618?sock=collector2")
	a.round(t.Context(), true)
	got := c.take()
	for collector, want := range map[string]bool{cmA: false, cmB: true, cmC: true} {
		if n := names(to(got, collector, commands.UPDATE_AD_GENERIC), HostAdType); slices.Contains(n, h.Token.HostID) != want {
			t.Errorf("sent to %s: %v", collector, n)
		}
	}
}

// What a machine says of itself in words does not go out: every user of the
// pool can read the ads.
func TestHostAdsHaveNoMessages(t *testing.T) {
	f := newFleet(t, withPools)
	olive, stan := f.owner(), f.staff()
	h := joinedOn(f, olive, stan, "here")
	const marker = "198.51.100.77"
	reportWith(f, h, func(s *api.Status) {
		s.DockerProblem = "dial unix " + marker + ": no such file"
		s.SendProblem = "read tcp 192.0.2.23:52344->" + marker + ":443: connection reset by peer"
		s.IsolationProblem = "isolation: resolving " + marker
		s.Refused = "cannot reach " + marker
		s.UpdateError = "download from " + marker + " failed"
		s.Components = append(s.Components, api.ComponentStatus{Name: marker, State: "failed"})
		s.SelfUpdate, s.ReleaseDigest = marker, marker
		m := &s.Machine
		m.Hostname, m.Product, m.Serial, m.Platform = marker, "box "+marker, marker, "linux/"+marker
		m.Arch, m.OS, m.GPU, m.Zygote = marker, "Linux "+marker, "GPU "+marker, "1.2.3-"+marker
	})
	c := &fakeCollector{}
	a := testAdvertiser(f, c, "cm.example.org")
	a.round(t.Context(), true)
	ad := adNamed(t, to(c.take(), cmA, commands.UPDATE_AD_GENERIC), h.Token.HostID)
	if strings.Contains(ad.String(), marker) {
		t.Errorf("the ad has a message: %s", ad)
	}
	for _, name := range []string{"FleetDockerFailing", "FleetSendFailing", "FleetIsolationFailing", "FleetRefused", "FleetUpdateFailing"} {
		if v, ok := ad.EvaluateAttrBool(name); !ok || !v {
			t.Errorf("%s = %v", name, ad.EvaluateAttr(name))
		}
	}
	if st, _ := ad.EvaluateAttrString("FleetState"); st != "refused" {
		t.Errorf("FleetState = %q", st)
	}
}

// A collector that is down is dialled once a round, and not again at once;
// an ad goes on to be invalidated where it went.
func TestAdvertisingToSeveralCollectors(t *testing.T) {
	f := newFleet(t, withPools)
	olive, stan := f.owner(), f.staff()
	h := joinedOn(f, olive, stan, "default")
	other := joinedOn(f, olive, stan, "default")
	both := sorted(h.Token.HostID, other.Token.HostID)
	c := &fakeCollector{}
	c.setDown(cmB, true)
	a := testAdvertiser(f, c, "cm.example.org", "cm.example.org:9619")
	a.round(t.Context(), true)
	if n := names(to(c.take(), cmA, commands.UPDATE_AD_GENERIC), HostAdType); !slices.Equal(n, both) {
		t.Errorf("sent to %s: %v", cmA, n)
	}
	if n := c.dialled(cmB); n != 1 {
		t.Errorf("dialled %s %d times", cmB, n)
	}
	a.round(t.Context(), true)
	if n := c.dialled(cmB); n != 1 {
		t.Errorf("dialled %s again at once: %d times", cmB, n)
	}
	// Once it is due again, it is still dialled once.
	a.targets[1].retryAt = time.Time{}
	a.round(t.Context(), true)
	if n := c.dialled(cmB); n != 2 {
		t.Errorf("dialled %s %d times", cmB, n)
	}

	// It comes back; the next round that tries it sends it everything.
	c.setDown(cmB, false)
	a.targets[1].retryAt = time.Time{}
	c.take()
	a.round(t.Context(), false)
	got := c.take()
	if n := names(to(got, cmB, commands.UPDATE_AD_GENERIC), HostAdType); !slices.Equal(n, both) {
		t.Errorf("sent to %s when it came back: %v", cmB, n)
	}
	if n := len(to(got, cmA, commands.UPDATE_AD_GENERIC)); n != 0 {
		t.Errorf("sent %d ads to %s again", n, cmA)
	}

	// An invalidation that fails is tried again.
	c.setFail(map[commands.CommandType]string{commands.INVALIDATE_ADS_GENERIC: cmA})
	olive.post("/machines/"+h.Token.HostID+"/revoke", map[string]any{})
	a.round(t.Context(), false)
	got = c.take()
	for _, collector := range []string{cmA, cmB} {
		if n := names(to(got, collector, commands.INVALIDATE_ADS_GENERIC), "Query"); !slices.Equal(n, []string{h.Token.HostID}) {
			t.Errorf("invalidated at %s: %v", collector, n)
		}
	}
	c.setFail(nil)
	a.round(t.Context(), false)
	got = c.take()
	if n := names(to(got, cmA, commands.INVALIDATE_ADS_GENERIC), "Query"); !slices.Equal(n, []string{h.Token.HostID}) {
		t.Errorf("invalidated at %s again: %v", cmA, n)
	}
	if n := to(got, cmB, commands.INVALIDATE_ADS_GENERIC); len(n) != 0 {
		t.Errorf("invalidated at %s again", cmB)
	}
}

// checkHostAd checks the ad of a machine of profile "here" that runs.
func checkHostAd(t *testing.T, ad *classad.ClassAd, id string) {
	t.Helper()
	for name, want := range map[string]any{
		"MyType": HostAdType, "Name": id, "ClassAdLifetime": int64(900), "FleetState": "running",
		"FleetStateText": "Running the latest configuration.", "FleetProfile": "here", "FleetPool": "cm.example.org",
		"FleetSuspended": false, "FleetArch": "arm64", "FleetRolledBack": false, "FleetOwnerPaused": false, "FleetRefused": false,
		"FleetSelfUpdate": api.SelfUpdateOn, "FleetSendsLogs": true, "FleetAuditWaiting": int64(0), "FleetLogsWaiting": int64(0),
		"FleetUpdateFailing": false, "FleetDockerFailing": false, "FleetSendFailing": false, "FleetIsolationFailing": false,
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
	for _, name := range []string{"FleetGeneration", "FleetReleaseDigest"} {
		if _, ok := ad.EvaluateAttrString(name); !ok {
			t.Errorf("no %s", name)
		}
	}
	if _, ok := ad.Lookup("FleetFailedComponents"); ok {
		t.Error("FleetFailedComponents is there, and empty")
	}
	// The test machine's version, "test", is not a release's.
	for _, name := range []string{"Machine", "FleetProduct", "FleetGPU", "FleetOS", "FleetZygoteVersion"} {
		if v, ok := ad.Lookup(name); ok {
			t.Errorf("%s = %v", name, v)
		}
	}
}

// The machine's version and architecture are in its ad only when they have a
// known shape.
func TestHostAdMachineText(t *testing.T) {
	f := newFleet(t, withPools)
	h := joinedOn(f, f.owner(), f.staff(), "here")
	a := testAdvertiser(f, &fakeCollector{}, "cm.example.org")
	for _, tc := range []struct {
		version, arch string
		ok            bool
	}{
		{"v1.2.3", "amd64", true},
		{"v0.1.0-rc.8", "arm64", true},
		{"v1.2.3-rc1", "amd64", true},
		{"v10.20.30-beta", "arm64", true},
		{"1.2.3", "386", false},
		{"v1.2.3-198.51.100.77", "arm64 ", false},
		{"v0.1.0-rc.8-3-gabcdef0", "riscv64", false},
		{"v1.2.3\n", "AMD64", false},
		{"v1.2", "", false},
		{"dev", "x86_64", false},
	} {
		host, err := f.srv.store.Host(t.Context(), h.Token.HostID)
		if err != nil {
			t.Fatal(err)
		}
		host.Machine.Zygote, host.Machine.Arch = tc.version, tc.arch
		conf, _ := a.runs(t.Context(), host)
		ad, _ := a.s.hostAd(host, a.s.describe(host, a.s.assignment(host)), conf, a.lifetime())
		v, okV := ad.EvaluateAttrString("FleetZygoteVersion")
		arch, okA := ad.EvaluateAttrString("FleetArch")
		if okV != tc.ok || okA != tc.ok || (tc.ok && (v != tc.version || arch != tc.arch)) {
			t.Errorf("%q, %q: FleetZygoteVersion = %q, %v; FleetArch = %q, %v", tc.version, tc.arch, v, okV, arch, okA)
		}
	}
}

// checkSelfAd checks htc-fleetd's own ad.
func checkSelfAd(t *testing.T, self *classad.ClassAd, url string) {
	t.Helper()
	for name, want := range map[string]int64{"FleetHostsRunning": 5, "FleetHostsUpdating": 1, "FleetHostsNew": 0, "FleetHostsAwaiting": 1,
		"FleetHostsRolledBack": 0, "FleetHostsAdvertised": 3, "ClassAdLifetime": 900} {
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
	inBubble(t, testAdvertisingRuns)
}

func testAdvertisingRuns(t *testing.T, condorConfig string) {
	c := &fakeCollector{}
	f := advertisingFleet(t, condorConfig, c, cmA)
	synctest.Wait()
	if ads := to(c.take(), cmA, commands.UPDATE_AD_GENERIC); len(ads) != 1 {
		t.Fatalf("at the start, sent %d ads", len(ads))
	}

	start := time.Now()
	olive := f.owner()
	h := f.joined(olive, "one")
	reportWith(f, h, nil)
	time.Sleep(time.Minute)
	ads := to(c.take(), cmA, commands.UPDATE_AD_GENERIC)
	if !slices.Equal(names(ads, HostAdType), []string{h.Token.HostID}) {
		t.Fatalf("after a machine joined, sent %v", names(ads, HostAdType))
	}
	// The ad says it runs: the changes went together.
	if st, _ := adNamed(t, ads, h.Token.HostID).EvaluateAttrString("FleetState"); st != "running" {
		t.Errorf("sent %q", st)
	}

	// The machine falls silent: it is offline within a minute or two.
	time.Sleep(offlineAfter + 2*time.Minute)
	var states []string
	for _, ad := range to(c.take(), cmA, commands.UPDATE_AD_GENERIC) {
		if st, ok := ad.EvaluateAttrString("FleetState"); ok {
			states = append(states, st)
		}
	}
	// Full rounds every five minutes, and one change.
	if n := len(states); n < int((offlineAfter+time.Minute)/(5*time.Minute)) || states[len(states)-1] != "offline" || !slices.Contains(states, "running") {
		t.Errorf("sent %v in %v", states, time.Since(start))
	}

	// A report is advertised within seconds, also between the minutes at
	// which every machine is looked at.
	must(t, h.Login(t.Context()))
	time.Sleep(time.Until(time.Now().Truncate(time.Minute).Add(time.Minute + 20*time.Second)))
	c.take()
	reportWith(f, h, func(s *api.Status) { s.OwnerPaused = true })
	time.Sleep(15 * time.Second)
	if st, _ := adNamed(t, to(c.take(), cmA, commands.UPDATE_AD_GENERIC), h.Token.HostID).EvaluateAttrString("FleetState"); st != "paused" {
		t.Errorf("sent %q", st)
	}

	// Many changes at once go together, and not more than twice a minute.
	time.Sleep(time.Minute)
	c.take()
	for i := range 20 {
		reportWith(f, h, func(s *api.Status) {
			s.OwnerPaused = i%3 == 0
			if i%3 == 2 {
				s.Refused = "no"
			}
		})
		time.Sleep(time.Second)
	}
	time.Sleep(time.Minute)
	got := c.take()
	if len(got) == 0 || len(got) > 4 {
		t.Fatalf("sent %d times for 20 changes in 20s", len(got))
	}
	// It runs, at the end.
	if st, _ := adNamed(t, got[len(got)-1].ads, h.Token.HostID).EvaluateAttrString("FleetState"); st != "running" {
		t.Errorf("the last change was not sent: %q", st)
	}

	// On stopping, the ads are left to expire.
	f.stop()
	for _, s := range c.take() {
		if s.cmd == commands.INVALIDATE_ADS_GENERIC {
			t.Error("invalidated on stopping")
		}
	}
}

// inBubble runs test in a synctest bubble, with a configuration of HTCondor
// to read.
func inBubble(t *testing.T, test func(t *testing.T, condorConfig string)) {
	condorConfig := filepath.Join(t.TempDir(), "condor_config")
	must(t, os.WriteFile(condorConfig, nil, 0o600))
	// Reading HTCondor's configuration looks up the host's names, and the
	// resolver must not be set up first in a bubble, which would keep it.
	if _, err := (&config.Config{Audit: config.Audit{CondorConfig: condorConfig}}).HTCondor(); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) { test(t, condorConfig) })
}

// advertisingFleet is a fleet that advertises to collectors through c.
func advertisingFleet(t *testing.T, condorConfig string, c *fakeCollector, collectors ...string) *fleet {
	return newFleet(t, func(f *fleet) {
		f.cfg.Advertise = config.Advertise{Collectors: collectors, Interval: config.Duration(5 * time.Minute)}
		f.cfg.Audit.CondorConfig = condorConfig
		f.opts.advertise = c.send
	})
}

// A collector that does not answer holds up no other.
func TestSlowCollector(t *testing.T) {
	inBubble(t, func(t *testing.T, condorConfig string) {
		c := &fakeCollector{}
		f := advertisingFleet(t, condorConfig, c, cmA, cmB)
		h := f.joined(f.owner(), "one")
		reportWith(f, h, nil)
		time.Sleep(time.Minute)
		adNamed(t, to(c.take(), cmB, commands.UPDATE_AD_GENERIC), h.Token.HostID)

		// cmB stops answering, while it is sent a change.
		c.setHang(cmB, true)
		reportWith(f, h, func(s *api.Status) { s.OwnerPaused = true })
		time.Sleep(advertiseGap + 5*time.Second)
		got := c.take()
		i := slices.IndexFunc(got, func(s sending) bool { return s.collector == cmA })
		if i < 0 {
			t.Fatal("the change was not sent")
		}
		sentAt := got[i].at
		if st, _ := adNamed(t, got[i].ads, h.Token.HostID).EvaluateAttrString("FleetState"); st != "paused" {
			t.Fatalf("sent %q", st)
		}

		// The next change reaches cmA as soon as one may, while cmB has
		// not answered yet.
		time.Sleep(time.Until(sentAt.Add(5 * time.Second)))
		reportWith(f, h, nil)
		time.Sleep(time.Until(sentAt.Add(advertiseGap + 5*time.Second)))
		ads := to(c.take(), cmA, commands.UPDATE_AD_GENERIC)
		if len(ads) == 0 {
			t.Fatal("the next change was not sent")
		}
		if st, _ := adNamed(t, ads, h.Token.HostID).EvaluateAttrString("FleetState"); st != "running" {
			t.Errorf("sent %q", st)
		}
		f.stop()
	})
}

// A collector that is down is tried again after 30 seconds, then after twice
// as long each time up to the interval, and from 30 seconds again once it
// worked.
func TestAdvertisingBackoff(t *testing.T) {
	inBubble(t, func(t *testing.T, condorConfig string) {
		c := &fakeCollector{}
		c.setDown(cmA, true)
		f := advertisingFleet(t, condorConfig, c, cmA)
		synctest.Wait()
		got := c.take()
		if len(got) != 1 {
			t.Fatalf("at the start, sent %d times", len(got))
		}
		start := got[0].at
		// Then once again after 30s, 60s, 120s, 240s, and every 300s.
		tries := []time.Duration{0, 30, 90, 210, 450, 750, 1050}
		time.Sleep(time.Until(start.Add(1060 * time.Second)))
		c.setDown(cmA, false)
		// It works at the next try, and the full round after that is on time.
		tries = append(tries, 1350, 1500)
		time.Sleep(450 * time.Second)
		c.setDown(cmA, true)
		// The next full round fails, and the try after it comes 30s later.
		tries = append(tries, 1800, 1830)
		time.Sleep(340 * time.Second)

		var at []time.Duration
		for _, s := range append(got, c.take()...) {
			if s.cmd == commands.UPDATE_AD_GENERIC && (len(at) == 0 || s.at.Sub(start) != at[len(at)-1]) {
				at = append(at, s.at.Sub(start))
			}
		}
		for i := range tries {
			tries[i] *= time.Second
		}
		if !slices.Equal(at, tries) {
			t.Errorf("tried at %v, want %v", at, tries)
		}
		f.stop()
	})
}
