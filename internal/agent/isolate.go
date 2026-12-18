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
	"github.com/bbockelm/htc-fleet/release"
)

// How the isolation of a release is kept, as the guard of chtc-spark did it.
const (
	lookupEvery    = 10 * time.Second // between lookups of the zones' hosts
	lookupLimit    = 5 * time.Second  // for one lookup
	isolationQuiet = 5 * time.Minute  // between repeats of the same complaint
)

// isolator keeps the isolation of the release that runs, with an
// isolation.Keeper, while the release has isolation. The rules stay in the
// kernel when it stops.
//
// It writes the report run/host/isolation after each pass that leaves the
// kernel with the rules, and deletes it when a pass does not:
//
//	Time = <seconds since boot>
//	BlockedNets = "<what a zone never reaches, as isolation.Rules.BlockedText>"
//	Gateways = "<the host's gateways>"
type isolator struct {
	log    *slog.Logger
	kernel isolation.Kernel
	// follow subscribes to changes, as isolation.Follow.
	follow func(context.Context) (isolation.Changes, error)
	// network reads the host's routes; resolvers its name servers.
	network   func() (isolation.Network, error)
	resolvers func() []netip.Addr
	// lookup gives a name's IPv4 addresses, or none.
	lookup func(ctx context.Context, host string) []netip.Addr
	every  time.Duration        // between passes; isolation.Check if zero
	uptime func() time.Duration // for the report's Time, as /proc/uptime
	report string               // the report's path
	tmpDir string
	wake   func() // the engine, when ready changes

	changed chan struct{}

	mu      sync.Mutex
	want    *isolated
	names   map[string][]netip.Addr // the zones' hosts, as last looked up
	ready   string                  // key of the plan whose rules the kernel has
	problem string                  // why the kernel does not have them
	said    string
	saidAt  time.Time
	passKey string // of the plan of the pass under way
	poke    func()
}

// isolated is what is to be isolated.
type isolated struct {
	key      string // the plan's
	rel      *release.Release
	openNets []netip.Prefix
	// supersede: nothing of another release runs, so the tables it supersedes
	// go.
	supersede bool
}

func newIsolator(files *shared, log *slog.Logger, wake func()) *isolator {
	return &isolator{
		log: log, kernel: &isolation.NFTables{}, follow: isolation.Follow(0),
		network:   func() (isolation.Network, error) { return isolation.ReadNetwork(0) },
		resolvers: func() []netip.Addr { return isolation.ReadResolvers(isolation.ResolvConfs...) },
		lookup:    lookupIPv4,
		uptime:    sinceBoot,
		report:    filepath.Join(files.run, "host", "isolation"),
		tmpDir:    files.run,
		wake:      wake,
		changed:   make(chan struct{}, 1),
		names:     map[string][]netip.Addr{},
	}
}

// lookupIPv4 gives the IPv4 addresses of a name, sorted, or none if it cannot
// be looked up in time.
func lookupIPv4(ctx context.Context, host string) []netip.Addr {
	ctx, cancel := context.WithTimeout(ctx, lookupLimit)
	defer cancel()
	found, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil {
		return nil
	}
	out := make([]netip.Addr, 0, len(found))
	for _, a := range found {
		if a = a.Unmap(); a.Is4() {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return slices.Compact(out)
}

// set says what is to be isolated now; nil: nothing.
func (i *isolator) set(want *isolated) {
	i.mu.Lock()
	old := i.want
	i.want = want
	poke := i.poke
	i.mu.Unlock()
	same := old != nil && want != nil && old.key == want.key && old.supersede == want.supersede
	if same || old == nil && want == nil {
		return
	}
	notify(i.changed)
	if poke != nil {
		poke()
	}
}

// inEffect says whether the kernel has the rules of the plan, and if not, why.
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

// trouble is why the rules that are wanted are not in the kernel, if they are
// not.
func (i *isolator) trouble() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.want == nil {
		return ""
	}
	return i.problem
}

func (i *isolator) wanted() *isolated {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.want
}

// run keeps the rules while something is to be isolated, until ctx ends.
func (i *isolator) run(ctx context.Context) {
	for {
		for i.wanted() == nil {
			select {
			case <-ctx.Done():
				return
			case <-i.changed:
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
	defer cancel()
	k := isolation.NewKeeper(i.kernel, i.inputs)
	k.Watch, k.Every, k.Report, k.Fail = i.follow, i.every, i.reported, i.failed
	// The names first, so that the first rules have their addresses.
	i.lookUp(ctx)
	i.mu.Lock()
	i.poke = k.Poke
	i.mu.Unlock()
	var wg sync.WaitGroup
	wg.Go(func() { _ = k.Run(ctx) })
	wg.Go(func() { i.lookups(ctx, k.Poke) })
	for i.wanted() != nil && ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-i.changed:
			i.lookUp(ctx) // the hosts may be others now
			k.Poke()
		}
	}
	cancel()
	wg.Wait()
	i.mu.Lock()
	i.poke = nil
	i.ready, i.problem = "", ""
	i.mu.Unlock()
	i.withdraw()
	i.wake()
}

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
// any of their addresses changed. A name that cannot be looked up has none.
func (i *isolator) lookUp(ctx context.Context) bool {
	want := i.wanted()
	if want == nil {
		return false
	}
	found := map[string][]netip.Addr{}
	for _, z := range want.rel.Isolation.Zones {
		for _, x := range z.Reach {
			if _, done := found[x.Host]; x.Host != "" && !done {
				found[x.Host] = i.lookup(ctx, x.Host)
			}
		}
	}
	if ctx.Err() != nil {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	changed := len(found) != len(i.names)
	for host, addrs := range found {
		changed = changed || !slices.Equal(addrs, i.names[host])
	}
	i.names = found
	return changed
}

// inputs is the Keeper's: the spec of the rules wanted now.
func (i *isolator) inputs(context.Context) (*isolation.Spec, error) {
	i.mu.Lock()
	want := i.want
	names := i.names
	if want != nil {
		i.passKey = want.key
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

// specOf makes the Keeper's spec from a rendered release.
func specOf(want *isolated, names map[string][]netip.Addr, network isolation.Network, resolvers []netip.Addr) (*isolation.Spec, error) {
	iso := want.rel.Isolation
	spec := &isolation.Spec{Network: network, Resolvers: resolvers, OpenNets: want.openNets}
	if want.supersede {
		spec.Supersede = iso.Supersedes
	}
	for zi := range iso.Zones {
		z := &iso.Zones[zi]
		bridge := want.rel.Bridge(z)
		if bridge == "" {
			return nil, fmt.Errorf("zone %s: the release has no bridge network %s", z.Name, z.Network)
		}
		zone := isolation.Zone{Name: z.Name, Bridges: []string{bridge}}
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
		var err error
		if spec.BlockNets, err = release.ParseNets(b.Nets); err != nil {
			return nil, fmt.Errorf("block: %w", err)
		}
		if spec.BlockPorts, err = isolation.ParsePorts(b.Ports); err != nil {
			return nil, fmt.Errorf("block: %w", err)
		}
	}
	return spec, nil
}

// reported is the Keeper's: the kernel has the rules.
func (i *isolator) reported(st isolation.Status) {
	i.mu.Lock()
	key := i.passKey
	became := i.ready != key
	i.ready, i.problem = key, ""
	if i.said != "" {
		i.log.Info("the isolation of the release's networks is in place again")
		i.said = ""
	}
	gateways := make([]string, len(st.Rules.Gateways))
	for n, g := range st.Rules.Gateways {
		gateways[n] = g.String()
	}
	i.mu.Unlock()
	text := fmt.Sprintf("Time = %.2f\nBlockedNets = %q\nGateways = %q\n",
		i.uptime().Seconds(), st.Rules.BlockedText(), strings.Join(gateways, ","))
	if err := writeFile(i.tmpDir, i.report, []byte(text), 0o644); err != nil {
		i.log.Error("could not write the isolation report", "error", err)
	}
	if st.Loaded {
		i.log.Info("loaded the isolation of the release's networks", "blocked", st.Rules.BlockedText(),
			"left_out", strings.Join(st.Rules.Dropped, "; "))
	}
	if became {
		i.wake()
	}
}

// failed is the Keeper's: the kernel may not have the rules.
func (i *isolator) failed(err error) {
	i.withdraw()
	i.mu.Lock()
	if i.want == nil { // on its way out
		i.mu.Unlock()
		return
	}
	was := i.ready
	i.ready, i.problem = "", err.Error()
	if i.problem != i.said || time.Since(i.saidAt) >= isolationQuiet {
		i.log.Error("the isolation of the release's networks is not in place", "error", err)
		i.said, i.saidAt = i.problem, time.Now()
	}
	i.mu.Unlock()
	if was != "" {
		i.wake()
	}
}

func (i *isolator) withdraw() {
	if err := os.Remove(i.report); err != nil && !errors.Is(err, os.ErrNotExist) {
		i.log.Error("could not delete the isolation report", "error", err)
	}
}
