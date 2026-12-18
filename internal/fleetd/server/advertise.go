package server

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/fleetrepo"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/version"
)

// The types of the ads that htc-fleetd sends to HTCondor's collectors: one for
// each machine of the pool, and one for itself.
const (
	HostAdType = "HTCFleetHost"
	SelfAdType = "HTCFleetd"
)

const (
	// advertiseGap is the least time between two sendings for changes.
	advertiseGap = 30 * time.Second
	// advertiseSettle lets the changes of a moment go together.
	advertiseSettle = 2 * time.Second
	// advertiseCheck is how often the machines' states are compared with
	// what was sent, so that a machine that fell silent is soon offline.
	advertiseCheck = time.Minute
	// advertiseLimit bounds one sending.
	advertiseLimit = time.Minute
	// advertiseWarnEvery bounds the warnings while sending fails.
	advertiseWarnEvery = 10 * time.Minute
)

// hostStates are the keys of describe, which the self ad counts.
var hostStates = []string{"running", "updating", "unassigned", "paused", "suspended", "failed", "rolled-back", "refused",
	"offline", "new", "attention", "unknown", "awaiting", "revoked"}

// sendAds sends ads with one command, and returns an error for each ad that
// did not go, or one for all.
type sendAds func(ctx context.Context, ads []*classad.ClassAd, cmd commands.CommandType) []error

// advertiser sends the ads.
type advertiser struct {
	s         *Server
	collector *htcondor.Collector
	sec       *security.SecurityConfig
	pools     map[string]bool // the collectors, as config.CollectorAddress gives them
	interval  time.Duration
	prompt    chan struct{}
	send      sendAds

	// The rest belongs to run.
	sent     map[string]string // what was last sent of each machine advertised, as hostAd's sig
	started  bool
	lastSend time.Time
	failing  bool
	warnedAt time.Time
}

// advertiserSecurity is how htc-fleetd authenticates to the collectors: as
// HTCondor's configuration says for a client, with the token of
// FLEETD.SEC_TOKEN_DIRECTORY and none from anywhere else.
func advertiserSecurity(cfg *config.Config) (*security.SecurityConfig, error) {
	cc, err := cfg.HTCondor()
	if err != nil {
		return nil, err
	}
	sec, err := htcondor.GetSecurityConfig(cc, int(commands.UPDATE_AD_GENERIC), "CLIENT")
	if err != nil {
		return nil, fmt.Errorf("the security settings for the collectors: %w", err)
	}
	sec.Token, sec.TokenFile, sec.TokenDir = "", "", cfg.Advertise.TokenDir
	return sec, nil
}

// CheckAdvertiser reports whether advertising as cfg describes could begin.
// It is nil if cfg advertises nothing.
func CheckAdvertiser(cfg *config.Config) error {
	if len(cfg.Advertise.Collectors) == 0 {
		return nil
	}
	_, err := advertiserSecurity(cfg)
	return err
}

// newAdvertiser makes the advertiser that cfg describes, which is s's own but
// in tests.
func newAdvertiser(s *Server, cfg *config.Config) (*advertiser, error) {
	a := cfg.Advertise
	sec, err := advertiserSecurity(cfg)
	if err != nil {
		return nil, err
	}
	cc, err := cfg.HTCondor()
	if err != nil {
		return nil, err
	}
	ad := &advertiser{s: s, sec: sec, pools: map[string]bool{}, interval: a.Interval.D(), prompt: make(chan struct{}, 1),
		collector: htcondor.NewCollector(strings.Join(a.Collectors, ",")).WithConfig(cc), sent: map[string]string{}}
	for _, c := range a.Collectors {
		addr, err := config.CollectorAddress(c)
		if err != nil {
			return nil, err
		}
		ad.pools[addr] = true
	}
	ad.send = s.sendAds
	if ad.send == nil {
		ad.send = ad.toCollectors
	}
	return ad, nil
}

// toCollectors sends ads to every collector, over one connection to each.
func (a *advertiser) toCollectors(ctx context.Context, ads []*classad.ClassAd, cmd commands.CommandType) []error {
	ctx = htcondor.WithSecurityConfig(ctx, a.sec)
	return a.collector.AdvertiseMultiple(ctx, ads, &htcondor.AdvertiseOptions{Command: cmd})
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
// It ends with ctx, and leaves the ads to expire.
func (a *advertiser) run(ctx context.Context) {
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
			if time.Since(a.lastSend) >= advertiseGap {
				a.round(ctx, false)
			}
		case <-a.prompt:
			if soon == nil {
				later = time.NewTimer(max(advertiseSettle, advertiseGap-time.Since(a.lastSend)))
				soon = later.C
			}
		case <-soon:
			soon = nil
			a.round(ctx, false)
		}
	}
}

// round sends the ads of the machines and of htc-fleetd. With all it sends
// every machine's; otherwise those that changed since they were last sent,
// but for the time it was last heard from and its counts, and nothing if none did. A machine that is advertised no more is
// invalidated, once.
func (a *advertiser) round(parent context.Context, all bool) {
	ctx, cancel := context.WithTimeout(parent, advertiseLimit)
	defer cancel()
	hosts, err := a.s.store.Hosts(ctx)
	if err != nil {
		if parent.Err() == nil {
			a.outcome(1, 1, err)
		}
		return
	}
	snap := a.s.snapshot()
	counts := map[string]int{}
	var ads []*classad.ClassAd
	var ids, sigs []string
	keep := map[string]bool{}
	starting := !a.started
	a.started = true
	for _, h := range hosts {
		asg := a.s.assignment(h)
		st := a.s.describe(h, asg)
		counts[st.Key]++
		if snap == nil {
			continue // whose pool is unknown
		}
		// The machines revoked before a start may still be advertised.
		if starting && h.State == store.StateRevoked && time.Since(h.RevokedAt) < a.lifetime() {
			a.sent[h.ID] = ""
		}
		pool, ok := a.included(h, asg)
		if !ok {
			continue
		}
		keep[h.ID] = true
		ad, sig := a.s.hostAd(h, st, pool, a.lifetime())
		if !all && a.sent[h.ID] == sig {
			continue
		}
		ads = append(ads, ad)
		ids, sigs = append(ids, h.ID), append(sigs, sig)
	}
	var gone []string
	if snap != nil {
		for id := range a.sent {
			if !keep[id] {
				gone = append(gone, id)
			}
		}
		slices.Sort(gone)
	}
	if !all && len(ads) == 0 && len(gone) == 0 {
		return
	}
	ads = append(ads, a.s.selfAd(counts, len(keep), snap, a.lifetime()))
	a.lastSend = time.Now()
	errs := a.send(ctx, ads, commands.UPDATE_AD_GENERIC)
	// A machine whose ad did not go is sent again in the next round.
	for i, id := range ids {
		if i < len(errs) && errs[i] == nil {
			a.sent[id] = sigs[i]
		}
	}
	failed, first := failures(errs)
	n := len(ads)
	if len(gone) > 0 {
		queries := make([]*classad.ClassAd, len(gone))
		for i, id := range gone {
			queries[i] = invalidation(id)
			delete(a.sent, id)
		}
		f, err := failures(a.send(ctx, queries, commands.INVALIDATE_ADS_GENERIC))
		failed, n = failed+f, n+len(queries)
		first = firstErr(first, err)
	}
	if parent.Err() == nil {
		a.outcome(n, failed, first)
	}
}

func failures(errs []error) (int, error) {
	n := 0
	var first error
	for _, err := range errs {
		if err != nil {
			n++
			first = firstErr(first, err)
		}
	}
	return n, first
}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// outcome logs a failure at most every advertiseWarnEvery, and the end of
// failures.
func (a *advertiser) outcome(n, failed int, err error) {
	switch {
	case failed == 0 && a.failing:
		a.failing = false
		a.s.log.Info("advertising to the collector works again")
	case failed == 0:
	case !a.failing || time.Since(a.warnedAt) >= advertiseWarnEvery:
		a.failing, a.warnedAt = true, time.Now()
		a.s.log.Warn("could not advertise to the collector", "failed", failed, "ads", n, "err", err)
	}
}

// included reports whether a machine is advertised, and the pool it is given.
// It is advertised if it is enrolled and its pool is one of the collectors,
// or it is given none.
func (a *advertiser) included(h *store.Host, asg *assignment) (string, bool) {
	if h.State != store.StateActive || asg == nil {
		return "", false
	}
	pool := strings.TrimSpace(asg.effective()[poolVariable])
	if pool == "" {
		return "", true
	}
	addr, err := config.CollectorAddress(pool)
	return pool, err == nil && a.pools[addr]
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

// hostAd is a machine's ad. It has what staff see of the machine, but not
// who owns it: every user of the pool may read it. sig is the ad without the
// time that the machine was last heard from and its counts, which change all
// the time.
func (s *Server) hostAd(h *store.Host, st webState, pool string, lifetime time.Duration) (ad *classad.ClassAd, sig string) {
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
	str("FleetStateText", st.Text)
	str("Machine", h.Machine.Hostname)
	str("FleetProfile", h.Profile)
	str("FleetPool", pool)
	ad.InsertAttrBool("FleetSuspended", h.Suspended)
	str("FleetZygoteVersion", h.Machine.Zygote)
	str("FleetProduct", h.Machine.Product)
	str("FleetGPU", h.Machine.GPU)
	str("FleetArch", h.Machine.Arch)
	str("FleetOS", h.Machine.OS)
	if r := h.Status; r != nil {
		str("FleetReleaseDigest", r.ReleaseDigest)
		str("FleetGeneration", r.Generation)
		str("FleetRefused", r.Refused)
		ad.InsertAttrBool("FleetRolledBack", r.RolledBack)
		ad.InsertAttrBool("FleetOwnerPaused", r.OwnerPaused)
		str("FleetSelfUpdate", r.SelfUpdate)
		str("FleetUpdateError", s.agent(h).Error)
		var failed []string
		for _, c := range r.Components {
			if c.State == "failed" {
				failed = append(failed, c.Name)
			}
		}
		str("FleetFailedComponents", strings.Join(failed, ","))
		ad.InsertAttrBool("FleetSendsLogs", r.SendsLogs)
		str("FleetDockerProblem", r.DockerProblem)
		str("FleetSendProblem", r.SendProblem)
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
