package isolation

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

// Table is the name of the table, in family inet.
const Table = "htc_zygote"

// Priority is that of the hooks, before Docker's filter chains at 0.
const Priority = -10

// Baseline are the ranges never reached from a zone, whatever the routes say.
var Baseline = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("224.0.0.0/4"),
}

// The chains and sets that every table has.
const (
	chainForward = "forward"
	chainInput   = "input"
	chainZone    = "from_zone"
	setBlocked   = "blocked"
	setGateways  = "gateways"
)

var (
	zoneRE   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	bridgeRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)
	tableRE  = regexp.MustCompile(`^inet [A-Za-z0-9_]{1,64}$`)
)

// Rules are a compiled table.
type Rules struct {
	Sets   []Set
	Chains []Chain
	// Supersede are tables, "inet NAME", that a load deletes.
	Supersede []string

	// For the report: the zones' bridges, what is refused, and the gateways.
	Bridges  []string
	Blocked  []netip.Prefix
	Gateways []netip.Addr
	// Dropped says which addresses of a Reach.Host were left out, and why.
	Dropped []string
}

// Set is a named set of IPv4 addresses. An interval set holds ranges; any
// other holds single addresses (From == To).
type Set struct {
	Name     string
	Interval bool
	Elements []Range
}

// Range is an inclusive range of IPv4 addresses.
type Range struct{ From, To netip.Addr }

// Chain is a chain of rules. A base chain has a hook, "forward" or "input",
// of type filter at Priority with policy accept.
type Chain struct {
	Name  string
	Hook  string
	Rules []Rule
}

// Rule matches what all of its non-zero fields say, in the order of the
// fields, and then does Verdict.
type Rule struct {
	IIf, OIf string  // meta iifname / oifname
	CtState  CtState // ct state, any of these
	CtDNAT   bool    // ct status dnat
	FibType  AddrType
	IPv6     bool   // meta nfproto ipv6
	DAddr    string // ip daddr @set
	Port     Port   // tcp/udp dport, if Proto is set
	Nexthop  string // rt ip nexthop @set
	Verdict  Verdict
}

// CtState are conntrack's state bits.
type CtState uint32

// The states the rules use.
const (
	CtEstablished CtState = 2
	CtRelated     CtState = 4
	CtNew         CtState = 8
)

// AddrType is a route type, as fib daddr type gives it.
type AddrType uint32

// The address types the rules refuse.
const (
	AddrLocal     AddrType = 2
	AddrBroadcast AddrType = 3
	AddrMulticast AddrType = 5
)

// Verdict is what a rule does.
type Verdict struct {
	Kind  VerdictKind
	Chain string // for Jump
}

// VerdictKind is a kind of verdict.
type VerdictKind int

// The verdicts the rules use.
const (
	Accept VerdictKind = iota + 1
	Drop
	Jump
	// RejectAdmin is "reject with icmpx admin-prohibited".
	RejectAdmin
	// RejectAdmin4 is "reject with icmp admin-prohibited", for IPv4 only.
	RejectAdmin4
	// RejectPort is "reject": ICMP port unreachable.
	RejectPort
)

// Compile makes the rules of a spec. It fails on a spec that could not be
// loaded as it says, such as a malformed bridge name.
func Compile(spec *Spec) (*Rules, error) {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	blockNets, err := ipv4Nets(spec.BlockNets)
	if err != nil {
		bad("block: %w", err)
	}
	r := &Rules{Gateways: uniqueAddrs(spec.Network.Gateways)}
	r.Blocked = blocked(blockNets, spec.Network, r.Gateways)
	r.Sets = []Set{
		{Name: setBlocked, Interval: true, Elements: merge(append(slices.Clone(Baseline), blockNets...))},
		{Name: setGateways, Elements: points(r.Gateways)},
	}

	zone := Chain{Name: chainZone, Rules: []Rule{
		{CtState: CtEstablished | CtRelated, Verdict: Verdict{Kind: Accept}},
		// The host, and the ports it publishes for containers
		{FibType: AddrLocal, Verdict: Verdict{Kind: RejectAdmin}},
		{FibType: AddrBroadcast, Verdict: Verdict{Kind: RejectAdmin}},
		{FibType: AddrMulticast, Verdict: Verdict{Kind: RejectAdmin}},
		{CtDNAT: true, Verdict: Verdict{Kind: RejectAdmin}},
		{IPv6: true, Verdict: Verdict{Kind: Drop}},
	}}
	var reaches []Chain
	names, seen := map[string]bool{}, map[string]string{}
	for i := range spec.Zones {
		z := &spec.Zones[i]
		pools := 0
		for _, x := range z.Reach {
			if x.Pool {
				pools++
			}
		}
		if pools > 1 {
			bad("zone %s: %d exceptions are the pool; at most one may be", z.Name, pools)
		}
		if !zoneRE.MatchString(z.Name) || names[z.Name] {
			bad("zone name %q is malformed or repeated", z.Name)
			continue
		}
		names[z.Name] = true
		var bridges []string
		for _, b := range z.Bridges {
			switch {
			case !bridgeRE.MatchString(b):
				bad("zone %s: %q is not an interface name", z.Name, b)
			case seen[b] != "":
				bad("zone %s: bridge %s is in zone %s too", z.Name, b, seen[b])
			default:
				seen[b] = z.Name
				bridges = append(bridges, b)
			}
		}
		chain, sets, dropped, err := compileReach(z, spec, r.Blocked)
		if err != nil {
			bad("zone %s: %w", z.Name, err)
			continue
		}
		r.Dropped = append(r.Dropped, dropped...)
		r.Bridges = append(r.Bridges, bridges...)
		if len(chain.Rules) == 0 {
			continue
		}
		r.Sets = append(r.Sets, sets...)
		reaches = append(reaches, chain)
		for _, b := range bridges {
			zone.Rules = append(zone.Rules, Rule{IIf: b, Verdict: Verdict{Kind: Jump, Chain: chain.Name}})
		}
	}
	zone.Rules = append(zone.Rules,
		Rule{DAddr: setBlocked, Verdict: Verdict{Kind: RejectAdmin4}},
		Rule{DAddr: setGateways, Verdict: Verdict{Kind: RejectAdmin4}})
	for _, p := range spec.BlockPorts {
		if err := checkPort(p); err != nil {
			bad("block: %w", err)
		}
		zone.Rules = append(zone.Rules, Rule{Port: p, Verdict: Verdict{Kind: RejectPort}})
	}
	zone.Rules = append(zone.Rules,
		// Out through a gateway, or not at all
		Rule{Nexthop: setGateways, Verdict: Verdict{Kind: Accept}},
		Rule{Verdict: Verdict{Kind: RejectAdmin}})

	forward := Chain{Name: chainForward, Hook: "forward"}
	input := Chain{Name: chainInput, Hook: "input"}
	for _, b := range r.Bridges {
		forward.Rules = append(forward.Rules, Rule{IIf: b, Verdict: Verdict{Kind: Jump, Chain: chainZone}})
		input.Rules = append(input.Rules, Rule{IIf: b, CtState: CtEstablished | CtRelated, Verdict: Verdict{Kind: Accept}})
	}
	for _, b := range r.Bridges {
		forward.Rules = append(forward.Rules, Rule{OIf: b, CtState: CtNew, Verdict: Verdict{Kind: Drop}})
		input.Rules = append(input.Rules, Rule{IIf: b, Verdict: Verdict{Kind: RejectPort}})
	}
	r.Chains = append(append([]Chain{zone}, reaches...), forward, input)

	for _, t := range spec.Supersede {
		switch {
		case !tableRE.MatchString(t):
			bad("supersede %q: not \"inet NAME\"", t)
		case t == "inet "+Table:
			bad("supersede %q: that is this table", t)
		case !slices.Contains(r.Supersede, t):
			r.Supersede = append(r.Supersede, t)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return r, nil
}

// compileReach makes a zone's chain of exceptions and the sets it uses.
func compileReach(z *Zone, spec *Spec, refused []netip.Prefix) (chain Chain, sets []Set, dropped []string, err error) {
	chain.Name = "reach_" + z.Name
	for j, x := range z.Reach {
		kinds := 0
		for _, set := range []bool{x.Resolvers, x.Host != "" || x.Addrs != nil, x.Nets != nil} {
			if set {
				kinds++
			}
		}
		if kinds != 1 {
			return chain, nil, nil, fmt.Errorf("reach %d: needs exactly one of resolvers, host and nets", j+1)
		}
		if x.Pool && (x.Resolvers || x.Nets != nil || !slices.Equal(x.Ports, []Port{PoolPort})) {
			return chain, nil, nil, fmt.Errorf("reach %d: the pool is a host on %s only", j+1, PoolPort)
		}
		for _, p := range x.Ports {
			if err := checkPort(p); err != nil {
				return chain, nil, nil, fmt.Errorf("reach %d: %w", j+1, err)
			}
		}
		set := Set{Name: fmt.Sprintf("%s_%d", chain.Name, j+1)}
		ports := x.Ports
		switch {
		case x.Resolvers:
			if len(ports) > 0 {
				return chain, nil, nil, fmt.Errorf("reach %d: resolvers takes no ports", j+1)
			}
			var addrs []netip.Addr
			for _, a := range spec.Resolvers {
				if a.Is4() && !a.IsLoopback() {
					addrs = append(addrs, a)
				}
			}
			set.Elements = points(uniqueAddrs(addrs))
			// Docker sends the containers' lookups to the host's resolvers,
			// which may be on a local network.
			ports = []Port{{Proto: "tcp", Number: 53}, {Proto: "udp", Number: 53}}
		case x.Nets != nil:
			nets, err := ipv4Nets(x.Nets)
			if err != nil {
				return chain, nil, nil, fmt.Errorf("reach %d: %w", j+1, err)
			}
			set.Interval = true
			set.Elements = merge(nets)
		default:
			var addrs []netip.Addr
			for _, a := range x.Addrs {
				a = a.Unmap()
				switch {
				case !a.Is4():
				case x.Pool:
					// The guard's pool rule: the pool may be on a network
					// the host is on.
					addrs = append(addrs, a)
				case inAny(a, refused) && !inAny(a, spec.OpenNets):
					dropped = append(dropped, fmt.Sprintf("zone %s: %s is %s, which is refused and not open", z.Name, x.Host, a))
				default:
					addrs = append(addrs, a)
				}
			}
			set.Elements = points(uniqueAddrs(addrs))
		}
		if len(set.Elements) == 0 {
			continue // it opens nothing
		}
		sets = append(sets, set)
		if len(ports) == 0 {
			chain.Rules = append(chain.Rules, Rule{DAddr: set.Name, Verdict: Verdict{Kind: Accept}})
		}
		for _, p := range ports {
			chain.Rules = append(chain.Rules, Rule{DAddr: set.Name, Port: p, Verdict: Verdict{Kind: Accept}})
		}
	}
	return chain, sets, dropped, nil
}

func checkPort(p Port) error {
	if p.Number == 0 || p.Proto != "tcp" && p.Proto != "udp" {
		return fmt.Errorf("port %q is not N/tcp or N/udp with N from 1 to 65535", p.String())
	}
	return nil
}

// ipv4Nets checks that every prefix is IPv4, and clears the bits beyond each
// one's length.
func ipv4Nets(in []netip.Prefix) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(in))
	for _, p := range in {
		if !p.IsValid() || !p.Addr().Is4() {
			return nil, fmt.Errorf("%s is not an IPv4 network", p)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// blocked is what the report names as refused: the fixed ranges, the
// release's, the networks the host is on and its gateways. Exceptions are not
// taken out.
func blocked(block []netip.Prefix, n Network, gateways []netip.Addr) []netip.Prefix {
	all := append(slices.Clone(Baseline), block...)
	for _, p := range n.OnLink {
		if p.Addr().Is4() {
			all = append(all, p.Masked())
		}
	}
	for _, g := range gateways {
		all = append(all, netip.PrefixFrom(g, 32))
	}
	slices.SortFunc(all, comparePrefix)
	return slices.Compact(all)
}

func comparePrefix(a, b netip.Prefix) int {
	return cmp.Or(a.Addr().Compare(b.Addr()), cmp.Compare(a.Bits(), b.Bits()))
}

// BlockedText is the report's list: prefixes, sorted, joined with commas.
func (r *Rules) BlockedText() string {
	out := make([]string, len(r.Blocked))
	for i, p := range r.Blocked {
		out[i] = p.String()
	}
	return strings.Join(out, ",")
}

func inAny(a netip.Addr, nets []netip.Prefix) bool {
	return slices.ContainsFunc(nets, func(p netip.Prefix) bool { return p.Contains(a) })
}

// uniqueAddrs keeps the IPv4 addresses, sorted, once each.
func uniqueAddrs(in []netip.Addr) []netip.Addr {
	var out []netip.Addr
	for _, a := range in {
		if a = a.Unmap(); a.Is4() {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return slices.Compact(out)
}

func points(addrs []netip.Addr) []Range {
	out := make([]Range, len(addrs))
	for i, a := range addrs {
		out[i] = Range{a, a}
	}
	return out
}

// merge turns prefixes into sorted ranges that neither overlap nor touch, as
// the kernel wants an interval set's elements.
func merge(nets []netip.Prefix) []Range {
	ranges := make([]Range, 0, len(nets))
	for _, p := range nets {
		ranges = append(ranges, Range{p.Masked().Addr(), last(p)})
	}
	slices.SortFunc(ranges, func(a, b Range) int { return a.From.Compare(b.From) })
	var out []Range
	for _, x := range ranges {
		if n := len(out); n > 0 {
			end := out[n-1].To
			if next := end.Next(); !next.IsValid() || x.From.Compare(next) <= 0 {
				if x.To.Compare(end) > 0 {
					out[n-1].To = x.To
				}
				continue
			}
		}
		out = append(out, x)
	}
	return out
}

// last is the last address of a prefix.
func last(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr().As4()
	host := uint32(1)<<(32-p.Bits()) - 1 // all ones for /0
	binary.BigEndian.PutUint32(a[:], binary.BigEndian.Uint32(a[:])|host)
	return netip.AddrFrom4(a)
}
