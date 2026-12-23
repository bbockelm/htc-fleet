package server

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
	"github.com/bbockelm/htc-fleet/release"
)

// poolQuery is a query that a fake collector was asked.
type poolQuery struct {
	collector, constraint string
	projection            []string
	limit                 int
}

// fakePool is the collectors that the pool check asks. They answer with the
// ads that meet the constraint, with only the attributes asked for.
type fakePool struct {
	mu    sync.Mutex
	ads   map[string][]*classad.ClassAd // by collector
	fail  map[string]error
	asked []poolQuery
}

func (c *fakePool) query(_ context.Context, collector, constraint string, projection []string, limit int) ([]*classad.ClassAd, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, poolQuery{collector, constraint, projection, limit})
	if err := c.fail[collector]; err != nil {
		return nil, err
	}
	expr, err := classad.ParseExpr(constraint) // as the client does
	if err != nil {
		return nil, err
	}
	var out []*classad.ClassAd
	for _, ad := range c.ads[collector] {
		if ok, err := ad.EvaluateExprWithTarget(expr, classad.New()).BoolValue(); err != nil || !ok {
			continue
		}
		p := classad.New()
		for _, name := range projection {
			if s, ok := ad.EvaluateAttrString(name); ok {
				p.InsertAttrString(name, s)
			} else if n, ok := ad.EvaluateAttrInt(name); ok {
				p.InsertAttr(name, n)
			}
		}
		out = append(out, p)
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

func (c *fakePool) set(collector string, ads ...*classad.ClassAd) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ads == nil {
		c.ads = map[string][]*classad.ClassAd{}
	}
	c.ads[collector] = ads
}

func (c *fakePool) setFail(collector string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail == nil {
		c.fail = map[string]error{}
	}
	c.fail[collector] = err
}

// take returns the queries since it was last called.
func (c *fakePool) take() []poolQuery {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.asked
	c.asked = nil
	return out
}

// slotAd is a slot's ad, with an identity if it is not "".
func slotAd(identity, slot, machine, slotType string) *classad.ClassAd {
	ad := classad.New()
	ad.InsertAttrString("MyType", "Machine")
	ad.InsertAttrString("Name", slot+"@"+machine)
	ad.InsertAttrString("Machine", machine)
	ad.InsertAttrString("SlotType", slotType)
	ad.InsertAttrString("State", "Unclaimed")
	ad.InsertAttr("LastHeardFrom", time.Now().Unix())
	if identity != "" {
		ad.InsertAttrString("AuthenticatedIdentity", identity)
	}
	return ad
}

// withPoolCheck asks collectors through c. Its interval is long, so that
// the tests' own rounds are the only ones, unless they wait for it.
func withPoolCheck(c *fakePool, condorConfig string, interval time.Duration) func(*fleet) {
	return func(f *fleet) {
		f.cfg.PoolCheck = config.PoolCheck{Enabled: true, Interval: config.Duration(interval)}
		f.cfg.Audit.CondorConfig = condorConfig
		f.opts.queryPool = c.query
	}
}

// pooled is a fleet with releases that have pools, whose pool check asks c.
func pooled(t *testing.T, condorConfig string, c *fakePool, change ...func(*fleet)) *fleet {
	return newFleet(t, append([]func(*fleet){withPools, withPoolCheck(c, condorConfig, 24*time.Hour)}, change...)...)
}

// streams numbers the activity streams of the tests.
var streams struct {
	sync.Mutex
	n int
}

// upFor reports that a machine runs what it is told, its components since
// ago, and that it was in state for the last minute.
func upFor(f *fleet, h *testhost.Host, ago time.Duration, state string) {
	f.t.Helper()
	must(f.t, h.Login(f.t.Context()))
	reportWith(f, h, func(s *api.Status) {
		for i := range s.Components {
			s.Components[i].Since = time.Now().Add(-ago)
		}
	})
	streams.Lock()
	streams.n++
	id := "s" + strconv.Itoa(streams.n)
	streams.Unlock()
	if _, err := h.SendActivity(f.t.Context(), api.ActivityBatch{StreamID: id, First: 1, Records: []api.ActivityRecord{
		{Interval: &api.ActivityInterval{Start: time.Now().Add(-time.Minute), End: time.Now(), State: state}}}}); err != nil {
		f.t.Fatal(err)
	}
}

// inPool is a machine of a profile, with a pool token if they are issued,
// that started an hour ago and is ready for jobs.
func inPool(f *fleet, owner, staff *browser, name, profileName string) *testhost.Host {
	f.t.Helper()
	h := f.joined(owner, name)
	staff.post("/machines/"+h.Token.HostID+"/profile", map[string]any{"profile": profileName})
	if f.srv.minter != nil {
		_, err := h.PoolToken(f.t.Context())
		must(f.t, err)
	}
	pass(time.Minute) // activity is taken only from the time it joined
	upFor(f, h, time.Hour, api.ActivityReady)
	return h
}

// identityOf is the identity of a machine's pool token.
func identityOf(f *fleet, h *testhost.Host) string {
	return strings.Replace(f.srv.cfg.PoolTokens.Identity, "{host}", h.Token.HostID, 1)
}

// stateOf is a machine's state as a viewer sees it on its page.
func stateOf(b *browser, h *testhost.Host) webState { return b.machine(h.Token.HostID).State }

func TestPoolCheck(t *testing.T) {
	inBubble(t, func(t *testing.T, condorConfig string) {
		c := &fakePool{}
		slack := &slackHook{}
		f := pooled(t, condorConfig, c, withPoolTokens, withSlack(slack, true))
		olive, stan := f.owner(), f.staff()
		mac := inPool(f, olive, stan, "mac.example.org", "here")
		other := inPool(f, olive, stan, "other.example.org", "here")
		p := f.srv.poolCheck
		ads := func(hs ...*testhost.Host) {
			var out []*classad.ClassAd
			for _, h := range hs {
				out = append(out, slotAd(identityOf(f, h), "slot1", h.Machine.Hostname, "Partitionable"),
					slotAd(identityOf(f, h), "slot1_1", h.Machine.Hostname, "Dynamic"))
			}
			out = append(out, slotAd("someone@elsewhere.org", "slot1", "lab.example.org", "Partitionable"),
				slotAd("", "slot1", "old.example.org", "Partitionable"))
			c.set(cmA, out...)
		}
		round := func() {
			t.Helper()
			upFor(f, mac, time.Hour, api.ActivityReady)
			upFor(f, other, time.Hour, api.ActivityWorking)
			p.round(t.Context())
		}

		// Both are there: nothing is wrong, and one query was sent, for the
		// partitionable slots of the machines' identities, with no more than
		// the attributes that tell whose they are.
		ads(mac, other)
		round()
		round()
		got := c.take()
		if len(got) != 2 || got[0].collector != cmA || got[0].limit != 16*2+64 ||
			!slices.Equal(got[0].projection, []string{"AuthenticatedIdentity", "Name", "Machine", "LastHeardFrom"}) {
			t.Fatalf("asked %+v", got)
		}
		if want := `SlotType =!= "Dynamic" && (regexp("^[A-Za-z0-9._-]+@pool[.]example[.]org$", AuthenticatedIdentity, "i"))`; got[0].constraint != want {
			t.Errorf("constraint %s, want %s", got[0].constraint, want)
		}
		for _, h := range []*testhost.Host{mac, other} {
			if st := stateOf(stan, h); st.Key != "running" {
				t.Errorf("%s: %+v", h.Machine.Hostname, st)
			}
		}

		// The Mac's ads are gone, and its HTCondor log says why: not a problem
		// after one round, but after two, for its owner and staff, on its
		// page and in the fleet.
		ads(other)
		logged := time.Now()
		_, err := mac.SendLogs(t.Context(), api.LogBatch{StreamID: "c", Source: "condor", First: 1, Lines: []api.LogLine{
			{Time: logged.Add(-time.Minute), Text: "12/23/26 10:00:00 Failed to send non-blocking update to <192.0.2.9:9618?addrs=192.0.2.9-9618&alias=cm.example.org>."},
			{Time: logged, Text: "12/23/26 10:01:00 Failed to start non-blocking update to <192.0.2.7:9618?addrs=192.0.2.7-9618&alias=cm.example.org>."},
			{Time: logged, Text: "12/23/26 10:01:00 failed to update the job's update count"},
		}})
		must(t, err)
		round()
		if st := stateOf(olive, mac); st.Key != "running" {
			t.Errorf("after one round: %+v", st)
		}
		round()
		want := webState{stateNotInPool, "bad", "cm.example.org has no ad from this machine."}
		for _, b := range []*browser{olive, stan} {
			if st := stateOf(b, mac); st != want {
				t.Errorf("after two rounds: %+v", st)
			}
		}
		if st := stateOf(stan, other); st.Key != "running" {
			t.Errorf("the other: %+v", st)
		}
		var fleet struct {
			Machines []webHost `json:"machines"`
		}
		stan.get("/fleet", &fleet)
		if i := slices.IndexFunc(fleet.Machines, func(m webHost) bool { return m.ID == mac.Token.HostID }); i < 0 || fleet.Machines[i].State != want {
			t.Errorf("in the fleet: %+v", fleet.Machines)
		}
		settle()
		slack.want(t, 1, "A machine is missing from its pool", "<"+f.url+"/machines/"+mac.Token.HostID+"|mac.example.org>",
			"cm.example.org has no ad from this machine. HTCondor on the machine logged: Failed to start non-blocking update to &lt;192.0.2.7:9618&gt;. (owned by olive)",
			"<"+f.url+"/fleet|Open Fleet>")

		// The log is for staff: the state does not quote it, nor does the
		// ad of the collector. Staff are not told again.
		round()
		if st := stateOf(olive, mac); st != want {
			t.Errorf("a round later: %+v", st)
		}
		if text := adStateText(want); strings.Contains(text, "192.0.2") || strings.Contains(text, "cm.example.org") {
			t.Errorf("the ad's text: %s", text)
		}
		settle()
		slack.want(t, 1)

		// Back in the pool: the problem is gone at the next round.
		ads(mac, other)
		round()
		if st := stateOf(olive, mac); st.Key != "running" {
			t.Errorf("back: %+v", st)
		}
		// Gone again, and staff were told within the day: they are not
		// told again.
		ads(other)
		round()
		round()
		if st := stateOf(olive, mac); st.Key != stateNotInPool {
			t.Errorf("gone again: %+v", st)
		}
		settle()
		slack.want(t, 1)
	})
}

// The service asks each interval, by itself.
func TestPoolCheckRuns(t *testing.T) {
	inBubble(t, func(t *testing.T, condorConfig string) {
		c := &fakePool{}
		f := newFleet(t, withPools, withPoolTokens, withPoolCheck(c, condorConfig, 5*time.Minute))
		olive, stan := f.owner(), f.staff()
		mac := inPool(f, olive, stan, "mac.example.org", "here")
		c.set(cmA, slotAd(strings.Replace(f.srv.cfg.PoolTokens.Identity, "{host}", "x1", 1), "slot1", "x1.example.org", "Partitionable"))
		start := time.Now()
		for time.Since(start) < 16*time.Minute {
			upFor(f, mac, time.Hour, api.ActivityReady)
			pass(time.Minute)
		}
		if n := len(c.take()); n != 3 {
			t.Errorf("asked %d times in 16 minutes", n)
		}
		if st := stateOf(olive, mac); st.Key != stateNotInPool {
			t.Errorf("%+v", st)
		}
		f.stop()
	})
}

// A collector that cannot be asked flags nobody, and what was flagged is
// not known any more.
func TestPoolCheckQueryFails(t *testing.T) {
	inBubble(t, func(t *testing.T, condorConfig string) {
		c := &fakePool{}
		f := pooled(t, condorConfig, c, withPoolTokens)
		olive, stan := f.owner(), f.staff()
		mac := inPool(f, olive, stan, "mac.example.org", "here")
		p := f.srv.poolCheck
		round := func() {
			upFor(f, mac, time.Hour, api.ActivityReady)
			p.round(t.Context())
		}
		// Proven to record identities, by another machine's ad.
		c.set(cmA, slotAd(strings.Replace(f.srv.cfg.PoolTokens.Identity, "{host}", "x1", 1), "slot1", "x1.example.org", "Partitionable"))
		round()
		round()
		if st := stateOf(olive, mac); st.Key != stateNotInPool {
			t.Fatalf("%+v", st)
		}
		c.setFail(cmA, errors.New("PERMISSION DENIED"))
		round()
		if st := stateOf(olive, mac); st.Key != "running" {
			t.Errorf("after a failure: %+v", st)
		}
		for range 3 {
			round()
		}
		if st := stateOf(olive, mac); st.Key != "running" {
			t.Errorf("after failures: %+v", st)
		}
		if n := len(c.take()); n != 6 {
			t.Errorf("asked %d times in 6 rounds", n)
		}
	})
}

// A machine that should not be advertising is never flagged.
func TestPoolCheckNotExpected(t *testing.T) {
	inBubble(t, func(t *testing.T, condorConfig string) {
		c := &fakePool{}
		f := pooled(t, condorConfig, c, withPoolTokens)
		olive, stan := f.owner(), f.staff()
		c.set(cmA, slotAd(strings.Replace(f.srv.cfg.PoolTokens.Identity, "{host}", "x1", 1), "slot1", "x1.example.org", "Partitionable"))
		paused := inPool(f, olive, stan, "paused", "here")
		owner := inPool(f, olive, stan, "owner", "here")
		updating := inPool(f, olive, stan, "updating", "here")
		problem := inPool(f, olive, stan, "problem", "here")
		started := inPool(f, olive, stan, "started", "here")
		silent := inPool(f, olive, stan, "silent", "here")
		suspended := inPool(f, olive, stan, "suspended", "here")
		stan.post("/machines/"+suspended.Token.HostID+"/suspended", map[string]any{"suspended": true})
		p := f.srv.poolCheck
		for range 4 {
			pass(4 * time.Minute)
			must(t, paused.Login(t.Context()))
			reportWith(f, paused, func(s *api.Status) { s.OwnerPaused = true })
			upFor(f, owner, time.Hour, api.ActivityOwner)
			upFor(f, updating, time.Hour, api.ActivityUpdating)
			upFor(f, problem, time.Hour, api.ActivityProblem)
			upFor(f, started, 5*time.Minute, api.ActivityReady)
			upFor(f, suspended, time.Hour, api.ActivityReady)
			p.round(t.Context())
		}
		for _, h := range []*testhost.Host{paused, owner, updating, problem, started, silent, suspended} {
			if st := stateOf(stan, h); st.Key == stateNotInPool {
				t.Errorf("%s: %+v", h.Machine.Hostname, st)
			}
		}
		if got := c.take(); len(got) != 0 {
			t.Errorf("asked %+v, with no machine to look for", got)
		}
		// Past the grace period, the one that started is looked for.
		for range 3 {
			pass(4 * time.Minute)
			upFor(f, started, 15*time.Minute, api.ActivityReady)
			p.round(t.Context())
		}
		if st := stateOf(stan, started); st.Key != stateNotInPool {
			t.Errorf("started long enough ago: %+v", st)
		}
	})
}

// Each collector is asked once a round, however many machines it should have.
func TestPoolCheckOneQueryPerPool(t *testing.T) {
	inBubble(t, func(t *testing.T, condorConfig string) {
		c := &fakePool{}
		f := pooled(t, condorConfig, c, withPoolTokens)
		olive, stan := f.owner(), f.staff()
		var hosts []*testhost.Host
		for i := range 6 {
			profileName := "here"
			if i >= 4 {
				profileName = "there"
			}
			hosts = append(hosts, inPool(f, olive, stan, "m"+strconv.Itoa(i), profileName))
		}
		var ads []*classad.ClassAd
		for _, h := range hosts {
			ads = append(ads, slotAd(identityOf(f, h), "slot1", h.Machine.Hostname, "Partitionable"))
		}
		c.set(cmA, ads...)
		c.set(cmB, ads...)
		for range 3 {
			for _, h := range hosts {
				upFor(f, h, time.Hour, api.ActivityReady)
			}
			f.srv.poolCheck.round(t.Context())
		}
		got := c.take()
		var to []string
		for _, q := range got {
			to = append(to, q.collector)
		}
		if !slices.Equal(to, []string{cmA, cmB, cmA, cmB, cmA, cmB}) || got[0].limit != 16*4+64 || got[1].limit != 16*2+64 {
			t.Errorf("asked %+v", got)
		}
		for _, h := range hosts {
			if st := stateOf(stan, h); st.Key != "running" {
				t.Errorf("%s: %+v", h.Machine.Hostname, st)
			}
		}
	})
}

// A collector that has never sent an ad with the identity of a token issued
// here, as one that does not record AuthenticatedIdentity, flags no machine
// known by identity.
func TestPoolCheckUnprovenCollector(t *testing.T) {
	inBubble(t, func(t *testing.T, condorConfig string) {
		c := &fakePool{}
		f := pooled(t, condorConfig, c, withPoolTokens)
		olive, stan := f.owner(), f.staff()
		mac := inPool(f, olive, stan, "mac.example.org", "here")
		round := func() {
			upFor(f, mac, time.Hour, api.ActivityReady)
			f.srv.poolCheck.round(t.Context())
		}
		c.set(cmA, slotAd("", "slot1", "mac.example.org", "Partitionable"))
		for range 3 {
			round()
		}
		if st := stateOf(stan, mac); st.Key != "running" {
			t.Errorf("unproven: %+v", st)
		}
		c.set(cmA, slotAd(strings.Replace(f.srv.cfg.PoolTokens.Identity, "{host}", "x1", 1), "slot1", "x1.example.org", "Partitionable"))
		round()
		if st := stateOf(stan, mac); st.Key != "running" {
			t.Errorf("one round after the proof: %+v", st)
		}
		round()
		if st := stateOf(stan, mac); st.Key != stateNotInPool {
			t.Errorf("two rounds after the proof: %+v", st)
		}
	})
}

// The identity of FLEETD_POOL_TOKEN_IDENTITY picks the ads, with its own
// template.
func TestPoolCheckIdentityTemplate(t *testing.T) {
	inBubble(t, func(t *testing.T, condorConfig string) {
		c := &fakePool{}
		f := pooled(t, condorConfig, c, withPoolTokens, func(f *fleet) { f.cfg.PoolTokens.Identity = "fleet-{host}.ep@pool.example.org" })
		olive, stan := f.owner(), f.staff()
		a := inPool(f, olive, stan, "a.example.org", "here")
		b := inPool(f, olive, stan, "b.example.org", "here")
		round := func() {
			upFor(f, a, time.Hour, api.ActivityReady)
			upFor(f, b, time.Hour, api.ActivityReady)
			f.srv.poolCheck.round(t.Context())
		}
		// a's in another case; b's without the template's prefix, and with
		// a's host name.
		c.set(cmA, slotAd("fleet-"+a.Token.HostID+".ep@POOL.Example.org", "slot1", "x.example.org", "Partitionable"),
			slotAd(b.Token.HostID+"@pool.example.org", "slot1", "b.example.org", "Partitionable"),
			slotAd("fleet-"+b.Token.HostID+".ep@pool.example.org.evil", "slot1", "b.example.org", "Partitionable"))
		round()
		round()
		if st := stateOf(stan, a); st.Key != "running" {
			t.Errorf("a: %+v", st)
		}
		if st := stateOf(stan, b); st.Key != stateNotInPool {
			t.Errorf("b: %+v", st)
		}
		if got := c.take(); !strings.Contains(got[0].constraint, `regexp("^fleet-[A-Za-z0-9._-]+[.]ep@pool[.]example[.]org$", AuthenticatedIdentity, "i")`) {
			t.Errorf("constraint %s", got[0].constraint)
		}
	})
	for template, cases := range map[string]map[string]string{
		"{host}@pool.example.org": {"h1@pool.example.org": "h1", "h1@POOL.example.org": "h1", "@pool.example.org": "",
			"h1@pool.example.org.x": "", "a b@pool.example.org": "", "h1@pool-example.org": ""},
		"fleet-{host}.ep@pool.example.org": {"fleet-h1.ep@pool.example.org": "h1", "other-h1.ep@pool.example.org": "", "h1.ep@pool.example.org": "", "fleet-.ep@pool.example.org": ""},
	} {
		for identity, want := range cases {
			if got := identityHost(template, identity); got != want {
				t.Errorf("%s, %s: %q, want %q", template, identity, got, want)
			}
		}
	}
}

// Without pool tokens issued here, machines are known by host name: the
// first part of Machine, or of the host in Name, whole or followed by '-'.
func TestPoolCheckByName(t *testing.T) {
	inBubble(t, func(t *testing.T, condorConfig string) {
		c := &fakePool{}
		f := pooled(t, condorConfig, c)
		olive, stan := f.owner(), f.staff()
		mac := inPool(f, olive, stan, "mac.example.org", "here")
		spark := inPool(f, olive, stan, "Spark", "here")
		box := inPool(f, olive, stan, "box.example.org", "here")
		round := func() {
			for _, h := range []*testhost.Host{mac, spark, box} {
				upFor(f, h, time.Hour, api.ActivityReady)
			}
			f.srv.poolCheck.round(t.Context())
		}
		c.set(cmA, slotAd("", "slot1", "mac.cs.example.edu", "Partitionable"),
			slotAd("", "slot1", "spark-scavenge", "Partitionable"),
			slotAd("", "slot1", "boxer.example.org", "Partitionable"))
		round()
		round()
		for h, want := range map[*testhost.Host]string{mac: "running", spark: "running", box: stateNotInPool} {
			if st := stateOf(stan, h); st.Key != want {
				t.Errorf("%s: %+v, want %s", h.Machine.Hostname, st, want)
			}
		}
		if got := c.take(); got[0].constraint != `SlotType =!= "Dynamic" && (regexp("^(box|mac|spark)([.-]|$)", Machine, "i"))` {
			t.Errorf("constraint %s", got[0].constraint)
		}
	})
}

// A release of HTCondor's knobs names the pool's central manager with
// CONDOR_HOST.
func TestPoolCheckCondorHost(t *testing.T) {
	inBubble(t, func(t *testing.T, condorConfig string) {
		c := &fakePool{}
		f := pooled(t, condorConfig, c, withPoolTokens)
		olive, stan := f.owner(), f.staff()
		h := f.joined(olive, "lab")
		reportFormats(t, h, f.desired(h), release.Formats)
		f.commit(map[string]any{
			"releases/p1.json":      probeRelease(),
			"profiles/default.json": nil,
			"profiles/default.conf": "FLEET_RELEASE = p/1\nCONDOR_HOST = cm2.example.org\n",
		})
		f.srv.Sync(t.Context())
		_, err := h.PoolToken(t.Context())
		must(t, err)
		pass(time.Minute)
		upFor(f, h, time.Hour, api.ActivityReady)
		f.srv.poolCheck.round(t.Context())
		if got := c.take(); len(got) != 1 || got[0].collector != "cm2.example.org:9618" {
			t.Errorf("asked %+v; the machine is %+v", got, stateOf(stan, h))
		}
	})
}

func TestUpdateFailure(t *testing.T) {
	for line, want := range map[string]string{
		"12/23/26 10:00:00 Failed to send update to <192.0.2.1:9618?addrs=192.0.2.1-9618&alias=cm.example.org>.": "Failed to send update to <192.0.2.1:9618>",
		"Failed to send non-blocking update to cm.example.org:9618.":                                             "Failed to send non-blocking update to cm.example.org:9618",
		"Failed to start non-blocking update to unknown.":                                                        "Failed to start non-blocking update to unknown",
		"Failed to start non-blocking update to ":                                                                "Failed to start non-blocking update to",
		"failed to update the job's update count":                                                                "",
	} {
		if got := updateFailure(line); got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
}
