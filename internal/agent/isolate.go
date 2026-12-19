package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htc-fleet/internal/isolation"
	"github.com/bbockelm/htc-fleet/internal/panics"
	"github.com/bbockelm/htc-fleet/release"
)

// How the isolation of a release is kept, as the guard of chtc-spark did it.
const (
	lookupEvery    = 10 * time.Second // between lookups of the zones' hosts
	lookupLimit    = 5 * time.Second  // for one lookup
	isolationQuiet = 5 * time.Minute  // between repeats of the same complaint
	// isolationTrial is how long the isolation of a new release may take to
	// come into effect, while something is wrong, before the release fails.
	isolationTrial = 2 * time.Minute
)

// tableMarker is the file, in the state directory, that says that the table
// may be in the kernel. It is written before the first load and deleted once
// the table is.
func tableMarker(stateDir string) string { return filepath.Join(stateDir, "isolation-table") }

// tableKernel is a Kernel that can delete the table, as isolation.NFTables.
type tableKernel interface {
	isolation.Kernel
	Remove(supersede []string) error
}

// isolator keeps the isolation of what runs, with an isolation.Keeper, while
// anything is isolated. When nothing is isolated any more, it deletes the
// table; when it stops because the program does, the rules and the report
// stay.
//
// It writes the report run/host/isolation after each pass that leaves the
// kernel with the rules, and deletes it when a pass does not:
//
//	Time = <seconds since boot>
//	BlockedNets = "<the IPv4 networks a zone never reaches, as isolation.Rules.BlockedText>"
//	Gateways = "<the host's IPv4 gateways>"
//	BlockedNets6 = "<the IPv6 networks, as isolation.Rules.BlockedText6>"
//	Gateways6 = "<the host's IPv6 gateways, as ADDRESS%INTERFACE>"
type isolator struct {
	log    *slog.Logger
	kernel tableKernel
	// follow subscribes to changes, as isolation.Follow.
	follow func(context.Context) (isolation.Changes, error)
	// network reads the host's routes; resolvers its name servers.
	network   func() (isolation.Network, error)
	resolvers func() []netip.Addr
	// lookup gives a name's IPv4 and IPv6 addresses, or none.
	lookup   func(ctx context.Context, host string) []netip.Addr
	every    time.Duration        // between passes; isolation.Check if zero
	uptime   func() time.Duration // for the report's Time, as /proc/uptime
	report   string               // the report's path
	tmpDir   string
	marker   string // tableMarker
	stateDir string
	wake     func() // the engine, when ready changes
	panics   panics.Limiter

	changed chan struct{}

	mu      sync.Mutex
	want    *isolated // as the engine last said
	gen     int       // counts the changes of want
	decided bool      // the engine has said what it wants
	clear   bool      // the table is to go
	// looked is the want whose hosts names has: what the rules are made of.
	looked     *isolated
	names      map[string][]netip.Addr // the zones' hosts, as last looked up
	ready      string                  // key of the goal's plan whose zones the kernel has
	problem    string                  // why the kernel does not have the rules
	impossible bool                    // the problem is that this host cannot have them
	since      time.Time               // of the problem, without a pass in between
	said       string
	saidAt     time.Time
	passKey    string // of the goal's plan, in the pass under way
}

// isolated is what is to be isolated: the isolation of the goal, if it has
// any, and that of every other release whose containers still run.
type isolated struct {
	key string // the goal's plan's, if the goal is isolated; else ""
	// releases are those whose isolation is kept, the goal's first. Of zones
	// on the same bridge, the first one's is used.
	releases []isolatedRelease
	openNets []netip.Prefix
	// supersede: nothing of another release runs, so the tables that the
	// goal supersedes go.
	supersede bool
}

type isolatedRelease struct {
	key string // the plan's
	rel *release.Release
}

func (a *isolated) same(b *isolated) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.key == b.key && a.supersede == b.supersede && slices.Equal(a.openNets, b.openNets) &&
		slices.EqualFunc(a.releases, b.releases, func(x, y isolatedRelease) bool { return x.key == y.key })
}

func newIsolator(files *shared, log *slog.Logger, wake func()) *isolator {
	return &isolator{
		log: log, kernel: &isolation.NFTables{}, follow: isolation.Follow(0),
		network:   func() (isolation.Network, error) { return isolation.ReadNetwork(0) },
		resolvers: func() []netip.Addr { return isolation.ReadResolvers(isolation.ResolvConfs...) },
		lookup:    lookupHost,
		uptime:    sinceBoot,
		report:    filepath.Join(files.run, "host", "isolation"),
		tmpDir:    files.run,
		marker:    tableMarker(files.state),
		stateDir:  files.state,
		wake:      wake,
		changed:   make(chan struct{}, 1),
		names:     map[string][]netip.Addr{},
	}
}

// lookupHost gives the IPv4 and the IPv6 addresses of a name, sorted, IPv4
// first. Each family is looked up at once, with lookupLimit of its own; one
// that fails, has no address or is not looked up in time adds none.
func lookupHost(ctx context.Context, host string) []netip.Addr {
	return lookupFamilies(ctx, net.DefaultResolver, host)
}

// netResolver is the part of net.Resolver that lookupFamilies uses.
type netResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

func lookupFamilies(ctx context.Context, r netResolver, host string) []netip.Addr {
	networks := []string{"ip4", "ip6"}
	found := make([][]netip.Addr, len(networks))
	panicked := make([]error, len(networks))
	var wg sync.WaitGroup
	for n, network := range networks {
		wg.Go(func() {
			panicked[n] = panics.Catch("a lookup", func() error {
				ctx, cancel := context.WithTimeout(ctx, lookupLimit)
				defer cancel()
				addrs, err := r.LookupNetIP(ctx, network, host)
				if err != nil || ctx.Err() != nil {
					return nil
				}
				for _, a := range addrs {
					if a = a.Unmap(); a.Is4() == (network == "ip4") && a.Zone() == "" {
						found[n] = append(found[n], a)
					}
				}
				return nil
			})
		})
	}
	wg.Wait()
	// Not in a goroutine of its own, where nothing would catch it.
	for _, err := range panicked {
		if err != nil {
			panic(err)
		}
	}
	out := slices.Concat(found...)
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return slices.Compact(out)
}

// set says what is to be isolated now; nil: nothing, and the table goes. The
// Keeper makes rules of it once its hosts have been looked up.
func (i *isolator) set(want *isolated) {
	i.mu.Lock()
	first := !i.decided
	i.decided = true
	if want.same(i.want) && !first {
		i.mu.Unlock()
		return
	}
	if i.want == nil && want != nil {
		// A deletion that failed is not tried again: the table is loaded
		// anew. Its failure is not the new isolation's.
		i.problem, i.impossible, i.since = "", false, time.Time{}
	}
	i.want, i.gen, i.clear = want, i.gen+1, want == nil
	i.mu.Unlock()
	notify(i.changed)
}

// inEffect says whether the kernel has rules made with the zones of the
// goal's plan, and if not, why.
func (i *isolator) inEffect(key string) (bool, string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.ready == key {
		return true, ""
	}
	if i.problem != "" {
		return false, "the isolation of its networks is not in place: " + i.problem
	}
	return false, "waiting for the isolation of its networks"
}

// trouble is why the rules that are wanted are not in the kernel, or the
// table that is not wanted is, if so, and whether that is because this host
// cannot have them at all.
func (i *isolator) trouble() (problem string, impossible bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.want == nil && !i.clear {
		return "", false
	}
	return i.problem, i.impossible
}

// troubledSince is when the problem began: no pass has left the kernel with
// the rules since.
func (i *isolator) troubledSince() time.Time {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.since
}

func (i *isolator) wanted() *isolated {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.want
}

// current says whether the hosts of what is wanted have been looked up.
func (i *isolator) current() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.looked != nil && i.looked == i.want
}

// run keeps the rules while something is to be isolated, until ctx ends. A
// panic in it withdraws the report, is the problem, and it starts again a
// little later.
func (i *isolator) run(ctx context.Context) {
	for ctx.Err() == nil {
		err := panics.Catch("the isolation", func() error {
			i.loop(ctx)
			return nil
		})
		if err == nil {
			return
		}
		i.broke(err)
		if !sleep(ctx, isolation.Check) {
			return
		}
	}
}

// broke notes a panic that ended a goroutine of the isolation: the report is
// withdrawn, and the panic is the problem until a pass succeeds.
func (i *isolator) broke(err error) {
	i.panics.Log(i.log, err)
	i.withdraw()
	problem := err.Error()
	i.mu.Lock()
	if i.problem == "" {
		i.since = time.Now()
	}
	i.ready, i.problem, i.impossible = "", problem, false
	i.mu.Unlock()
	i.wake()
}

func (i *isolator) loop(ctx context.Context) {
	for {
		for i.wanted() == nil {
			var again <-chan time.Time
			if i.clearTable() {
				again = time.After(lookupEvery)
			}
			select {
			case <-ctx.Done():
				return
			case <-i.changed:
			case <-again:
			}
		}
		i.keep(ctx)
		if ctx.Err() != nil {
			return
		}
	}
}

// keep runs a Keeper until nothing is to be isolated or ctx ends.
func (i *isolator) keep(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	// Also after a panic: no pass is under way once this returns.
	defer func() {
		cancel()
		wg.Wait()
		i.mu.Lock()
		i.ready, i.problem, i.impossible, i.looked = "", "", false, nil
		i.mu.Unlock()
		i.wake()
	}()
	k := isolation.NewKeeper(marking{i}, i.inputs)
	k.Watch, k.Every, k.Report, k.Fail = i.follow, i.every, i.reported, i.failed
	started := false
	for i.wanted() != nil && ctx.Err() == nil {
		// The hosts first, so that no rules are made without their addresses.
		i.lookUp(ctx)
		switch {
		case !i.current():
			// What is wanted changed meanwhile, and is looked up next.
		case started:
			k.Poke()
		default:
			started = true
			// A Keeper that panics fails, as a pass does; the lookups only
			// log it.
			wg.Go(func() { i.again(ctx, "the isolation keeper", k.Run, i.broke) })
			wg.Go(func() {
				i.again(ctx, "the lookups of the zones' hosts", func(ctx context.Context) error {
					i.lookups(ctx, k.Poke)
					return nil
				}, func(err error) { i.panics.Log(i.log, err) })
			})
		}
		select {
		case <-ctx.Done():
		case <-i.changed:
		}
	}
}

// again runs f until it returns, and again a little later each time it
// panics, after it has told failed.
func (i *isolator) again(ctx context.Context, what string, f func(context.Context) error, failed func(error)) {
	for ctx.Err() == nil {
		err := panics.Catch(what, func() error {
			_ = f(ctx)
			return nil
		})
		if err == nil {
			return
		}
		failed(err)
		if !sleep(ctx, isolation.Check) {
			return
		}
	}
}

// clearTable withdraws the report and deletes the table, if it may be in the
// kernel, once nothing is isolated any more. It says whether the deletion
// failed and is to be tried again; until it succeeds, its failure is the
// problem.
func (i *isolator) clearTable() (again bool) {
	i.mu.Lock()
	due := i.clear && i.want == nil
	i.mu.Unlock()
	if !due {
		return false
	}
	i.withdraw()
	var err error
	if i.marked() {
		if err = i.kernel.Remove(nil); err == nil {
			if err := os.Remove(i.marker); err != nil && !errors.Is(err, os.ErrNotExist) {
				i.log.Error("could not delete the isolation table's marker", "error", err)
			}
			i.log.Info("deleted the isolation table: nothing is isolated any more")
		}
	}
	i.mu.Lock()
	if i.want != nil { // wanted again meanwhile: the table is loaded anew
		i.mu.Unlock()
		return false
	}
	had := i.problem
	i.clear, i.problem, i.impossible = err != nil, "", false
	if err != nil {
		i.problem = "could not delete the isolation table: " + err.Error()
		if had == "" {
			i.since = time.Now()
		}
		if i.problem != i.said || time.Since(i.saidAt) >= isolationQuiet {
			i.log.Error("the isolation table that is no longer wanted stays", "error", err)
			i.said, i.saidAt = i.problem, time.Now()
		}
	} else {
		i.said = ""
	}
	news := had != i.problem
	i.mu.Unlock()
	if news {
		i.wake()
	}
	return err != nil
}

// marked says whether the table may be in the kernel.
func (i *isolator) marked() bool {
	_, err := os.Stat(i.marker)
	return !errors.Is(err, os.ErrNotExist)
}

// marking is the kernel as the Keeper has it: the marker is written before
// anything is loaded.
type marking struct{ i *isolator }

func (m marking) Load(r *isolation.Rules) error {
	if !m.i.marked() {
		if err := writeFile(m.i.stateDir, m.i.marker, []byte("inet "+isolation.Table+"\n"), 0o600); err != nil {
			return fmt.Errorf("could not note that the table is loaded: %w", err)
		}
	}
	return m.i.kernel.Load(r)
}

func (m marking) Has(r *isolation.Rules) (bool, error) { return m.i.kernel.Has(r) }

// lookups looks the zones' hosts up every lookupEvery, and pokes when their
// addresses change.
func (i *isolator) lookups(ctx context.Context, poke func()) {
	t := time.NewTicker(lookupEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if i.lookUp(ctx) {
				poke()
			}
		}
	}
}

// lookUp looks up the hosts of the zones that are wanted, and says whether
// any of their addresses, or what is wanted, changed. A name that cannot be
// looked up has none. If what is wanted changes meanwhile, it keeps nothing.
func (i *isolator) lookUp(ctx context.Context) bool {
	i.mu.Lock()
	want, gen := i.want, i.gen
	i.mu.Unlock()
	if want == nil {
		return false
	}
	found := map[string][]netip.Addr{}
	for _, r := range want.releases {
		for _, z := range r.rel.Isolation.Zones {
			for _, x := range z.Reach {
				if _, done := found[x.Host]; x.Host != "" && !done {
					found[x.Host] = i.look(ctx, x.Host)
				}
			}
		}
	}
	if ctx.Err() != nil {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.gen != gen {
		return false
	}
	changed := i.looked != want || len(found) != len(i.names)
	for host, addrs := range found {
		changed = changed || !slices.Equal(addrs, i.names[host])
	}
	i.names, i.looked = found, want
	return changed
}

// look looks a name up. If that panics, the name has no address, as when it
// cannot be looked up.
func (i *isolator) look(ctx context.Context, host string) (addrs []netip.Addr) {
	err := panics.Catch("looking up a zone's host", func() error {
		addrs = i.lookup(ctx, host)
		return nil
	})
	if err != nil {
		i.panics.Log(i.log, err)
		return nil
	}
	return addrs
}

// inputs is the Keeper's: the spec of the rules wanted now.
func (i *isolator) inputs(context.Context) (*isolation.Spec, error) {
	i.mu.Lock()
	want := i.looked
	names := i.names
	if want != nil {
		i.passKey = want.key
		if want.supersede && (i.want == nil || !i.want.supersede) {
			// Something else runs now, whose tables stay.
			w := *want
			w.supersede = false
			want = &w
		}
	}
	i.mu.Unlock()
	if want == nil {
		return nil, errors.New("there is nothing to isolate")
	}
	network, err := i.network()
	if err != nil {
		return nil, fmt.Errorf("reading the routes: %w", err)
	}
	return specOf(want, names, network, i.resolvers())
}

// specOf makes the Keeper's spec from the rendered releases. A zone on a
// bridge that an earlier release's zone has is left out; a zone whose name an
// earlier one has is renamed.
func specOf(want *isolated, names map[string][]netip.Addr, network isolation.Network, resolvers []netip.Addr) (*isolation.Spec, error) {
	spec := &isolation.Spec{Network: network, Resolvers: resolvers, OpenNets: want.openNets}
	if want.supersede && want.key != "" {
		spec.Supersede = want.releases[0].rel.Isolation.Supersedes
	}
	taken, bridges := map[string]bool{}, map[string]bool{}
	for _, r := range want.releases {
		iso := r.rel.Isolation
		for zi := range iso.Zones {
			z := &iso.Zones[zi]
			bridge := r.rel.Bridge(z)
			if bridge == "" {
				return nil, fmt.Errorf("zone %s: the release has no bridge network %s", z.Name, z.Network)
			}
			if bridges[bridge] {
				continue
			}
			bridges[bridge] = true
			name := uniqueZone(z.Name, taken)
			taken[name] = true
			zone := isolation.Zone{Name: name, Bridges: []string{bridge}}
			for _, x := range z.Reach {
				ports, err := isolation.ParsePorts(x.Ports)
				if err != nil {
					return nil, fmt.Errorf("zone %s: %w", z.Name, err)
				}
				r := isolation.Reach{Resolvers: x.Resolvers, Host: x.Host, Pool: x.Pool, Ports: ports}
				switch {
				case x.Host != "":
					r.Addrs = names[x.Host]
				case x.Nets != "":
					if r.Nets, err = release.ParseNets(x.Nets); err != nil {
						return nil, fmt.Errorf("zone %s: %w", z.Name, err)
					}
				}
				zone.Reach = append(zone.Reach, r)
			}
			spec.Zones = append(spec.Zones, zone)
		}
		if b := iso.Block; b != nil {
			nets, err := release.ParseNets(b.Nets)
			if err != nil {
				return nil, fmt.Errorf("block: %w", err)
			}
			ports, err := isolation.ParsePorts(b.Ports)
			if err != nil {
				return nil, fmt.Errorf("block: %w", err)
			}
			spec.BlockNets = append(spec.BlockNets, nets...)
			for _, p := range ports {
				if !slices.Contains(spec.BlockPorts, p) {
					spec.BlockPorts = append(spec.BlockPorts, p)
				}
			}
		}
	}
	return spec, nil
}

// uniqueZone is name, or if that is taken, name with a number added.
func uniqueZone(name string, taken map[string]bool) string {
	for n := 2; taken[name]; n++ {
		suffix := fmt.Sprintf("-%d", n)
		base := name
		if len(base)+len(suffix) > 63 {
			base = base[:63-len(suffix)]
		}
		if !taken[base+suffix] {
			return base + suffix
		}
	}
	return name
}

// reported is the Keeper's: the kernel has the rules.
func (i *isolator) reported(st isolation.Status) {
	// Nothing that could panic while i.mu is held, which would stop the
	// engine for good.
	gateways := make([]string, len(st.Rules.Gateways))
	for n, g := range st.Rules.Gateways {
		gateways[n] = g.String()
	}
	gateways6 := make([]string, len(st.Rules.Gateways6))
	for n, g := range st.Rules.Gateways6 {
		gateways6[n] = g.String()
	}
	i.mu.Lock()
	key := i.passKey
	became := i.ready != key || i.problem != ""
	i.ready, i.problem, i.impossible = key, "", false
	again := i.said != ""
	i.said = ""
	i.mu.Unlock()
	if again {
		i.log.Info("the isolation of the release's networks is in place again")
	}
	text := fmt.Sprintf("Time = %.2f\nBlockedNets = %q\nGateways = %q\nBlockedNets6 = %q\nGateways6 = %q\n",
		i.uptime().Seconds(), st.Rules.BlockedText(), strings.Join(gateways, ","),
		st.Rules.BlockedText6(), strings.Join(gateways6, ","))
	if err := writeFile(i.tmpDir, i.report, []byte(text), 0o644); err != nil {
		i.log.Error("could not write the isolation report", "error", err)
	}
	if st.Loaded {
		i.log.Info("loaded the isolation of the release's networks", "blocked", st.Rules.BlockedText(),
			"point_to_point", strings.Join(st.Rules.PointToPoint, ","), "left_out", strings.Join(st.Rules.Dropped, "; "))
	}
	if became {
		i.wake()
	}
}

// failed is the Keeper's: the kernel may not have the rules. A panic is
// logged with its stack.
func (i *isolator) failed(err error) {
	i.withdraw()
	i.panics.Log(i.log, err)
	problem, impossible := err.Error(), errors.Is(err, isolation.ErrUnsupported)
	i.mu.Lock()
	if i.want == nil { // on its way out
		i.mu.Unlock()
		return
	}
	news := i.ready != "" || i.problem != problem
	if i.problem == "" {
		i.since = time.Now()
	}
	i.ready, i.problem, i.impossible = "", problem, impossible
	say := i.problem != i.said || time.Since(i.saidAt) >= isolationQuiet
	if say {
		i.said, i.saidAt = i.problem, time.Now()
	}
	i.mu.Unlock()
	if say {
		i.log.Error("the isolation of the release's networks is not in place", "error", err)
	}
	if news {
		i.wake()
	}
}

func (i *isolator) withdraw() {
	if err := os.Remove(i.report); err != nil && !errors.Is(err, os.ErrNotExist) {
		i.log.Error("could not delete the isolation report", "error", err)
	}
}
