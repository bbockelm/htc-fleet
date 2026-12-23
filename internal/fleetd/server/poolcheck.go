package server

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
	condorconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/logstore"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
)

const (
	// poolGrace is how long after its components last started a machine is
	// not looked for in its pool. A startd sends its ads when it starts and
	// then every UPDATE_INTERVAL, five minutes by default; before that, a
	// machine fetches a pool token from here and may register with a
	// broker. Fifteen minutes are three of the startd's updates.
	poolGrace = 15 * time.Minute
	// poolMisses is how many rounds in a row a collector must lack a
	// machine's ads before the machine has a problem.
	poolMisses = 2
	// poolLimit bounds the reading of the machines, and each query.
	poolLimit = time.Minute
	// poolLogWindow and poolLogLines bound what is read of a machine's
	// HTCondor log for the reason.
	poolLogWindow = 30 * time.Minute
	poolLogLines  = 20
	// poolTellQuiet is how long after staff were told of a machine missing
	// from its pool they are not told of it again.
	poolTellQuiet = 24 * time.Hour
	// stateNotInPool is the key of describe for a machine that its pool's
	// collector lacks.
	stateNotInPool = "not-in-pool"
)

// poolProjection are the attributes asked of each ad: enough to tell whose
// it is.
var poolProjection = []string{"AuthenticatedIdentity", "Name", "Machine", "LastHeardFrom"}

// queryPool asks one collector for the startds' ads that meet constraint,
// with the attributes of projection, at most limit of them.
type queryPool func(ctx context.Context, collector, constraint string, projection []string, limit int) ([]*classad.ClassAd, error)

// poolChecker asks the collector of each machine's pool, once each interval,
// whether it has the machine's ads, and keeps a problem for each machine
// that should be in its pool and is not.
type poolChecker struct {
	sec      *security.SecurityConfig
	cc       *condorconfig.Config
	interval time.Duration
	query    queryPool
	// identity is that of the pool tokens issued here, with {host} for the
	// machine's identifier, or "" if none are issued.
	identity string

	mu       sync.Mutex
	problems map[string]string // by machine: what the page says

	// The rest belongs to run.
	running
	collectors map[string]*htcondor.Collector // by address
	misses     map[string]map[string]int      // rounds in a row, by machine and collector
	// proven are the collectors that sent an ad with the identity of one of
	// the tokens issued here: those that record AuthenticatedIdentity.
	proven   map[string]bool
	warnedAt map[string]time.Time // by collector
	toldAt   map[string]time.Time // when staff were last told of each machine
}

// newPoolChecker makes the pool check that cfg describes, which is s's own
// but in tests.
func newPoolChecker(s *Server, cfg *config.Config) (*poolChecker, error) {
	sec, err := collectorSecurity(cfg, cfg.PoolCheck.TokenDir)
	if err != nil {
		return nil, err
	}
	cc, err := cfg.HTCondor()
	if err != nil {
		return nil, err
	}
	p := &poolChecker{sec: sec, cc: cc, interval: cfg.PoolCheck.Interval.D(), query: s.queryPool, problems: map[string]string{},
		running: newRunning(s), collectors: map[string]*htcondor.Collector{}, misses: map[string]map[string]int{},
		proven: map[string]bool{}, warnedAt: map[string]time.Time{}, toldAt: map[string]time.Time{}}
	if s.minter != nil {
		p.identity = cfg.PoolTokens.Identity
	}
	if p.query == nil {
		p.query = p.ask
	}
	return p, nil
}

// ask queries a collector for slot ads, over one connection.
func (p *poolChecker) ask(ctx context.Context, collector, constraint string, projection []string, limit int) ([]*classad.ClassAd, error) {
	c := p.collectors[collector]
	if c == nil {
		c = htcondor.NewCollector(collector).WithConfig(p.cc)
		p.collectors[collector] = c
	}
	ctx = htcondor.WithSecurityConfig(ctx, p.sec)
	ads, _, err := c.QueryAdsWithOptions(ctx, htcondor.StartdAdType, constraint, &htcondor.QueryOptions{Limit: limit, Projection: projection})
	return ads, err
}

// problem is why a machine is not in its pool, or "" if nothing says so.
func (p *poolChecker) problem(id string) string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.problems[id]
}

// run checks each interval until ctx ends.
func (p *poolChecker) run(ctx context.Context) {
	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.round(ctx)
		}
	}
}

// poolHost is a machine that should be in its pool.
type poolHost struct {
	h *store.Host
	// byIdentity says that its ads carry the identity of the tokens issued
	// here. Otherwise they are known by its host name, which is less exact:
	// HTCondor may name the machine otherwise, as chtc-spark's
	// NETWORK_HOSTNAME does, and another machine may have the same name.
	byIdentity bool
	short      string // the first part of its host name, in lower case
}

// round asks each collector that should have machines' ads for them, once,
// and updates the machines' problems. A collector that cannot be asked
// leaves its machines without one: what it has is not known.
func (p *poolChecker) round(ctx context.Context) {
	read, cancel := context.WithTimeout(ctx, poolLimit)
	defer cancel()
	now := time.Now()
	hosts, err := p.s.store.Hosts(read)
	var acts map[string]store.ActivityInterval
	if err == nil {
		acts, err = p.s.store.ActivityNow(read, now.Add(-nowWithin))
	}
	if err != nil {
		if ctx.Err() == nil {
			p.s.log.Warn("could not check the machines in their pools", "err", err)
		}
		return
	}
	active := map[string]bool{}
	byID := map[string]*store.Host{}
	at := map[string][]*poolHost{} // by collector
	for _, h := range hosts {
		if h.State != store.StateActive {
			continue
		}
		active[h.ID], byID[h.ID] = true, h
		conf, ok := p.runs(read, h)
		if !ok || !p.expected(h, acts[h.ID], now) {
			continue
		}
		ph := &poolHost{h: h, short: shortName(h.Machine.Hostname)}
		if p.identity != "" {
			tokens, err := p.s.store.LivePoolTokens(read, h.ID)
			ph.byIdentity = err == nil && len(tokens) > 0
		}
		list, _ := config.ParseCollectors(conf.central)
		for _, c := range list {
			at[c.String()] = append(at[c.String()], ph)
		}
	}
	p.forget(active)
	misses := map[string]map[string]int{}
	problems := map[string]string{}
	for _, addr := range slices.Sorted(maps.Keys(at)) {
		hs := at[addr]
		constraint := p.constraint(hs)
		if constraint == "" {
			continue // nothing to know them by
		}
		limit := 16*len(hs) + 64
		ask, cancel := context.WithTimeout(ctx, poolLimit)
		ads, err := p.query(ask, addr, constraint, poolProjection, limit)
		cancel()
		if err == nil && len(ads) >= limit {
			err = fmt.Errorf("more than %d ads might be the machines'", limit-1)
		}
		if ctx.Err() != nil {
			return
		}
		p.outcome(addr, err)
		if err != nil {
			continue
		}
		present := p.match(addr, ads, hs)
		for _, ph := range hs {
			id := ph.h.ID
			if present[id] || ph.byIdentity && !p.proven[addr] {
				continue
			}
			if misses[id] == nil {
				misses[id] = map[string]int{}
			}
			n := p.misses[id][addr] + 1
			misses[id][addr] = n
			if n >= poolMisses && problems[id] == "" {
				problems[id] = collectorName(addr) + " has no ad from this machine."
			}
		}
	}
	p.misses = misses
	maps.DeleteFunc(p.collectors, func(addr string, _ *htcondor.Collector) bool { return at[addr] == nil })
	p.publish(ctx, problems, byID)
}

// expected reports whether a machine should be in its pool now: it is
// connected, runs its latest configuration without a problem, says that jobs
// may start or run, and its components started poolGrace ago or more.
func (p *poolChecker) expected(h *store.Host, now store.ActivityInterval, at time.Time) bool {
	if p.s.condition(h, p.s.assignment(h)).Key != "running" {
		return false
	}
	if now.State != api.ActivityReady && now.State != api.ActivityWorking || at.Sub(now.End) > nowWithin {
		return false
	}
	started := componentsStarted(h)
	return !started.IsZero() && at.Sub(started) >= poolGrace
}

// componentsStarted is when the last of a machine's components started, by
// the clock here, or zero if it has none.
func componentsStarted(h *store.Host) time.Time {
	st := h.Status
	if st == nil {
		return time.Time{}
	}
	var last time.Time
	for _, c := range st.Components {
		if c.Since.After(last) {
			last = c.Since
		}
	}
	if last.IsZero() || st.Time.IsZero() || h.StatusAt.IsZero() {
		return last
	}
	return last.Add(h.StatusAt.Sub(st.Time))
}

// constraint picks the ads that might be those of machines: the slots,
// but for dynamic ones, that carry the identity of a token issued here or
// have one of the host names of machines that are known by name. It is ""
// if no machine can be known.
func (p *poolChecker) constraint(hs []*poolHost) string {
	var or []string
	if p.identity != "" && slices.ContainsFunc(hs, func(ph *poolHost) bool { return ph.byIdentity }) {
		or = append(or, fmt.Sprintf(`regexp("%s", AuthenticatedIdentity, "i")`, identityPattern(p.identity)))
	}
	var names []string
	for _, ph := range hs {
		if !ph.byIdentity && ph.short != "" {
			names = append(names, ph.short)
		}
	}
	slices.Sort(names)
	if names = slices.Compact(names); len(names) > 0 {
		or = append(or, fmt.Sprintf(`regexp("^(%s)([.-]|$)", Machine, "i")`, strings.Join(names, "|")))
	}
	if len(or) == 0 {
		return ""
	}
	return `SlotType =!= "Dynamic" && (` + strings.Join(or, " || ") + ")"
}

// identityPattern is a regular expression of the identities that a template
// such as {host}@pool.example.org gives. A template has only letters,
// digits and ._-@, and the pattern has no backslash, which HTCondor's old
// ClassAd syntax on the wire would read otherwise.
func identityPattern(template string) string {
	before, after, _ := strings.Cut(template, "{host}")
	literal := func(s string) string { return strings.ReplaceAll(s, ".", "[.]") }
	return "^" + literal(before) + "[A-Za-z0-9._-]+" + literal(after) + "$"
}

// hostIDText is what a machine's identifier is made of.
var hostIDText = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// identityHost is the machine whose token's identity this is, by the
// template, or "".
func identityHost(template, identity string) string {
	before, after, ok := strings.Cut(template, "{host}")
	if !ok || len(identity) <= len(before)+len(after) ||
		!strings.EqualFold(identity[:len(before)], before) || !strings.EqualFold(identity[len(identity)-len(after):], after) {
		return ""
	}
	if id := identity[len(before) : len(identity)-len(after)]; hostIDText.MatchString(id) {
		return id
	}
	return ""
}

// shortName is the first part of a host name, in lower case, of letters,
// digits and '-' only, or "" if it has another character.
func shortName(name string) string {
	name, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(name)), ".")
	if name == "" || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		return ""
	}
	return name
}

// match returns the machines whose ads a collector sent. A machine known by
// name matches an ad whose Machine, or the host in its Name, begins with the
// first part of the machine's host name, whole or followed by '-'.
func (p *poolChecker) match(addr string, ads []*classad.ClassAd, hs []*poolHost) map[string]bool {
	present := map[string]bool{}
	byName := map[string][]string{}
	for _, ph := range hs {
		if !ph.byIdentity && ph.short != "" {
			byName[ph.short] = append(byName[ph.short], ph.h.ID)
		}
	}
	for _, ad := range ads {
		if who, ok := ad.EvaluateAttrString("AuthenticatedIdentity"); ok && p.identity != "" {
			if id := identityHost(p.identity, who); id != "" {
				p.proven[addr] = true
				present[id] = true
				continue
			}
		}
		var names []string
		if m, ok := ad.EvaluateAttrString("Machine"); ok {
			names = append(names, m)
		}
		if n, ok := ad.EvaluateAttrString("Name"); ok {
			_, host, _ := strings.Cut(n, "@")
			names = append(names, host)
		}
		for _, n := range names {
			short, _, _ := strings.Cut(strings.ToLower(n), ".")
			for name, ids := range byName {
				if short == name || strings.HasPrefix(short, name+"-") {
					for _, id := range ids {
						present[id] = true
					}
				}
			}
		}
	}
	return present
}

// collectorName is a collector as the page shows it: its host alone, if
// that is all there is to it.
func collectorName(addr string) string {
	c, err := config.ParseCollector(addr)
	if err == nil && c.Port == config.CollectorPort && c.Sock == "" {
		return c.Host
	}
	return addr
}

// outcome logs a failure to ask a collector at most every
// advertiseWarnEvery, and the end of failures.
func (p *poolChecker) outcome(addr string, err error) {
	warned := p.warnedAt[addr]
	switch {
	case err == nil && !warned.IsZero():
		p.s.log.Info("asking the collector for the machines' ads works again", "collector", addr)
		delete(p.warnedAt, addr)
	case err == nil:
	case warned.IsZero() || time.Since(warned) >= advertiseWarnEvery:
		p.warnedAt[addr] = time.Now()
		p.s.log.Warn("could not ask the collector for the machines' ads; whether they are there is not known", "collector", addr,
			"err", err)
	}
}

// updateFailures begin HTCondor's lines about an update that did not reach a
// collector, which name it next.
var updateFailures = []string{"Failed to start non-blocking update to ", "Failed to send non-blocking update to ",
	"Failed to send update to "}

// reason is what the machine's HTCondor log says lately of its updates to
// the collectors, as a sentence that begins with a space, or "".
func (p *poolChecker) reason(ctx context.Context, id string) string {
	ctx, cancel := context.WithTimeout(ctx, poolLimit)
	defer cancel()
	from := time.Now().Add(-poolLogWindow)
	var at time.Time
	said := ""
	for _, source := range []string{"condor", "ep"} {
		page, err := p.s.readLogs(ctx, id, logstore.Query{Source: source, From: from, Text: "failed update", Limit: poolLogLines})
		if err != nil {
			continue
		}
		for _, e := range page.Entries {
			if t := updateFailure(e.Text); t != "" && !e.Time.Before(at) {
				at, said = e.Time, t
			}
		}
	}
	if said == "" {
		return ""
	}
	return " HTCondor on the machine logged: " + said + "."
}

// updateFailure is the part of a line of HTCondor's log that says an update
// did not reach a collector, with the collector's address and port alone,
// or "" if the line says nothing of the kind.
func updateFailure(line string) string {
	for _, f := range updateFailures {
		_, rest, ok := strings.Cut(line, f)
		if !ok {
			continue
		}
		to, _, _ := strings.Cut(rest, " ")
		to = strings.TrimSuffix(to, ".")
		if inner, ok := strings.CutPrefix(to, "<"); ok {
			addr, _, _ := strings.Cut(strings.TrimSuffix(inner, ">"), "?")
			to = "<" + addr + ">"
		}
		return strings.TrimSpace(f + cleanText(to, 100))
	}
	return ""
}

// publish makes problems the machines' problems, logs those that come and
// go, and tells staff of those that come, with what the machine's HTCondor
// log says of its updates. The log is for staff alone, so the problem that
// owners see does not quote it.
func (p *poolChecker) publish(ctx context.Context, problems map[string]string, hosts map[string]*store.Host) {
	p.mu.Lock()
	old := p.problems
	p.problems = problems
	p.mu.Unlock()
	for _, id := range slices.Sorted(maps.Keys(problems)) {
		if _, was := old[id]; was {
			continue
		}
		why := problems[id] + p.reason(ctx, id)
		p.s.log.Warn("a machine is missing from its pool", "host", id, "problem", why)
		if t, ok := p.toldAt[id]; ok && time.Since(t) < poolTellQuiet {
			continue
		}
		if h := hosts[id]; h != nil {
			p.toldAt[id] = time.Now()
			p.s.notifyNotInPool(h, why)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(old)) {
		if _, still := problems[id]; !still {
			p.s.log.Info("a machine is no longer missing from its pool, or it is not known", "host", id)
		}
	}
	maps.DeleteFunc(p.toldAt, func(_ string, t time.Time) bool { return time.Since(t) >= poolTellQuiet })
	if !maps.Equal(old, problems) {
		p.s.advertiseSoon()
	}
}
