package isolation

import (
	"cmp"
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
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

// Baseline6 are the IPv6 ranges never reached from a zone: unique local,
// link-local, site-local and multicast, and the prefixes that embed IPv4
// addresses (IPv4-compatible, which holds unspecified and loopback, mapped,
// translated, NAT64, 6to4 and Teredo).
var Baseline6 = []netip.Prefix{
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("fec0::/10"),
	netip.MustParsePrefix("ff00::/8"),
	netip.MustParsePrefix("::ffff:0:0/96"),
	netip.MustParsePrefix("::ffff:0:0:0/96"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("2001::/32"),
}

// The chains and sets that every table has.
const (
	chainForward = "forward"
	chainInput   = "input"
	chainZone    = "from_zone"
	setBlocked   = "blocked"
	setBlocked6  = "blocked6"
	setGateways  = "gateways"
	setGateways6 = "gateways6"
)

// The ICMPv6 types of neighbour discovery that the input hook takes.
const (
	NDSolicit = 135
	NDAdvert  = 136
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

	// For the report: the zones' bridges, what is refused, the gateways
	// that traffic may leave through, IPv4 and IPv6, and the point-to-point
	// interfaces that routes lead through.
	Bridges      []string
	Blocked      []netip.Prefix
	Blocked6     []netip.Prefix
	Gateways     []netip.Addr
	Gateways4    []Gateway // Gateways with their interfaces, as the set holds them
	Gateways6    []Gateway
	PointToPoint []string
	// Dropped says which addresses of a Reach.Host were left out, and why.
	Dropped []string
}

// Set is a named set. An address set holds Elements: ranges if it is an
// interval set, single addresses (From == To) if not. A set of type IfIPv4
// or IfIPv6 holds Gateways.
type Set struct {
	Name     string
	Type     SetType
	Interval bool
	Elements []Range
	Gateways []Gateway
}

// SetType is what a set's elements are.
type SetType int

// The types of sets.
const (
	IPv4   SetType = iota // ipv4_addr
	IPv6                  // ipv6_addr
	IfIPv6                // ifname . ipv6_addr
	IfIPv4                // ifname . ipv4_addr
)

// Range is an inclusive range of addresses of one family.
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
	CtNot    CtState // ct state, none of these
	CtDNAT   bool    // ct status dnat
	FibType  AddrType
	// ND is an ICMPv6 type, NDSolicit or NDAdvert, with ip6 hoplimit 255.
	ND         uint8
	DAddr      string // ip daddr @set
	IfDAddr    string // oifname . ip daddr @set
	DAddr6     string // ip6 daddr @set
	IfDAddr6   string // oifname . ip6 daddr @set
	Port       Port   // tcp/udp dport, if Proto is set
	IfNexthop  string // oifname . rt ip nexthop @set
	IfNexthop6 string // oifname . rt ip6 nexthop @set
	Verdict    Verdict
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
	// RejectAdmin6 is "reject with icmpv6 admin-prohibited", for IPv6 only.
	RejectAdmin6
	// RejectPort is "reject": ICMP port unreachable.
	RejectPort
)

// Compile makes the rules of a spec. It fails on a spec that could not be
// loaded as it says, such as a malformed bridge name.
func Compile(spec *Spec) (*Rules, error) {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	block4, block6, err := splitNets(spec.BlockNets)
	if err != nil {
		bad("block: %w", err)
	}
	bridges := map[string]bool{}
	for _, z := range spec.Zones {
		for _, b := range z.Bridges {
			bridges[b] = true
		}
	}
	gateways4 := uniqueGateways4(offBridges(spec.Network.Gateways, bridges))
	gateways4 = slices.DeleteFunc(gateways4, func(g Gateway) bool { return g.Interface == "" || len(g.Interface) >= ifnamsiz })
	r := &Rules{Gateways: uniqueAddrs(addrsOf(gateways4)), Gateways4: gateways4,
		Gateways6:    uniqueGateways(offBridges(spec.Network.Gateways6, bridges)),
		PointToPoint: slices.Clone(spec.Network.PointToPoint)}
	refused4, refused6 := splitAddrs(spec.Network.Refused)
	r.Blocked = blocked(Baseline, block4, spec.Network, append(slices.Clone(r.Gateways), refused4...))
	r.Blocked6 = blocked(Baseline6, block6, spec.Network, append(addrsOf(uniqueGateways(offBridges(spec.Network.Gateways6, bridges))), refused6...))
	// A network that a route spreads over a tunnel and another way is
	// refused outright.
	multipath4, multipath6, err := splitNets(spec.Network.Multipath)
	if err != nil {
		bad("multipath: %w", err)
	}
	r.Sets = []Set{
		{Name: setBlocked, Interval: true, Elements: merge(slices.Concat(Baseline, block4, multipath4))},
		{Name: setBlocked6, Type: IPv6, Interval: true, Elements: merge(slices.Concat(Baseline6, block6, multipath6))},
		{Name: setGateways, Type: IfIPv4, Gateways: r.Gateways4},
		{Name: setGateways6, Type: IfIPv6, Gateways: r.Gateways6},
	}
	refused := append(slices.Clone(r.Blocked), r.Blocked6...)
	// The report names what routes lead to through the point-to-point
	// interfaces too, which the rules refuse; a zone's hosts may be there.
	r.Blocked = withTunnelled(r.Blocked, spec.Network.Tunnelled)
	r.Blocked6 = withTunnelled(r.Blocked6, spec.Network.Tunnelled)

	zone := Chain{Name: chainZone, Rules: []Rule{
		{CtState: CtEstablished | CtRelated, Verdict: Verdict{Kind: Accept}},
		// The host, and the ports it publishes for containers
		{FibType: AddrLocal, Verdict: Verdict{Kind: RejectAdmin}},
		{FibType: AddrBroadcast, Verdict: Verdict{Kind: RejectAdmin}},
		{FibType: AddrMulticast, Verdict: Verdict{Kind: RejectAdmin}},
		{CtDNAT: true, Verdict: Verdict{Kind: RejectAdmin}},
	}}
	var reaches []Chain
	names, seen := map[string]bool{}, map[string]string{}
	for i := range spec.Zones {
		z := &spec.Zones[i]
		if err := checkOnce(z); err != nil {
			errs = append(errs, err)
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
		chain, sets, dropped, err := compileReach(z, spec, refused)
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
		Rule{DAddr6: setBlocked6, Verdict: Verdict{Kind: RejectAdmin6}},
		// The gateways themselves, which the routes lead to directly
		Rule{IfDAddr: setGateways, Verdict: Verdict{Kind: RejectAdmin4}},
		Rule{IfDAddr6: setGateways6, Verdict: Verdict{Kind: RejectAdmin6}})
	for _, p := range spec.BlockPorts {
		if err := checkPort(p); err != nil {
			bad("block: %w", err)
		}
		zone.Rules = append(zone.Rules, Rule{Port: p, Verdict: Verdict{Kind: RejectPort}})
	}
	zone.Rules = append(zone.Rules,
		// Out through a gateway, or not at all
		Rule{IfNexthop: setGateways, Verdict: Verdict{Kind: Accept}},
		Rule{IfNexthop6: setGateways6, Verdict: Verdict{Kind: Accept}},
		Rule{Verdict: Verdict{Kind: RejectAdmin}})

	forward := Chain{Name: chainForward, Hook: "forward"}
	input := Chain{Name: chainInput, Hook: "input"}
	for _, b := range r.Bridges {
		forward.Rules = append(forward.Rules, Rule{IIf: b, Verdict: Verdict{Kind: Jump, Chain: chainZone}})
		input.Rules = append(input.Rules, Rule{IIf: b, CtState: CtEstablished | CtRelated, Verdict: Verdict{Kind: Accept}})
	}
	// Neighbour discovery from the bridges
	for _, b := range r.Bridges {
		input.Rules = append(input.Rules,
			Rule{IIf: b, ND: NDSolicit, Verdict: Verdict{Kind: Accept}},
			Rule{IIf: b, ND: NDAdvert, Verdict: Verdict{Kind: Accept}})
	}
	for _, b := range r.Bridges {
		forward.Rules = append(forward.Rules, Rule{OIf: b, CtNot: CtEstablished | CtRelated, Verdict: Verdict{Kind: Drop}})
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

// compileReach makes a zone's chain of exceptions and the sets it uses: for
// each exception, a set of its IPv4 addresses or networks, named
// reach_ZONE_N, and one of its IPv6 ones, reach6_ZONE_N, each with its rules
// if it is not empty.
func compileReach(z *Zone, spec *Spec, refused []netip.Prefix) (chain Chain, sets []Set, dropped []string, err error) {
	chain.Name = "reach_" + z.Name
	for j, x := range z.Reach {
		if err := checkReach(&x); err != nil {
			return chain, nil, nil, fmt.Errorf("reach %d: %w", j+1, err)
		}
		set4 := Set{Name: fmt.Sprintf("%s_%d", chain.Name, j+1)}
		set6 := Set{Name: fmt.Sprintf("reach6_%s_%d", z.Name, j+1), Type: IPv6}
		ports := x.Ports
		switch {
		case x.Resolvers:
			if len(ports) > 0 {
				return chain, nil, nil, fmt.Errorf("reach %d: resolvers takes no ports", j+1)
			}
			var addrs []netip.Addr
			for _, a := range spec.Resolvers {
				if a.Is4() && !a.IsLoopback() || resolver6(a) {
					addrs = append(addrs, a)
				}
			}
			set4.Elements = points(uniqueAddrs(addrs))
			set6.Elements = points(uniqueAddrs6(addrs))
			// Docker sends the containers' lookups to the host's resolvers,
			// which may be on a local network.
			ports = []Port{{Proto: "tcp", Number: 53}, {Proto: "udp", Number: 53}}
		case x.Nets != nil:
			nets4, nets6, err := splitNets(x.Nets)
			if err != nil {
				return chain, nil, nil, fmt.Errorf("reach %d: %w", j+1, err)
			}
			set4.Interval, set6.Interval = true, true
			set4.Elements, set6.Elements = merge(nets4), merge(nets6)
		default:
			var addrs []netip.Addr
			for _, a := range x.Addrs {
				a = a.Unmap().WithZone("")
				switch {
				case !a.IsValid():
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
			set4.Elements = points(uniqueAddrs(addrs))
			set6.Elements = points(uniqueAddrs6(addrs))
		}
		for _, set := range []Set{set4, set6} {
			if len(set.Elements) == 0 {
				continue // it opens nothing
			}
			sets = append(sets, set)
			match := Rule{DAddr: set.Name}
			if set.Type == IPv6 {
				match = Rule{DAddr6: set.Name}
			}
			if len(ports) == 0 {
				match.Verdict = Verdict{Kind: Accept}
				chain.Rules = append(chain.Rules, match)
			}
			for _, p := range ports {
				match.Port, match.Verdict = p, Verdict{Kind: Accept}
				chain.Rules = append(chain.Rules, match)
			}
		}
	}
	return chain, sets, dropped, nil
}

// checkOnce checks that at most one exception of a zone is the pool.
func checkOnce(z *Zone) error {
	pools := 0
	for _, x := range z.Reach {
		if x.Pool {
			pools++
		}
	}
	if pools > 1 {
		return fmt.Errorf("zone %s: %d exceptions are the pool; at most one may be", z.Name, pools)
	}
	return nil
}

// checkReach checks an exception's kind and ports.
func checkReach(x *Reach) error {
	kinds := 0
	for _, set := range []bool{x.Resolvers, x.Host != "" || x.Addrs != nil, x.Nets != nil} {
		if set {
			kinds++
		}
	}
	if kinds != 1 {
		return errors.New("needs exactly one of resolvers, host and nets")
	}
	if x.Pool && (x.Resolvers || x.Nets != nil || !slices.Equal(x.Ports, []Port{PoolPort})) {
		return fmt.Errorf("the pool is a host on %s only", PoolPort)
	}
	for _, p := range x.Ports {
		if err := checkPort(p); err != nil {
			return err
		}
	}
	return nil
}

// resolver6 is whether an address is an IPv6 resolver that a container's
// lookups may go to: not loopback, link-local or IPv4-mapped.
func resolver6(a netip.Addr) bool {
	return a.Is6() && !a.Is4In6() && a.Zone() == "" && !a.IsLoopback() && !a.IsLinkLocalUnicast()
}

func checkPort(p Port) error {
	if p.Number == 0 || p.Proto != "tcp" && p.Proto != "udp" {
		return fmt.Errorf("port %q is not N/tcp or N/udp with N from 1 to 65535", p.String())
	}
	return nil
}

// splitNets checks that every prefix is valid, clears the bits beyond each
// one's length, and gives the IPv4 and the IPv6 ones apart. An IPv4-mapped
// IPv6 prefix stays IPv6.
func splitNets(in []netip.Prefix) (v4, v6 []netip.Prefix, err error) {
	for _, p := range in {
		switch {
		case !p.IsValid():
			return nil, nil, fmt.Errorf("%s is not an IPv4 or IPv6 network", p)
		case p.Addr().Is4():
			v4 = append(v4, p.Masked())
		default:
			v6 = append(v6, p.Masked())
		}
	}
	return v4, v6, nil
}

// splitAddrs splits addresses into IPv4 and IPv6.
func splitAddrs(in []netip.Addr) (v4, v6 []netip.Addr) {
	for _, a := range in {
		if a.Is4() {
			v4 = append(v4, a)
		} else if a.IsValid() {
			v6 = append(v6, a)
		}
	}
	return v4, v6
}

// blocked is what the report names as refused in one family: the fixed
// ranges, the release's, the networks the host is on and its gateways.
// Exceptions are not taken out.
func blocked(fixed, block []netip.Prefix, n Network, gateways []netip.Addr) []netip.Prefix {
	is4 := fixed[0].Addr().Is4()
	all := append(slices.Clone(fixed), block...)
	for _, p := range n.OnLink {
		if p.Addr().Is4() == is4 {
			all = append(all, p.Masked())
		}
	}
	for _, g := range gateways {
		all = append(all, netip.PrefixFrom(g, g.BitLen()))
	}
	slices.SortFunc(all, comparePrefix)
	return slices.Compact(all)
}

// withTunnelled adds the networks of one family that routes lead to through
// point-to-point interfaces to a sorted list.
func withTunnelled(list, tunnelled []netip.Prefix) []netip.Prefix {
	out := slices.Clone(list)
	for _, p := range tunnelled {
		if len(list) > 0 && p.Addr().Is4() == list[0].Addr().Is4() {
			out = append(out, p.Masked())
		}
	}
	slices.SortFunc(out, comparePrefix)
	return slices.Compact(out)
}

func comparePrefix(a, b netip.Prefix) int {
	return cmp.Or(a.Addr().Compare(b.Addr()), cmp.Compare(a.Bits(), b.Bits()))
}

// BlockedText is the report's list of IPv4 networks: prefixes, sorted,
// joined with commas.
func (r *Rules) BlockedText() string { return prefixText(r.Blocked) }

// BlockedText6 is the report's list of IPv6 networks, as BlockedText.
func (r *Rules) BlockedText6() string { return prefixText(r.Blocked6) }

func prefixText(nets []netip.Prefix) string {
	out := make([]string, len(nets))
	for i, p := range nets {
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

// uniqueAddrs6 keeps the IPv6 addresses other than IPv4-mapped ones, without
// their zones, sorted, once each.
func uniqueAddrs6(in []netip.Addr) []netip.Addr {
	var out []netip.Addr
	for _, a := range in {
		if a.Is6() && !a.Is4In6() {
			out = append(out, a.WithZone(""))
		}
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return slices.Compact(out)
}

// offBridges leaves out the gateways reached through the bridges and the
// IPv4 gateways with the address of one, through any interface.
func offBridges(gateways []Gateway, bridges map[string]bool) []Gateway {
	on := map[netip.Addr]bool{}
	for _, g := range gateways {
		if a := g.Addr.Unmap(); bridges[g.Interface] && a.Is4() {
			on[a] = true
		}
	}
	return slices.DeleteFunc(slices.Clone(gateways), func(g Gateway) bool {
		return bridges[g.Interface] || on[g.Addr.Unmap()]
	})
}

func addrsOf(gateways []Gateway) []netip.Addr {
	out := make([]netip.Addr, len(gateways))
	for i, g := range gateways {
		out[i] = g.Addr
	}
	return out
}

// uniqueGateways4 keeps the IPv4 gateways, sorted by address and interface,
// once each.
func uniqueGateways4(in []Gateway) []Gateway {
	var out []Gateway
	for _, g := range in {
		if a := g.Addr.Unmap(); a.Is4() {
			out = append(out, Gateway{Interface: g.Interface, Addr: a})
		}
	}
	slices.SortFunc(out, compareGateway)
	return slices.Compact(out)
}

func compareGateway(a, b Gateway) int {
	return cmp.Or(a.Addr.Compare(b.Addr), cmp.Compare(a.Interface, b.Interface))
}

// uniqueGateways keeps the IPv6 gateways, other than IPv4-mapped ones, whose
// interface is named, sorted by address and interface, once each. A gateway
// left out refuses what would go through it.
func uniqueGateways(in []Gateway) []Gateway {
	var out []Gateway
	for _, g := range in {
		if g.Addr.Is6() && !g.Addr.Is4In6() && g.Interface != "" && len(g.Interface) < ifnamsiz {
			out = append(out, Gateway{Interface: g.Interface, Addr: g.Addr.WithZone("")})
		}
	}
	slices.SortFunc(out, compareGateway)
	return slices.Compact(out)
}

// ifnamsiz is IFNAMSIZ: an interface's name is shorter.
const ifnamsiz = 16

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
	b := p.Masked().Addr().AsSlice()
	for i := p.Bits(); i < len(b)*8; i++ {
		b[i/8] |= 0x80 >> (i % 8)
	}
	a, _ := netip.AddrFromSlice(b)
	return a
}
