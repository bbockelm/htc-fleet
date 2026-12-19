package isolation

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mdlayher/netlink"
)

// The fuzz tests run their seeds with go test; go test -fuzz=FuzzX searches.

// routeSeeds are the messages of TestNetworkOf, and some broken ones.
func routeSeeds(t testing.TB) [][]byte {
	const universe = 0
	return [][]byte{
		routeMsg(t, afInet, 0, universe, rtnUnicast, []netlink.Attribute{
			{Type: rtaGateway, Data: ipBytes("203.0.113.254")}, {Type: rtaOif, Data: oif(2)}}),
		routeMsg(t, afInet, 24, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("172.30.0.9")}}),
		routeMsg(t, afInet, 16, universe, rtnUnicast, []netlink.Attribute{
			{Type: rtaDst, Data: ipBytes("10.9.0.0")},
			{Type: rtaMultpath, Data: multipath(t, "203.0.113.2", "203.0.113.3")},
		}),
		routeMsg(t, afInet, 0, scopeLink, rtnUnicast, nil),
		routeMsg(t, afInet6, 48, universe, rtnUnicast, []netlink.Attribute{
			{Type: rtaDst, Data: ipBytes("2001:db8:5::")},
			{Type: rtaMultpath, Data: multipath(t, "fe80::2", "fe80::3")},
		}),
		routeMsg(t, afInet6, 64, universe, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("fe80::")}, {Type: rtaOif, Data: oif(2)}}),
		// A prefix longer than the address, and an address of the other family
		routeMsg(t, afInet, 40, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("10.0.0.0")}}),
		routeMsg(t, afInet6, 0, universe, rtnUnicast, []netlink.Attribute{{Type: rtaGateway, Data: ipBytes("192.0.2.1")}}),
		// Through a tunnel: alone, and spread over it and another way
		routeMsg(t, afInet, 8, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("10.0.0.0")}, {Type: rtaOif, Data: oif(4)}}),
		routeMsg(t, afInet, 0, universe, rtnUnicast, []netlink.Attribute{
			{Type: rtaGateway, Data: ipBytes("10.8.0.1")}, {Type: rtaOif, Data: oif(4)}}),
		{afInet},
		{afInet6, 0, 0, 0, 254, 0, 0, 1, 0, 0, 0, 0, 3, 0},
	}
}

// FuzzParseRoute: whatever the kernel sends, parseRoute neither panics nor
// gives a route whose addresses are of another family, and networkOf keeps
// the families apart.
func FuzzParseRoute(f *testing.F) {
	for _, b := range routeSeeds(f) {
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		r, ok, err := parseRoute(b)
		if !ok || err != nil {
			return
		}
		if !r.dst.IsValid() || r.dst != r.dst.Masked() {
			t.Fatalf("destination %v is not a masked prefix", r.dst)
		}
		v4 := r.dst.Addr().Is4()
		if v4 != (b[0] == afInet) {
			t.Fatalf("a route of family %d has destination %v", b[0], r.dst)
		}
		if len(r.hops) == 0 {
			t.Fatalf("the route to %v goes no way", r.dst)
		}
		for _, h := range r.hops {
			if h.addr.IsValid() && h.addr.Is4() != v4 {
				t.Fatalf("route to %v has gateway %v", r.dst, h.addr)
			}
		}
		links := map[int32]link{1: {"lo", iffLoopback}, 2: {"lan0", 0}, 3: {"eth1", 0}, 4: {"tun0", iffPtP}}
		n := networkOf([]route{r}, links, []farEnd{{4, addr("10.8.0.1")}, {4, addr("fe80::8")}})
		checkNetwork(t, n)
	})
}

func checkNetwork(t *testing.T, n Network) {
	t.Helper()
	for _, g := range n.Gateways {
		if !g.Addr.Is4() || g.Interface != "lan0" && g.Interface != "eth1" && g.Interface != "lo" {
			t.Fatalf("IPv4 gateway %v on %q", g.Addr, g.Interface)
		}
		if slices.Contains(n.Refused, g.Addr) {
			t.Fatalf("gateway %v is refused too", g.Addr)
		}
	}
	for _, g := range n.Gateways6 {
		if !g.Addr.Is6() || g.Interface != "lan0" && g.Interface != "eth1" && g.Interface != "lo" {
			t.Fatalf("IPv6 gateway %v on %q", g.Addr, g.Interface)
		}
	}
	for _, list := range [][]netip.Prefix{n.OnLink, n.Tunnelled, n.Multipath} {
		if !slices.IsSortedFunc(list, comparePrefix) {
			t.Fatalf("%v is not sorted", list)
		}
		for _, p := range list {
			if !p.IsValid() {
				t.Fatalf("%v has %v", list, p)
			}
		}
	}
	for _, p := range n.OnLink {
		if p.Bits() == 0 || slices.Contains(n.Tunnelled, p) {
			t.Fatalf("OnLink has %v, tunnelled are %v", p, n.Tunnelled)
		}
	}
	for _, p := range n.Multipath {
		if !slices.Contains(n.Tunnelled, p) {
			t.Fatalf("%v is in Multipath alone", p)
		}
	}
}

// FuzzNexthops: RTA_MULTIPATH of any shape gives gateways of its family, and
// no more hops than it has room for.
func FuzzNexthops(f *testing.F) {
	f.Add(multipath(f, "203.0.113.2", "203.0.113.3"), false)
	f.Add(multipath(f, "fe80::2", "fe80::3"), true)
	f.Add(multipath(f, "203.0.113.2", "fe80::3"), false)
	f.Add([]byte{8, 0, 0, 0, 2, 0, 0, 0}, false)
	f.Add([]byte{0xff, 0xff, 0, 0, 2, 0, 0, 0}, true)
	f.Fuzz(func(t *testing.T, b []byte, v6 bool) {
		zero := netip.IPv4Unspecified()
		if v6 {
			zero = netip.IPv6Unspecified()
		}
		hops := nexthops(b, zero)
		if len(hops) > len(b)/rtnhLen {
			t.Fatalf("%d hops in %d bytes", len(hops), len(b))
		}
		for _, h := range hops {
			if h.addr.IsValid() && h.addr.BitLen() != zero.BitLen() {
				t.Fatalf("gateway %v of the wrong family", h.addr)
			}
		}
	})
}

// FuzzParseLink: parseLink neither panics nor gives a name with a NUL.
func FuzzParseLink(f *testing.F) {
	a, err := netlink.MarshalAttributes([]netlink.Attribute{{Type: 1, Data: []byte{1, 2, 3, 4, 5, 6}}, {Type: iflaIfname, Data: []byte("lan0\x00")}})
	if err != nil {
		f.Fatal(err)
	}
	msg := binary.NativeEndian.AppendUint32([]byte{0, 0, 1, 0}, 7)
	msg = append(msg, make([]byte, 8)...)
	f.Add(append(msg, a...))
	f.Add(msg)
	f.Add(msg[:8])
	f.Add(append(slices.Clone(msg), 8, 0, iflaIfname, 0, 'a', 0, 'b', 0))
	f.Fuzz(func(t *testing.T, b []byte) {
		_, l, err := parseLink(b)
		if err == nil && strings.ContainsRune(l.name, 0) {
			t.Fatalf("name %q", l.name)
		}
	})
}

// FuzzParseAddr: parseAddr does not panic, and a far end is an address of the
// message's family.
func FuzzParseAddr(f *testing.F) {
	msg := func(family uint8, attrs ...netlink.Attribute) []byte {
		a, err := netlink.MarshalAttributes(attrs)
		if err != nil {
			f.Fatal(err)
		}
		return append(binary.NativeEndian.AppendUint32([]byte{family, 32, 0, 0}, 4), a...)
	}
	f.Add(msg(afInet, netlink.Attribute{Type: ifaAddress, Data: ipBytes("10.8.0.1")}, netlink.Attribute{Type: ifaLocal, Data: ipBytes("10.8.0.2")}))
	f.Add(msg(afInet6, netlink.Attribute{Type: ifaAddress, Data: ipBytes("fe80::1")}, netlink.Attribute{Type: ifaLocal, Data: ipBytes("fe80::2")}))
	f.Add(msg(afInet, netlink.Attribute{Type: ifaAddress, Data: ipBytes("fe80::1")}, netlink.Attribute{Type: ifaLocal, Data: ipBytes("10.8.0.2")}))
	f.Add(msg(afInet)[:6])
	f.Fuzz(func(t *testing.T, b []byte) {
		e, ok, err := parseAddr(b)
		if ok && (err != nil || !e.addr.IsValid() || e.addr.Is4() != (b[0] == afInet)) {
			t.Fatalf("far end %v of family %d (%v)", e.addr, b[0], err)
		}
	})
}

// FuzzParseResolvConf: the resolvers are unique, IPv4 first, and none is a
// loopback or link-local IPv6 address.
func FuzzParseResolvConf(f *testing.F) {
	f.Add("nameserver 203.0.113.53\nnameserver 127.0.0.53\nnameserver 2001:db8::53\nnameserver ::1\n" +
		"nameserver fe80::53%lan0\nnameserver ::ffff:192.0.2.53\nnameserver 203.0.113.53\nsearch example.org\n")
	f.Add("nameserver\nnameserver  \t10.0.0.1 # comment\noptions edns0\n")
	f.Fuzz(func(t *testing.T, data string) {
		out := parseResolvConf([]byte(data))
		seen := map[netip.Addr]bool{}
		v6 := false
		for _, a := range out {
			if seen[a] {
				t.Fatalf("%v twice in %v", a, out)
			}
			seen[a] = true
			switch {
			case a.IsLoopback() || a.Is6() && a.IsLinkLocalUnicast():
				t.Fatalf("resolver %v", a)
			case a.Is4():
				if v6 {
					t.Fatalf("IPv4 after IPv6 in %v", out)
				}
			default:
				v6 = true
			}
		}
	})
}

// specText writes a Spec as the lines that parseSpecText reads: the seeds of
// FuzzCompile.
func specText(s *Spec) string {
	var b strings.Builder
	addrText := func(as []netip.Addr) string {
		var w []string
		for _, a := range as {
			w = append(w, a.String())
		}
		return strings.Join(w, " ")
	}
	netText := func(ps []netip.Prefix) string {
		var w []string
		for _, p := range ps {
			if !p.IsValid() {
				w = append(w, "-")
				continue
			}
			w = append(w, p.String())
		}
		return strings.Join(w, " ")
	}
	portText := func(ps []Port) string {
		var w []string
		for _, p := range ps {
			w = append(w, fmt.Sprintf("%d/%s", p.Number, p.Proto))
		}
		return strings.Join(w, " ")
	}
	for _, z := range s.Zones {
		fmt.Fprintf(&b, "zone %s %s\n", z.Name, strings.Join(z.Bridges, " "))
		for _, x := range z.Reach {
			fmt.Fprintf(&b, "reach resolvers=%t pool=%t host=%s\n", x.Resolvers, x.Pool, x.Host)
			if x.Addrs != nil {
				fmt.Fprintf(&b, "addrs %s\n", addrText(x.Addrs))
			}
			if x.Nets != nil {
				fmt.Fprintf(&b, "nets %s\n", netText(x.Nets))
			}
			if x.Ports != nil {
				fmt.Fprintf(&b, "ports %s\n", portText(x.Ports))
			}
		}
	}
	fmt.Fprintf(&b, "block %s\nblockports %s\nresolvers %s\n", netText(s.BlockNets), portText(s.BlockPorts), addrText(s.Resolvers))
	for _, g := range s.Network.Gateways {
		fmt.Fprintf(&b, "gateway %s %s\n", g.Interface, g.Addr)
	}
	for _, g := range s.Network.Gateways6 {
		fmt.Fprintf(&b, "gateway6 %s %s\n", g.Interface, g.Addr)
	}
	for _, p := range s.Network.PointToPoint {
		fmt.Fprintf(&b, "pointtopoint %s\n", p)
	}
	fmt.Fprintf(&b, "refused %s\ntunnelled %s\nmultipath %s\n",
		addrText(s.Network.Refused), netText(s.Network.Tunnelled), netText(s.Network.Multipath))
	fmt.Fprintf(&b, "onlink %s\nbaredefault %t\nopen %s\n", netText(s.Network.OnLink), s.Network.BareDefault, netText(s.OpenNets))
	for _, t := range s.Supersede {
		fmt.Fprintf(&b, "supersede %s\n", t)
	}
	return b.String()
}

// parseSpecText reads what specText writes. An address or network that does
// not parse is the zero one, which Compile must refuse; a port is taken as it
// is, unchecked.
func parseSpecText(text string) *Spec {
	s := &Spec{}
	var z *Zone
	var x *Reach
	for line := range strings.Lines(text) {
		line = strings.TrimSuffix(line, "\n")
		key, rest, _ := strings.Cut(line, " ")
		words := strings.Fields(rest)
		if len(words) == 0 {
			words = nil
		}
		switch key {
		case "zone":
			name, bridges, _ := strings.Cut(rest, " ")
			s.Zones = append(s.Zones, Zone{Name: name, Bridges: strings.Fields(bridges)})
			z, x = &s.Zones[len(s.Zones)-1], nil
		case "reach":
			if z == nil {
				continue
			}
			z.Reach = append(z.Reach, parseReach(rest))
			x = &z.Reach[len(z.Reach)-1]
		case "addrs", "nets", "ports":
			if x != nil {
				readReach(x, key, words)
			}
		case "block":
			s.BlockNets = nets(words)
		case "blockports":
			s.BlockPorts = ports(words)
		case "resolvers":
			s.Resolvers = addrs(words)
		case "gateway", "gateway6":
			iface, text, ok := strings.Cut(rest, " ")
			if !ok {
				continue
			}
			a, _ := netip.ParseAddr(text)
			g := Gateway{Interface: iface, Addr: a}
			if key == "gateway" {
				s.Network.Gateways = append(s.Network.Gateways, g)
			} else {
				s.Network.Gateways6 = append(s.Network.Gateways6, g)
			}
		case "pointtopoint":
			s.Network.PointToPoint = append(s.Network.PointToPoint, rest)
		case "refused":
			s.Network.Refused = nilIfEmpty(addrs(words))
		case "tunnelled":
			s.Network.Tunnelled = nilIfEmpty(nets(words))
		case "multipath":
			s.Network.Multipath = nilIfEmpty(nets(words))
		case "onlink":
			s.Network.OnLink = nets(words)
		case "baredefault":
			s.Network.BareDefault = rest == "true"
		case "open":
			s.OpenNets = nets(words)
		case "supersede":
			s.Supersede = append(s.Supersede, rest)
		}
	}
	// Empty lists are as nil, as specText writes them.
	for i := range s.Zones {
		for j := range s.Zones[i].Reach {
			x := &s.Zones[i].Reach[j]
			x.Addrs, x.Nets, x.Ports = nilIfEmpty(x.Addrs), nilIfEmpty(x.Nets), nilIfEmpty(x.Ports)
		}
	}
	s.BlockNets, s.BlockPorts, s.Resolvers = nilIfEmpty(s.BlockNets), nilIfEmpty(s.BlockPorts), nilIfEmpty(s.Resolvers)
	s.Network.OnLink, s.OpenNets = nilIfEmpty(s.Network.OnLink), nilIfEmpty(s.OpenNets)
	return s
}

func parseReach(text string) Reach {
	var r Reach
	for _, w := range strings.SplitN(text, " ", 3) {
		k, v, _ := strings.Cut(w, "=")
		switch k {
		case "resolvers":
			r.Resolvers = v == "true"
		case "pool":
			r.Pool = v == "true"
		case "host":
			r.Host = v
		}
	}
	return r
}

func readReach(x *Reach, key string, words []string) {
	switch key {
	case "addrs":
		x.Addrs = addrs(words)
	case "nets":
		x.Nets = nets(words)
	case "ports":
		x.Ports = ports(words)
	}
}

func addrs(words []string) []netip.Addr {
	out := []netip.Addr{}
	for _, w := range words {
		a, _ := netip.ParseAddr(w)
		out = append(out, a)
	}
	return out
}

func nets(words []string) []netip.Prefix {
	out := []netip.Prefix{}
	for _, w := range words {
		p, _ := netip.ParsePrefix(w)
		out = append(out, p)
	}
	return out
}

func ports(words []string) []Port {
	out := []Port{}
	for _, w := range words {
		n, proto, _ := strings.Cut(w, "/")
		v, _ := strconv.ParseUint(n, 10, 16)
		out = append(out, Port{Proto: proto, Number: uint16(v)})
	}
	return out
}

func nilIfEmpty[T any](s []T) []T {
	if len(s) == 0 {
		return nil
	}
	return s
}

func cloneSpec(s *Spec) *Spec {
	c := *s
	c.Zones = slices.Clone(s.Zones)
	for i := range c.Zones {
		c.Zones[i].Bridges = slices.Clone(s.Zones[i].Bridges)
		c.Zones[i].Reach = slices.Clone(s.Zones[i].Reach)
		for j := range c.Zones[i].Reach {
			x := &c.Zones[i].Reach[j]
			x.Addrs, x.Nets, x.Ports = slices.Clone(x.Addrs), slices.Clone(x.Nets), slices.Clone(x.Ports)
		}
	}
	c.BlockNets, c.BlockPorts, c.Resolvers = slices.Clone(s.BlockNets), slices.Clone(s.BlockPorts), slices.Clone(s.Resolvers)
	c.Network.Gateways, c.Network.Gateways6 = slices.Clone(s.Network.Gateways), slices.Clone(s.Network.Gateways6)
	c.Network.Refused, c.Network.PointToPoint = slices.Clone(s.Network.Refused), slices.Clone(s.Network.PointToPoint)
	c.Network.Tunnelled, c.Network.Multipath = slices.Clone(s.Network.Tunnelled), slices.Clone(s.Network.Multipath)
	c.Network.OnLink, c.OpenNets, c.Supersede = slices.Clone(s.Network.OnLink), slices.Clone(s.OpenNets), slices.Clone(s.Supersede)
	return &c
}

func compileSeeds() []*Spec {
	pools := sparkSpec()
	pools.Zones[1].Reach = append(pools.Zones[1].Reach, Reach{Host: "cm2.example.org", Addrs: []netip.Addr{addr("10.9.9.9")}, Ports: []Port{PoolPort}, Pool: true})
	bridged := sparkSpec()
	bridged.Network.Gateways = append(bridged.Network.Gateways, Gateway{"chtc-jobs0", addr("172.30.0.1")})
	bad := sparkSpec()
	bad.BlockPorts = []Port{{"sctp", 25}, {"tcp", 0}}
	bad.Supersede = []string{"ip filter", "inet htc_zygote"}
	bad.Zones[0].Reach[2].Nets = []netip.Prefix{{}}
	odd := sparkSpec()
	odd.Network.Gateways = append(odd.Network.Gateways, Gateway{"lan0", addr("2001:db8::1")})
	odd.Network.Gateways6 = append(odd.Network.Gateways6, Gateway{"lan0", addr("192.0.2.1")}, Gateway{"lan0", addr("::ffff:192.0.2.1")},
		Gateway{"lan0", addr("fe80::7%lan0")}, Gateway{"", addr("fe80::8")})
	odd.Network.OnLink = append(odd.Network.OnLink, pfx("0.0.0.0/0"), pfx("::/0"))
	tunnel := sparkSpec()
	tunnel.Network.PointToPoint = []string{"tun0"}
	tunnel.Network.Refused = []netip.Addr{addr("10.8.0.1"), addr("fe80::8")}
	tunnel.Network.Tunnelled = []netip.Prefix{pfx("10.8.0.0/16"), pfx("203.0.113.0/24"), pfx("2001:db8:8::/48")}
	tunnel.Network.Multipath = []netip.Prefix{pfx("203.0.113.0/24"), pfx("2001:db8:8::/48")}
	return []*Spec{sparkSpec(), ipv4Spec(), refusedSpec(false), refusedSpec(true), pools, bridged, bad, odd, tunnel, {}}
}

// TestSpecText: the seeds of FuzzCompile are the specs of the other tests.
func TestSpecText(t *testing.T) {
	for i, s := range compileSeeds() {
		if got := parseSpecText(specText(s)); !reflect.DeepEqual(got, s) {
			t.Errorf("seed %d:\n%s\nreads as %+v", i, specText(s), got)
		}
	}
}

// FuzzCompile: Compile neither panics nor changes its Spec, gives the same
// rules each time, and what it accepts names nothing nft would read as
// anything else, keeps each set to its family and refuses at least the fixed
// ranges.
func FuzzCompile(f *testing.F) {
	for _, s := range compileSeeds() {
		f.Add(specText(s))
	}
	f.Fuzz(func(t *testing.T, text string) {
		spec := parseSpecText(text)
		before := cloneSpec(spec)
		r, err := Compile(spec)
		if !reflect.DeepEqual(spec, before) {
			t.Fatalf("Compile changed its spec")
		}
		if err != nil {
			return
		}
		again, err := Compile(spec)
		if err != nil || Text(again) != Text(r) {
			t.Fatalf("Compile gave other rules the second time (%v)", err)
		}
		checkRules(t, spec, r)
	})
}

func checkRules(t *testing.T, spec *Spec, r *Rules) {
	t.Helper()
	checkNames(t, r)
	checkSets(t, r)
	checkRefused(t, spec, r)
	_ = Text(r)
}

// checkNames: what nft reads as a name is one.
func checkNames(t *testing.T, r *Rules) {
	t.Helper()
	for _, b := range r.Bridges {
		if !bridgeRE.MatchString(b) {
			t.Fatalf("bridge %q", b)
		}
	}
	for _, s := range r.Supersede {
		if !tableRE.MatchString(s) || s == "inet "+Table {
			t.Fatalf("supersede %q", s)
		}
	}
	for _, c := range r.Chains {
		if !zoneRE.MatchString(c.Name) {
			t.Fatalf("chain %q", c.Name)
		}
	}
}

// checkSets: each set keeps to its family, and an interval set's elements
// neither overlap nor touch.
func checkSets(t *testing.T, r *Rules) {
	t.Helper()
	for _, s := range r.Sets {
		v4 := s.Type == IPv4
		for i, e := range s.Elements {
			if !e.From.IsValid() || e.From.Zone() != "" || e.To.Zone() != "" || e.From.Is4() != v4 || e.To.Is4() != v4 || e.To.Less(e.From) {
				t.Fatalf("set %s (%v) has %v-%v", s.Name, s.Type, e.From, e.To)
			}
			if s.Interval && i > 0 && !s.Elements[i-1].To.Next().Less(e.From) {
				t.Fatalf("set %s: %v overlaps or touches %v", s.Name, e, s.Elements[i-1])
			}
		}
		for _, g := range s.Gateways {
			family := s.Type == IfIPv4 && g.Addr.Is4() || s.Type == IfIPv6 && g.Addr.Is6() && !g.Addr.Is4In6()
			if !family || g.Addr.Zone() != "" || g.Interface == "" || len(g.Interface) >= ifnamsiz {
				t.Fatalf("set %s (%v) has gateway %q %v", s.Name, s.Type, g.Interface, g.Addr)
			}
		}
	}
}

// checkRefused: the gateways keep to their family and are off the bridges,
// and the fixed ranges are refused.
func checkRefused(t *testing.T, spec *Spec, r *Rules) {
	t.Helper()
	for _, g := range r.Gateways {
		if !g.Is4() {
			t.Fatalf("IPv4 gateway %v", g)
		}
	}
	bridges := map[string]bool{}
	for _, z := range spec.Zones {
		for _, b := range z.Bridges {
			bridges[b] = true
		}
	}
	for _, g := range slices.Concat(r.Gateways4, r.Gateways6) {
		if bridges[g.Interface] {
			t.Fatalf("gateway %v on bridge %s", g.Addr, g.Interface)
		}
	}
	covered := func(p netip.Prefix, in []netip.Prefix) bool {
		for _, q := range in {
			if q.Bits() <= p.Bits() && q.Contains(p.Addr()) {
				return true
			}
		}
		return false
	}
	for _, p := range Baseline {
		if !covered(p, r.Blocked) {
			t.Fatalf("%v is not refused: %v", p, r.Blocked)
		}
	}
	for _, p := range Baseline6 {
		if !covered(p, r.Blocked6) {
			t.Fatalf("%v is not refused: %v", p, r.Blocked6)
		}
	}
	for _, a := range spec.Network.Refused {
		if a.IsValid() && !covered(netip.PrefixFrom(a, a.BitLen()), append(slices.Clone(r.Blocked), r.Blocked6...)) {
			t.Fatalf("%v is not refused", a)
		}
	}
	// What is spread over a tunnel and another way is in the sets.
	for _, p := range spec.Network.Multipath {
		in := false
		for _, s := range r.Sets {
			if s.Name != setBlocked && s.Name != setBlocked6 {
				continue
			}
			for _, e := range s.Elements {
				in = in || e.From.Is4() == p.Addr().Is4() && !p.Masked().Addr().Less(e.From) && !e.To.Less(p.Masked().Addr())
			}
		}
		if !in {
			t.Fatalf("%v is not in the refused sets", p)
		}
	}
}
