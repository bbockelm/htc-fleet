package server

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/fleetrepo"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/release"
	"github.com/htcondor/htc-fleet/version"
)

// The types of the ads that htc-fleetd sends to HTCondor's collectors: one for
// each machine of the pool, and one for itself.
const (
	HostAdType = "HTCFleetHost"
	SelfAdType = "HTCFleetd"
)

const (
	// advertiseGap is the least time between two looks at the machines for
	// changes, and the first wait before a collector that is down is tried
	// again.
	advertiseGap = 30 * time.Second
	// advertiseSettle lets the changes of a moment go together.
	advertiseSettle = 2 * time.Second
	// advertiseCheck is how often the machines' states are compared with
	// what was sent, so that a machine that fell silent is soon offline.
	advertiseCheck = time.Minute
	// advertiseLimit bounds the updates of one collector, and apart from
	// them its invalidations. A collector that takes long holds up no other.
	advertiseLimit = time.Minute
	// advertiseWarnEvery bounds the warnings while sending fails.
	advertiseWarnEvery = 10 * time.Minute
)

// hostStates are the keys of describe, which the self ad counts.
var hostStates = []string{"running", "updating", "unassigned", "paused", "suspended", "failed", "rolled-back", "refused",
	"offline", "new", "attention", "distress", "unknown", "awaiting", "revoked", stateNotInPool}

// sendAds sends ads to one collector with one command, and returns an error
// for each ad that did not go.
type sendAds func(ctx context.Context, collector string, ads []*classad.ClassAd, cmd commands.CommandType) []error

// advertiser sends the ads.
type advertiser struct {
	sec      *security.SecurityConfig
	targets  []*target
	interval time.Duration
	prompt   chan struct{}
	send     sendAds

	// The rest belongs to run.
	running
	started   bool
	lastRound time.Time // when the machines were last looked at
	working   bool      // each collector has its worker
}

// target is one collector, and what it was sent. Its worker alone uses the
// fields after jobs.
type target struct {
	addr      string // as config.Collector.String writes it
	collector *htcondor.Collector
	jobs      chan job // the latest round's work that is not taken yet

	job      *job              // the latest round's work
	all      bool              // every ad is to be sent, as a round asked
	sent     map[string]string // the ad last sent of each machine, as hostAd's sig
	failing  bool              // the last sending failed, or there was none
	failures int               // in a row
	retryAt  time.Time
	warnedAt time.Time
}

// job is a round's work at one collector.
type job struct {
	entries []hostEntry
	self    *classad.ClassAd
	all     bool     // send every ad, and not only the changed ones
	known   bool     // the machines' pools are known
	revoked []string // machines revoked lately, before htc-fleetd started
}

// applied is the configuration that a machine runs, as far as it matters
// here.
type applied struct {
	generation string
	digest     string // of the release, if it runs one
	pool       string
	// central is the central manager that the machine's HTCondor joins: the
	// pool, or failing that the value of the release's variable of that kind,
	// such as CONDOR_HOST.
	central string
	release *release.Release // nil if it runs nothing
}

// running is what machines were last known to run. Only one goroutine uses
// each.
type running struct {
	s        *Server
	applied  map[string]applied          // what each machine was last known to run
	releases map[string]*release.Release // releases that the machines run, by digest
}

func newRunning(s *Server) running {
	return running{s: s, applied: map[string]applied{}, releases: map[string]*release.Release{}}
}

// forget drops what is known of the machines that are not active, and the
// releases that no other machine runs.
func (k *running) forget(active map[string]bool) {
	maps.DeleteFunc(k.applied, func(id string, _ applied) bool { return !active[id] })
	inUse := map[string]bool{}
	for _, conf := range k.applied {
		inUse[conf.digest] = true
	}
	maps.DeleteFunc(k.releases, func(digest string, _ *release.Release) bool { return !inUse[digest] })
}

// advertiserSecurity is how htc-fleetd authenticates to the collectors that
// it advertises to.
func advertiserSecurity(cfg *config.Config) (*security.SecurityConfig, error) {
	return collectorSecurity(cfg, cfg.Advertise.TokenDir)
}

// collectorSecurity is how htc-fleetd authenticates to a collector: as
// HTCondor's configuration says for a client, with the token in tokenDir,
// FLEETD.SEC_TOKEN_DIRECTORY, and none from anywhere else.
func collectorSecurity(cfg *config.Config, tokenDir string) (*security.SecurityConfig, error) {
	cc, err := cfg.HTCondor()
	if err != nil {
		return nil, err
	}
	sec, err := htcondor.GetSecurityConfig(cc, int(commands.UPDATE_AD_GENERIC), "CLIENT")
	if err != nil {
		return nil, fmt.Errorf("the security settings for the collectors: %w", err)
	}
	sec.Token, sec.TokenFile, sec.TokenDir = "", "", tokenDir
	return sec, nil
}

// CheckAdvertiser reports whether advertising, and the pool check, as cfg
// describes could begin. It is nil if cfg does neither.
func CheckAdvertiser(cfg *config.Config) error {
	var err error
	if len(cfg.Advertise.Collectors) > 0 {
		_, err = advertiserSecurity(cfg)
	}
	if err == nil && cfg.PoolCheck.Enabled {
		_, err = collectorSecurity(cfg, cfg.PoolCheck.TokenDir)
	}
	return err
}

// newAdvertiser makes the advertiser that cfg describes, which is s's own but
// in tests.
func newAdvertiser(s *Server, cfg *config.Config) (*advertiser, error) {
	sec, err := advertiserSecurity(cfg)
	if err != nil {
		return nil, err
	}
	cc, err := cfg.HTCondor()
	if err != nil {
		return nil, err
	}
	a := &advertiser{running: newRunning(s), sec: sec, interval: cfg.Advertise.Interval.D(), prompt: make(chan struct{}, 1),
		send: s.sendAds}
	for _, c := range cfg.Advertise.Collectors {
		addr, err := config.ParseCollector(c)
		if err != nil {
			return nil, err
		}
		a.targets = append(a.targets, &target{addr: addr.String(), collector: htcondor.NewCollector(addr.String()).WithConfig(cc),
			jobs: make(chan job, 1), sent: map[string]string{}, failing: true})
	}
	if a.send == nil {
		a.send = a.toCollector
	}
	return a, nil
}

// toCollector sends ads to a collector over one connection, unless it breaks.
func (a *advertiser) toCollector(ctx context.Context, collector string, ads []*classad.ClassAd, cmd commands.CommandType) []error {
	for _, t := range a.targets {
		if t.addr == collector {
			ctx = htcondor.WithSecurityConfig(ctx, a.sec)
			return t.collector.AdvertiseMultiple(ctx, ads, &htcondor.AdvertiseOptions{Command: cmd})
		}
	}
	errs := make([]error, len(ads))
	for i := range errs {
		errs[i] = fmt.Errorf("no collector %s", collector)
	}
	return errs
}

// lifetime is how long a collector keeps an ad that is not sent again: three
// intervals, as for HTCondor's daemons with CLASSAD_LIFETIME.
func (a *advertiser) lifetime() time.Duration { return 3 * a.interval }

// soon asks for the changed ads to be sent.
func (a *advertiser) soon() {
	select {
	case a.prompt <- struct{}{}:
	default:
	}
}

// advertiseSoon tells the advertiser, if there is one, that a machine changed.
func (s *Server) advertiseSoon() {
	if s.advertiser != nil {
		s.advertiser.soon()
	}
}

// run sends every ad each interval, and the changed ones soon after a change.
// It ends with ctx, once each collector's worker has, and leaves the ads to
// expire.
func (a *advertiser) run(ctx context.Context) {
	var workers sync.WaitGroup
	defer workers.Wait()
	for _, t := range a.targets {
		workers.Go(func() { a.work(ctx, t) })
	}
	a.working = true
	full := time.NewTimer(0)
	defer full.Stop()
	check := time.NewTicker(advertiseCheck)
	defer check.Stop()
	var later *time.Timer
	var soon <-chan time.Time
	defer func() {
		if later != nil {
			later.Stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-full.C:
			a.round(ctx, true)
			full.Reset(a.interval)
		case <-check.C:
			if time.Since(a.lastRound) >= advertiseGap {
				a.round(ctx, false)
			}
		case <-a.prompt:
			if soon == nil {
				later = time.NewTimer(max(advertiseSettle, advertiseGap-time.Since(a.lastRound)))
				soon = later.C
			}
		case <-soon:
			soon = nil
			a.round(ctx, false)
		}
	}
}

// hostEntry is a machine's ad, and the collectors that it goes to.
type hostEntry struct {
	id, sig string
	ad      *classad.ClassAd
	to      map[string]bool
}

// round sends the ads of the machines and of htc-fleetd to each collector.
// With all it sends every machine's; otherwise those that changed since they
// were last sent, but for the time it was last heard from and its counts. A
// machine that a collector should no longer have is invalidated there, until
// that works.
func (a *advertiser) round(ctx context.Context, all bool) {
	a.lastRound = time.Now()
	read, cancel := context.WithTimeout(ctx, advertiseLimit)
	defer cancel()
	hosts, err := a.s.store.Hosts(read)
	if err != nil {
		if ctx.Err() == nil {
			a.s.log.Warn("could not advertise to the collectors", "err", err)
		}
		return
	}
	snap := a.s.snapshot()
	// Without a configuration, the machines' pools are not known, and the
	// machines revoked lately wait for a round that has one.
	starting := !a.started && snap != nil
	if snap != nil {
		a.started = true
	}
	counts := map[string]int{}
	var entries []hostEntry
	var revoked []string
	active := map[string]bool{}
	for _, h := range hosts {
		asg := a.s.assignment(h)
		st := a.s.describe(h, asg)
		counts[st.Key]++
		if snap == nil {
			continue
		}
		if starting && h.State == store.StateRevoked && time.Since(h.RevokedAt) < a.lifetime() {
			revoked = append(revoked, h.ID)
		}
		if h.State != store.StateActive {
			continue
		}
		active[h.ID] = true
		conf, ok := a.runs(read, h)
		if !ok {
			continue
		}
		if to := a.collectorsOf(conf.pool); len(to) > 0 {
			ad, sig := a.s.hostAd(h, st, conf, a.lifetime())
			entries = append(entries, hostEntry{id: h.ID, sig: sig, ad: ad, to: to})
		}
	}
	a.forget(active)
	j := job{entries: entries, self: a.s.selfAd(counts, len(entries), snap, a.lifetime()), all: all, known: snap != nil,
		revoked: revoked}
	for _, t := range a.targets {
		if a.working {
			give(t, j)
		} else if a.take(t, j) {
			// Without workers, as in tests, the round does their work.
			a.roundTo(ctx, t)
		}
	}
}

// give hands a round's work to a collector's worker. Work that the worker has
// not taken yet is replaced, but what it asked for is kept.
func give(t *target, j job) {
	select {
	case old := <-t.jobs:
		j.all = j.all || old.all
		j.revoked = append(old.revoked, j.revoked...)
	default:
	}
	t.jobs <- j // the worker only takes, so there is room
}

// work does a collector's part of each round, and tries a collector that is
// down again when it is due, until ctx ends.
func (a *advertiser) work(ctx context.Context, t *target) {
	retry := time.NewTimer(0)
	retry.Stop()
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-t.jobs:
			if !a.take(t, j) {
				continue
			}
			retry.Stop()
		case <-retry.C:
		}
		a.roundTo(ctx, t)
		if wait := time.Until(t.retryAt); wait > 0 {
			retry.Reset(wait)
		}
	}
}

// take makes j a collector's latest work, and reports whether to do it now:
// not while the collector waits to be tried again.
func (a *advertiser) take(t *target, j job) bool {
	for _, id := range j.revoked {
		if _, ok := t.sent[id]; !ok {
			t.sent[id] = "" // so that it is invalidated
		}
	}
	t.job, t.all = &j, t.all || j.all
	return !time.Now().Before(t.retryAt)
}

// roundTo does the latest round's work at one collector: it sends the ads
// that the collector should have and has not, and invalidates those that it
// should no longer have. A collector that is down is sent everything again.
func (a *advertiser) roundTo(ctx context.Context, t *target) {
	j := t.job
	if j == nil {
		return
	}
	all := t.all || t.failing
	ads := []*classad.ClassAd{j.self}
	var ids, sigs []string
	keep := map[string]bool{}
	for _, e := range j.entries {
		if !e.to[t.addr] {
			continue
		}
		keep[e.id] = true
		if all || t.sent[e.id] != e.sig {
			ads = append(ads, e.ad)
			ids, sigs = append(ids, e.id), append(sigs, e.sig)
		}
	}
	var gone []string
	if j.known {
		for id := range t.sent {
			if !keep[id] {
				gone = append(gone, id)
			}
		}
		slices.Sort(gone)
	}
	if !all && len(ids) == 0 && len(gone) == 0 {
		return
	}

	update, cancel := context.WithTimeout(ctx, advertiseLimit)
	defer cancel()
	var errs []error
	if t.failing {
		// One ad first, so that a collector that is still down is reached for
		// once, and not once for each ad.
		errs = a.send(update, t.addr, ads[:1], commands.UPDATE_AD_GENERIC)
		if len(errs) == 1 && errs[0] == nil && len(ads) > 1 {
			errs = append(errs, a.send(update, t.addr, ads[1:], commands.UPDATE_AD_GENERIC)...)
		}
	} else {
		errs = a.send(update, t.addr, ads, commands.UPDATE_AD_GENERIC)
	}
	for i, id := range ids {
		if i+1 < len(errs) && errs[i+1] == nil {
			t.sent[id] = sigs[i]
		}
	}
	failed, first := failures(errs, len(ads))
	down := failed == len(ads)
	n := len(ads)
	if !down && len(gone) > 0 {
		invalidate, cancel := context.WithTimeout(ctx, advertiseLimit)
		defer cancel()
		queries := make([]*classad.ClassAd, len(gone))
		for i, id := range gone {
			queries[i] = invalidation(id)
		}
		errs := a.send(invalidate, t.addr, queries, commands.INVALIDATE_ADS_GENERIC)
		for i, id := range gone {
			if i < len(errs) && errs[i] == nil {
				delete(t.sent, id)
			}
		}
		f, err := failures(errs, len(queries))
		failed, n = failed+f, n+len(queries)
		if first == nil {
			first = err
		}
	}
	if ctx.Err() == nil {
		a.outcome(t, down, n, failed, first)
		if !down {
			t.all = false
		}
	}
}

// failures counts the ads that did not go, of n.
func failures(errs []error, n int) (int, error) {
	failed := 0
	var first error
	for i := range n {
		err := fmt.Errorf("not sent")
		if i < len(errs) {
			err = errs[i]
		}
		if err != nil {
			failed++
			if first == nil {
				first = err
			}
		}
	}
	return failed, first
}

// outcome keeps a collector that is down from being tried again at once, and
// logs a failure at most every advertiseWarnEvery, and the end of failures.
func (a *advertiser) outcome(t *target, down bool, n, failed int, err error) {
	if down {
		t.failures++
		t.retryAt = time.Now().Add(min(advertiseGap<<min(t.failures-1, 10), a.interval))
	} else {
		t.failures, t.retryAt = 0, time.Time{}
	}
	t.failing = down
	switch {
	case failed == 0 && !t.warnedAt.IsZero():
		a.s.log.Info("advertising to the collector works again", "collector", t.addr)
		t.warnedAt = time.Time{}
	case failed == 0:
	case t.warnedAt.IsZero() || time.Since(t.warnedAt) >= advertiseWarnEvery:
		t.warnedAt = time.Now()
		a.s.log.Warn("could not advertise to the collector", "collector", t.addr, "failed", failed, "ads", n, "err", err)
	}
}

// runs returns what a machine runs: the configuration that it said it
// applied, if that is what it was last told, or failing that what it was last
// known to run. It reports false if that is not known.
func (k *running) runs(ctx context.Context, h *store.Host) (applied, bool) {
	if h.Status != nil {
		last, err := k.s.store.LastDesired(ctx, h.ID)
		if err == nil && last != nil && last.Generation == h.Status.Generation {
			if conf, ok := k.conf(last); ok {
				k.applied[h.ID] = conf
				return conf, true
			}
		}
	}
	conf, ok := k.applied[h.ID]
	return conf, ok
}

// conf is what matters here of a configuration that a machine was told.
func (k *running) conf(d *api.Desired) (applied, bool) {
	values := map[string]string{}
	var rel *release.Release
	var digest string
	if d.Release != nil {
		digest = d.Release.Digest()
		if rel = k.releases[digest]; rel == nil {
			var err error
			if rel, err = k.s.trust(d.Endorsements).Open(d.Release); err != nil {
				return applied{}, false
			}
			k.releases[digest] = rel
		}
		for n, v := range rel.Variables {
			if v.Default != nil {
				values[n] = *v.Default
			}
		}
	}
	maps.Copy(values, d.Values)
	out := applied{generation: d.Generation, digest: digest, pool: strings.TrimSpace(values[poolVariable]), release: rel}
	out.central = out.pool
	if rel != nil && out.central == "" {
		for _, n := range slices.Sorted(maps.Keys(rel.Variables)) {
			if knobKind(rel.Format, n, rel.Variables[n]) == kindPool && strings.TrimSpace(values[n]) != "" {
				out.central = strings.TrimSpace(values[n])
				break
			}
		}
	}
	return out, true
}

// collectorsOf returns the collectors that a machine of a pool is advertised
// to: those in the pool's list, or every one if it has none.
func (a *advertiser) collectorsOf(pool string) map[string]bool {
	out := map[string]bool{}
	var list []config.Collector
	if pool != "" {
		list, _ = config.ParseCollectors(pool)
	}
	for _, t := range a.targets {
		if pool == "" || slices.ContainsFunc(list, func(c config.Collector) bool { return c.String() == t.addr }) {
			out[t.addr] = true
		}
	}
	return out
}

// poolVariable is the variable of a release that names a machine's pool.
const poolVariable = "pool"

// invalidation is the query that removes a machine's ad.
func invalidation(id string) *classad.ClassAd {
	q := classad.New()
	q.InsertAttrString("MyType", "Query")
	q.InsertAttrString("TargetType", HostAdType)
	q.InsertAttrString("Name", id)
	if expr, err := classad.ParseExpr(fmt.Sprintf("Name == %q", id)); err == nil {
		q.InsertExpr("Requirements", expr)
	}
	noAddress(q)
	return q
}

// noAddress says that the ad has no address to contact. Without MyAddress,
// one of the loopback interface would be added.
func noAddress(ad *classad.ClassAd) {
	ad.InsertValue("MyAddress", classad.NewUndefinedValue())
}

// adStateText is a state's sentence for an ad. Where the page's sentence
// quotes the machine or a setting, the ad's does not.
func adStateText(st webState) string {
	switch st.Key {
	case "refused":
		return "It refused its configuration."
	case "attention":
		return "Its settings do not work with its profile. It keeps its previous configuration."
	case stateNotInPool:
		return "The collector of its pool has no ad from it."
	}
	return st.Text
}

// zygoteVersion is the shape of a released htc-zygote's version, such as
// v1.2.3 or v1.2.3-rc.4.
var zygoteVersion = regexp.MustCompile(`^v[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}(-[A-Za-z]{1,16}\.?[0-9]{0,6})?$`)

// zygoteArches are the architectures that htc-zygote is built for.
var zygoteArches = []string{"amd64", "arm64"}

// hostAd is a machine's ad. It has some of what staff see of the machine, but
// not who owns it, nor any text from it but a version and an architecture of
// known shape: every user of the pool may read the ad, and a machine's text
// may give addresses away. sig is the ad without the time that
// the machine was last heard from and its counts, which change all the time.
func (s *Server) hostAd(h *store.Host, st webState, conf applied, lifetime time.Duration) (ad *classad.ClassAd, sig string) {
	ad = classad.New()
	str := func(name, v string) {
		if v != "" {
			ad.InsertAttrString(name, v)
		}
	}
	ad.InsertAttrString("MyType", HostAdType)
	ad.InsertAttrString("Name", h.ID)
	noAddress(ad)
	ad.InsertAttr("ClassAdLifetime", int64(lifetime/time.Second))
	ad.InsertAttrString("FleetState", st.Key)
	str("FleetStateText", adStateText(st))
	str("FleetProfile", h.Profile)
	str("FleetPool", conf.pool)
	ad.InsertAttrBool("FleetSuspended", h.Suspended)
	// Of the machine's own words, only those of a known shape.
	if zygoteVersion.MatchString(h.Machine.Zygote) {
		str("FleetZygoteVersion", h.Machine.Zygote)
	}
	if slices.Contains(zygoteArches, h.Machine.Arch) {
		str("FleetArch", h.Machine.Arch)
	}
	// What it runs, as htc-fleetd knows it rather than as the machine says.
	str("FleetReleaseDigest", conf.digest)
	str("FleetGeneration", conf.generation)
	if r := h.Status; r != nil {
		ad.InsertAttrBool("FleetRefused", r.Refused != "")
		ad.InsertAttrBool("FleetRolledBack", r.RolledBack)
		ad.InsertAttrBool("FleetOwnerPaused", r.OwnerPaused)
		if slices.Contains([]string{api.SelfUpdateOn, api.SelfUpdatePackage, api.SelfUpdatePackageOn, api.SelfUpdatePackageLocal, api.SelfUpdateOff}, r.SelfUpdate) {
			str("FleetSelfUpdate", r.SelfUpdate)
		}
		ad.InsertAttrBool("FleetUpdateFailing", s.agent(h).Error != "")
		// Only the release's components, whose names are known.
		var failed []string
		for _, c := range r.Components {
			if c.State == "failed" && conf.release != nil &&
				slices.ContainsFunc(conf.release.Components, func(rc release.Component) bool { return rc.Name == c.Name }) {
				failed = append(failed, c.Name)
			}
		}
		str("FleetFailedComponents", strings.Join(failed, ","))
		ad.InsertAttrBool("FleetSendsLogs", r.SendsLogs)
		ad.InsertAttrBool("FleetDockerFailing", r.DockerProblem != "")
		ad.InsertAttrBool("FleetSendFailing", r.SendProblem != "")
		ad.InsertAttrBool("FleetIsolationFailing", r.IsolationProblem != "")
	}
	sig = ad.String()
	if !h.SeenAt.IsZero() {
		ad.InsertAttr("FleetLastHeardFrom", h.SeenAt.Unix())
	}
	if r := h.Status; r != nil {
		ad.InsertAttr("FleetAuditWaiting", r.AuditWaiting)
		ad.InsertAttr("FleetLogsWaiting", r.LogsWaiting)
	}
	return ad, sig
}

// selfAd is htc-fleetd's own ad.
func (s *Server) selfAd(counts map[string]int, advertised int, snap *fleetrepo.Snapshot, lifetime time.Duration) *classad.ClassAd {
	ad := classad.New()
	name := s.cfg.PublicURL
	if u, err := url.Parse(s.cfg.PublicURL); err == nil {
		name = u.Host
	}
	ad.InsertAttrString("MyType", SelfAdType)
	ad.InsertAttrString("Name", name)
	noAddress(ad)
	ad.InsertAttr("ClassAdLifetime", int64(lifetime/time.Second))
	ad.InsertAttrString("FleetURL", s.cfg.PublicURL)
	ad.InsertAttrString("FleetVersion", version.Version)
	for _, key := range hostStates {
		ad.InsertAttr("FleetHosts"+camel(key), int64(counts[key]))
	}
	ad.InsertAttr("FleetHostsAdvertised", int64(advertised))
	if snap != nil {
		ad.InsertAttrString("FleetCommit", snap.Commit)
		if since := s.syncState().Since; !since.IsZero() {
			ad.InsertAttr("FleetCommitTime", since.Unix())
		}
	}
	return ad
}

// camel writes "rolled-back" as "RolledBack".
func camel(key string) string {
	var b strings.Builder
	up := true
	for _, r := range key {
		switch {
		case r == '-':
			up = true
		case up:
			b.WriteRune(unicode.ToUpper(r))
			up = false
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
