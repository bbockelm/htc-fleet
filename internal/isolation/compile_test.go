package isolation

import (
	"flag"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

var (
	pfx  = netip.MustParsePrefix
	addr = netip.MustParseAddr
)

// sparkSpec is the Spark release's isolation on a host with one LAN, IPv4
// and IPv6.
func sparkSpec() *Spec {
	return &Spec{
		Zones: []Zone{
			{Name: "ep", Bridges: []string{"htc-ep0", "chtc-ep0"}, Reach: []Reach{
				{Resolvers: true},
				{Host: "cm.example.org", Addrs: []netip.Addr{addr("192.0.2.81"), addr("192.0.2.80"), addr("192.0.2.80"), addr("2001:db8:ff::80")}, Ports: []Port{{"tcp", 9618}}, Pool: true},
				{Nets: []netip.Prefix{pfx("10.1.2.0/24"), pfx("fd99::/64")}},
			}},
			{Name: "jobs", Bridges: []string{"chtc-jobs0"}, Reach: []Reach{
				{Resolvers: true},
				{Nets: []netip.Prefix{pfx("10.1.2.0/24")}},
			}},
		},
		BlockNets:  []netip.Prefix{pfx("198.51.100.7/32"), pfx("10.0.0.0/9"), pfx("2001:db8:bad::1/48")},
		BlockPorts: []Port{{"tcp", 25}},
		Resolvers: []netip.Addr{addr("203.0.113.53"), addr("127.0.0.53"), addr("2001:db8::53"), addr("::1"),
			addr("fe80::53%lan0"), addr("::ffff:192.0.2.53")},
		Network: Network{
			Gateways:     []Gateway{{"lan0", addr("203.0.113.254")}},
			Gateways6:    []Gateway{{"lan0", addr("fe80::1")}, {"lan0", addr("2001:db8:1::fe")}, {"lan0", addr("fe80::1")}},
			OnLink:       []netip.Prefix{pfx("203.0.113.0/24"), pfx("172.30.0.0/24"), pfx("2001:db8:1::/64")},
			PointToPoint: []string{"tun0"},
		},
		Supersede: []string{"inet chtc_spark", "inet htc_ep"},
	}
}

// ipv4Spec is sparkSpec as it was before IPv6: its rules for IPv6 are the
// fixed ones alone.
func ipv4Spec() *Spec {
	spec := sparkSpec()
	spec.Zones[0].Reach[1].Addrs = spec.Zones[0].Reach[1].Addrs[:3]
	spec.Zones[0].Reach[2].Nets = spec.Zones[0].Reach[2].Nets[:1]
	spec.BlockNets = spec.BlockNets[:2]
	spec.Resolvers = spec.Resolvers[:2]
	spec.Network.Gateways6 = nil
	spec.Network.OnLink = spec.Network.OnLink[:2]
	spec.Network.PointToPoint = nil
	return spec
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) // #nosec G304 -- the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs (go test -update rewrites it):\n%s", path, got)
	}
}

func TestSparkText(t *testing.T) {
	r, err := Compile(sparkSpec())
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "spark.nft", Text(r))
	if got, want := r.BlockedText(), "0.0.0.0/8,10.0.0.0/8,10.0.0.0/9,100.64.0.0/10,127.0.0.0/8,169.254.0.0/16,172.16.0.0/12,"+
		"172.30.0.0/24,192.0.0.0/24,192.168.0.0/16,198.18.0.0/15,198.51.100.7/32,203.0.113.0/24,203.0.113.254/32,224.0.0.0/4,240.0.0.0/4"; got != want {
		t.Errorf("BlockedText:\n got %s\nwant %s", got, want)
	}
	if got, want := r.BlockedText6(), "::/96,::ffff:0.0.0.0/96,::ffff:0:0:0/96,64:ff9b::/96,64:ff9b:1::/48,2001::/32,"+
		"2001:db8:1::/64,2001:db8:1::fe/128,2001:db8:bad::/48,2002::/16,fc00::/7,fe80::/10,fe80::1/128,fec0::/10,ff00::/8"; got != want {
		t.Errorf("BlockedText6:\n got %s\nwant %s", got, want)
	}
	if want := []Gateway{{"lan0", addr("2001:db8:1::fe")}, {"lan0", addr("fe80::1")}}; !slices.Equal(r.Gateways6, want) {
		t.Errorf("Gateways6 = %v, want %v", r.Gateways6, want)
	}
	if want := []string{"htc-ep0", "chtc-ep0", "chtc-jobs0"}; !slices.Equal(r.Bridges, want) {
		t.Errorf("Bridges = %v, want %v", r.Bridges, want)
	}
	if len(r.Dropped) != 0 {
		t.Errorf("Dropped = %v", r.Dropped)
	}
}

// TestOrder checks the order that the guard's rules have, which the meaning
// depends on.
func TestOrder(t *testing.T) {
	r, err := Compile(sparkSpec())
	if err != nil {
		t.Fatal(err)
	}
	var zone []string
	for _, rule := range r.Chains[0].Rules {
		zone = append(zone, rule.String())
	}
	index := func(s string) int {
		i := slices.Index(zone, s)
		if i < 0 {
			t.Fatalf("no rule %q in %q", s, zone)
		}
		return i
	}
	order := []string{
		"ct state established,related accept",
		"fib daddr type local reject with icmpx admin-prohibited",
		"ct status dnat reject with icmpx admin-prohibited",
		`iifname "htc-ep0" jump reach_ep`,
		"ip daddr @blocked reject with icmp admin-prohibited",
		"ip6 daddr @blocked6 reject with icmpv6 admin-prohibited",
		"oifname . ip daddr @gateways reject with icmp admin-prohibited",
		"oifname . ip6 daddr @gateways6 reject with icmpv6 admin-prohibited",
		"tcp dport 25 reject",
		"oifname . rt ip nexthop @gateways accept",
		"oifname . rt ip6 nexthop @gateways6 accept",
		"reject with icmpx admin-prohibited",
	}
	for i := 1; i < len(order); i++ {
		if index(order[i-1]) > index(order[i]) {
			t.Errorf("%q comes after %q", order[i-1], order[i])
		}
	}
	if last := zone[len(zone)-1]; last != "reject with icmpx admin-prohibited" {
		t.Errorf("the last rule is %q", last)
	}
}

func TestNothingToReach(t *testing.T) {
	spec := &Spec{Zones: []Zone{{Name: "jobs", Bridges: []string{"chtc-jobs0"}, Reach: []Reach{
		{Resolvers: true}, // no resolvers
		{Host: "cm.example.org", Ports: []Port{{"tcp", 9618}}}, // not resolved
		{Nets: []netip.Prefix{}},
	}}}}
	r, err := Compile(spec)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "bare.nft", Text(r))
	if len(r.Sets) != 4 {
		t.Errorf("sets: %v", r.Sets)
	}
}

// refusedSpec is sparkSpec with the host exception's addresses on the LAN, in
// a fixed range, in a blocked network, a gateway and outside, IPv4 and IPv6,
// and 10.1/16 and fd99::/16 open.
func refusedSpec(pool bool) *Spec {
	spec := sparkSpec()
	spec.Zones[0].Reach[1].Pool = pool
	spec.Zones[0].Reach[1].Addrs = []netip.Addr{addr("203.0.113.9"), addr("10.1.2.3"), addr("198.51.100.7"), addr("192.0.2.80"),
		addr("2001:db8:1::9"), addr("fd99::3"), addr("2001:db8:bad::7"), addr("2001:db8:1::fe"), addr("2001:db8:ff::80"),
		addr("fd00::1%lan0"), addr("::ffff:192.0.2.81")}
	spec.OpenNets = []netip.Prefix{pfx("10.1.0.0/16"), pfx("fd99::/16")}
	return spec
}

func reachSet(r *Rules, name string) Set {
	for _, s := range r.Sets {
		if s.Name == name {
			return s
		}
	}
	return Set{}
}

func TestHostAddressesInRefusedRanges(t *testing.T) {
	r, err := Compile(refusedSpec(false))
	if err != nil {
		t.Fatal(err)
	}
	if want := points([]netip.Addr{addr("10.1.2.3"), addr("192.0.2.80"), addr("192.0.2.81")}); !slices.Equal(reachSet(r, "reach_ep_2").Elements, want) {
		t.Errorf("elements %v, want %v", reachSet(r, "reach_ep_2").Elements, want)
	}
	if want := points([]netip.Addr{addr("2001:db8:ff::80"), addr("fd99::3")}); !slices.Equal(reachSet(r, "reach6_ep_2").Elements, want) {
		t.Errorf("IPv6 elements %v, want %v", reachSet(r, "reach6_ep_2").Elements, want)
	}
	var dropped []string
	for _, d := range r.Dropped {
		_, a, _ := strings.Cut(d, "cm.example.org is ")
		a, _, _ = strings.Cut(a, ",")
		dropped = append(dropped, a)
	}
	if want := []string{"203.0.113.9", "198.51.100.7", "2001:db8:1::9", "2001:db8:bad::7", "2001:db8:1::fe", "fd00::1"}; !slices.Equal(dropped, want) {
		t.Errorf("Dropped = %q", r.Dropped)
	}
}

// TestPoolInRefusedRanges: as the guard's pool rule, the pool's addresses,
// IPv4 and IPv6, are used wherever they are, on 9618/tcp only.
func TestPoolInRefusedRanges(t *testing.T) {
	r, err := Compile(refusedSpec(true))
	if err != nil {
		t.Fatal(err)
	}
	want := points([]netip.Addr{addr("10.1.2.3"), addr("192.0.2.80"), addr("192.0.2.81"), addr("198.51.100.7"), addr("203.0.113.9")})
	if got := reachSet(r, "reach_ep_2").Elements; !slices.Equal(got, want) {
		t.Errorf("elements %v, want %v", got, want)
	}
	want = points([]netip.Addr{addr("2001:db8:1::9"), addr("2001:db8:1::fe"), addr("2001:db8:ff::80"), addr("2001:db8:bad::7"),
		addr("fd00::1"), addr("fd99::3")})
	if got := reachSet(r, "reach6_ep_2").Elements; !slices.Equal(got, want) {
		t.Errorf("IPv6 elements %v, want %v", got, want)
	}
	if len(r.Dropped) != 0 {
		t.Errorf("Dropped = %q", r.Dropped)
	}
	for _, set := range []string{"reach_ep_2", "reach6_ep_2"} {
		var ports []Port
		for _, c := range r.Chains {
			for _, x := range c.Rules {
				if x.DAddr == set || x.DAddr6 == set {
					ports = append(ports, x.Port)
				}
			}
		}
		if !slices.Equal(ports, []Port{PoolPort}) {
			t.Errorf("%s: the pool is reached on %v", set, ports)
		}
	}
}

// TestPointToPoint: nothing leaves through a point-to-point interface but
// the exceptions. Its gateways and far ends do not lead out, but they are
// refused, and so are the networks its routes lead to; a zone's host may be
// in those networks. A network that a route spreads over a tunnel and the
// LAN is refused outright.
func TestPointToPoint(t *testing.T) {
	spec := sparkSpec()
	spec.Network.PointToPoint = []string{"tun0"}
	spec.Network.Tunnelled = []netip.Prefix{pfx("128.104.0.0/16"), pfx("128.105.82.0/23"), pfx("2001:db8:9::/64")}
	spec.Network.Multipath = []netip.Prefix{pfx("128.104.0.0/16")}
	spec.Network.Refused = []netip.Addr{addr("128.105.82.1"), addr("192.0.2.1"), addr("2001:db8:9::1")}
	spec.Zones[0].Reach = append(spec.Zones[0].Reach, Reach{Host: "ccb.example.org", Ports: []Port{{"tcp", 443}},
		Addrs: []netip.Addr{addr("128.105.82.217"), addr("128.105.82.1"), addr("128.104.6.6"), addr("2001:db8:9::217")}})
	r, err := Compile(spec)
	if err != nil {
		t.Fatal(err)
	}
	want, err := Compile(sparkSpec())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.Gateways, want.Gateways) || !slices.Equal(r.Gateways6, want.Gateways6) {
		t.Errorf("Gateways %v, Gateways6 %v", r.Gateways, r.Gateways6)
	}
	for _, x := range r.Chains[0].Rules {
		if x.OIf != "" {
			t.Errorf("rule %s", x)
		}
	}
	for _, p := range []string{"128.104.0.0/16", "128.105.82.0/23", "128.105.82.1/32", "192.0.2.1/32"} {
		if !slices.Contains(r.Blocked, pfx(p)) {
			t.Errorf("%s is not in Blocked %s", p, r.BlockedText())
		}
	}
	for _, p := range []string{"2001:db8:9::/64", "2001:db8:9::1/128"} {
		if !slices.Contains(r.Blocked6, pfx(p)) {
			t.Errorf("%s is not in Blocked6 %s", p, r.BlockedText6())
		}
	}
	set := reachSet(r, setBlocked).Elements
	if !slices.Contains(set, Range{addr("128.104.0.0"), addr("128.104.255.255")}) {
		t.Errorf("the multipath network is not in the blocked set %v", set)
	}
	if slices.ContainsFunc(set, func(x Range) bool { return x.From == addr("128.105.82.0") }) {
		t.Errorf("a network through the tunnel alone is in the blocked set %v", set)
	}
	if got, want := reachSet(r, "reach_ep_4").Elements, points([]netip.Addr{addr("128.104.6.6"), addr("128.105.82.217")}); !slices.Equal(got, want) {
		t.Errorf("the host at %v, want %v; dropped %q", got, want, r.Dropped)
	}
	if got := reachSet(r, "reach6_ep_4").Elements; len(got) != 1 {
		t.Errorf("the host over IPv6 at %v", got)
	}
}

// TestFarEndOnly: a point-to-point interface whose only route is to its far
// end, as htc-ccb-vpn's are, changes nothing in the rules.
func TestFarEndOnly(t *testing.T) {
	links := map[int32]link{2: {"lan0", 0x1002}, 7: {"ccb0", iffPtP | 0x1}}
	routes := []route{{dst: pfx("0.0.0.0/0"), kind: rtnUnicast, hops: []hop{{2, addr("203.0.113.254")}}},
		{dst: pfx("203.0.113.0/24"), kind: rtnUnicast, scope: scopeLink, hops: []hop{{ifindex: 2}}}}
	compile := func(n Network) *Rules {
		spec := sparkSpec()
		spec.Network = n
		r, err := Compile(spec)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	before := compile(networkOf(routes, links, nil))
	routes = append(routes, route{dst: pfx("10.77.0.2/32"), kind: rtnUnicast, scope: scopeLink, hops: []hop{{ifindex: 7}}})
	after := compile(networkOf(routes, links, []farEnd{{7, addr("10.77.0.2")}}))
	if !slices.Equal(after.Gateways, []netip.Addr{addr("203.0.113.254")}) || !slices.Equal(after.Gateways, before.Gateways) {
		t.Errorf("Gateways %v, before %v", after.Gateways, before.Gateways)
	}
	if len(after.PointToPoint) != 0 || Text(after) != Text(before) {
		t.Errorf("the rules changed: PointToPoint %v\n%s", after.PointToPoint, Text(after))
	}
}

// TestIPv4Only: a spec with no IPv6 in it makes the rules it made before
// IPv6, and the fixed IPv6 ones.
func TestIPv4Only(t *testing.T) {
	r, err := Compile(ipv4Spec())
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "ipv4.nft", Text(r))
	for _, s := range r.Sets {
		if strings.HasPrefix(s.Name, "reach6_") {
			t.Errorf("set %s", s.Name)
		}
	}
	if len(r.Gateways6) != 0 || r.BlockedText6() != "::/96,::ffff:0.0.0.0/96,::ffff:0:0:0/96,64:ff9b::/96,64:ff9b:1::/48,2001::/32,2002::/16,fc00::/7,fe80::/10,fec0::/10,ff00::/8" {
		t.Errorf("Gateways6 %v, BlockedText6 %s", r.Gateways6, r.BlockedText6())
	}
}

// TestGatewaysOnBridges: a gateway reached through a zone's bridge is no
// gateway, nor is an IPv4 one with its address on another interface.
func TestGatewaysOnBridges(t *testing.T) {
	spec := sparkSpec()
	spec.Network.Gateways = append(spec.Network.Gateways,
		Gateway{"htc-ep0", addr("172.31.0.2")}, Gateway{"lan0", addr("172.31.0.2")}, Gateway{"chtc-jobs0", addr("172.30.0.2")})
	spec.Network.Gateways6 = append(spec.Network.Gateways6,
		Gateway{"htc-ep0", addr("fd00:31::2")}, Gateway{"chtc-ep0", addr("fe80::1")}, Gateway{"lan0", addr("fd00:31::2")})
	r, err := Compile(spec)
	if err != nil {
		t.Fatal(err)
	}
	want, err := Compile(sparkSpec())
	if err != nil {
		t.Fatal(err)
	}
	want6 := append(slices.Clone(want.Gateways6), Gateway{"lan0", addr("fd00:31::2")})
	slices.SortFunc(want6, compareGateway)
	if !slices.Equal(r.Gateways, want.Gateways) || !slices.Equal(r.Gateways6, want6) {
		t.Errorf("Gateways %v, Gateways6 %v", r.Gateways, r.Gateways6)
	}
	for _, s := range r.Sets {
		if s.Name == setGateways && !slices.Equal(s.Gateways, want.Gateways4) ||
			s.Name == setGateways6 && !slices.Equal(s.Gateways, want6) {
			t.Errorf("set %s: %v %v", s.Name, s.Elements, s.Gateways)
		}
	}
}

func TestCompileRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Spec)
		want string
	}{
		{"zone name", func(s *Spec) { s.Zones[0].Name = "Ep" }, "zone name"},
		{"repeated zone", func(s *Spec) { s.Zones[1].Name = "ep" }, "repeated"},
		{"bridge name", func(s *Spec) { s.Zones[0].Bridges = []string{`a"b`} }, "not an interface name"},
		{"long bridge", func(s *Spec) { s.Zones[0].Bridges = []string{"a-very-long-name0"} }, "not an interface name"},
		{"bridge in two zones", func(s *Spec) { s.Zones[1].Bridges = []string{"htc-ep0"} }, "in zone ep too"},
		{"two kinds", func(s *Spec) { s.Zones[0].Reach[0].Nets = []netip.Prefix{pfx("10.1.2.0/24")} }, "exactly one"},
		{"no kind", func(s *Spec) { s.Zones[0].Reach[0] = Reach{} }, "exactly one"},
		{"resolver ports", func(s *Spec) { s.Zones[0].Reach[0].Ports = []Port{{"udp", 53}} }, "takes no ports"},
		{"port zero", func(s *Spec) { s.Zones[0].Reach[1].Pool, s.Zones[0].Reach[1].Ports = false, []Port{{"tcp", 0}} }, "is not N/tcp"},
		{"pool on another port", func(s *Spec) { s.Zones[0].Reach[1].Ports = []Port{{"tcp", 22}} }, "on 9618/tcp only"},
		{"pool on more ports", func(s *Spec) { s.Zones[0].Reach[1].Ports = append(s.Zones[0].Reach[1].Ports, Port{"tcp", 22}) }, "on 9618/tcp only"},
		{"pool on every port", func(s *Spec) { s.Zones[0].Reach[1].Ports = nil }, "on 9618/tcp only"},
		{"pool nets", func(s *Spec) { s.Zones[0].Reach[2].Pool, s.Zones[0].Reach[2].Ports = true, []Port{PoolPort} }, "on 9618/tcp only"},
		{"two pools", func(s *Spec) {
			s.Zones[0].Reach = append(s.Zones[0].Reach, Reach{Host: "cm.example.org", Addrs: []netip.Addr{addr("192.0.2.80")}, Ports: []Port{PoolPort}, Pool: true})
		}, "at most one"},
		{"protocol", func(s *Spec) { s.BlockPorts = []Port{{"sctp", 25}} }, "is not N/tcp"},
		{"invalid nets", func(s *Spec) { s.Zones[0].Reach[2].Nets = []netip.Prefix{{}} }, "not an IPv4 or IPv6 network"},
		{"invalid block", func(s *Spec) { s.BlockNets = []netip.Prefix{{}} }, "not an IPv4 or IPv6 network"},
		{"supersede family", func(s *Spec) { s.Supersede = []string{"ip filter"} }, "not \"inet NAME\""},
		{"supersede own", func(s *Spec) { s.Supersede = []string{"inet htc_zygote"} }, "this table"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := sparkSpec()
			tc.edit(spec)
			_, err := Compile(spec)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want one with %q", err, tc.want)
			}
		})
	}
}

// TestPoolInEachZone: zones of two releases may each reach their pool.
func TestPoolInEachZone(t *testing.T) {
	spec := sparkSpec()
	spec.Zones[1].Reach = append(spec.Zones[1].Reach, Reach{Host: "cm2.example.org", Addrs: []netip.Addr{addr("10.9.9.9")}, Ports: []Port{PoolPort}, Pool: true})
	r, err := Compile(spec)
	if err != nil {
		t.Fatal(err)
	}
	if text := Text(r); !strings.Contains(text, "10.9.9.9") {
		t.Errorf("the second pool is not reached:\n%s", text)
	}
}

func TestSupersedeOnce(t *testing.T) {
	spec := sparkSpec()
	spec.Supersede = []string{"inet htc_ep", "inet htc_ep"}
	r, err := Compile(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.Supersede, []string{"inet htc_ep"}) {
		t.Errorf("Supersede = %v", r.Supersede)
	}
}

func TestMerge(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{"10.0.0.0/8", "10.1.0.0/16"}, "10.0.0.0/8"},
		{[]string{"10.1.0.0/16", "10.0.0.0/8"}, "10.0.0.0/8"},
		{[]string{"10.0.0.0/9", "10.128.0.0/9"}, "10.0.0.0/8"},
		{[]string{"10.0.0.0/8", "11.0.0.0/8"}, "10.0.0.0/7"},
		{[]string{"10.0.0.0/8", "12.0.0.0/8"}, "10.0.0.0/8 12.0.0.0/8"},
		{[]string{"11.0.0.0/8", "12.0.0.0/8"}, "11.0.0.0-12.255.255.255"},
		{[]string{"192.0.2.1/32", "192.0.2.2/32"}, "192.0.2.1-192.0.2.2"},
		{[]string{"192.0.2.1/32"}, "192.0.2.1"},
		{[]string{"240.0.0.0/4", "255.255.255.255/32"}, "240.0.0.0/4"},
		{[]string{"0.0.0.0/0", "10.0.0.0/8"}, "0.0.0.0/0"},
		{[]string{"10.1.2.3/8"}, "10.0.0.0/8"},
		{[]string{"::/128", "::1/128"}, "::/127"},
		{[]string{"::/128", "::2/128"}, ":: ::2"},
		{[]string{"fc00::/7", "fd99::/64"}, "fc00::/7"},
		{[]string{"ff00::/8", "fe80::/10"}, "fe80::/10 ff00::/8"},
		{[]string{"fe80::/10", "fec0::/10"}, "fe80::/9"},
		{[]string{"2001:db8::1/128", "2001:db8::2/128"}, "2001:db8::1-2001:db8::2"},
		{[]string{"2001:db8::1/127", "2001:db8::3/128"}, "2001:db8::/127 2001:db8::3"},
		{[]string{"::/0"}, "::/0"},
	} {
		var nets []netip.Prefix
		for _, s := range tc.in {
			nets = append(nets, pfx(s))
		}
		var got []string
		for _, r := range merge(nets) {
			got = append(got, r.String())
		}
		if s := strings.Join(got, " "); s != tc.want {
			t.Errorf("merge(%v) = %q, want %q", tc.in, s, tc.want)
		}
	}
}

func TestParsePort(t *testing.T) {
	for _, s := range []string{"25/tcp", "53/udp", "65535/tcp"} {
		p, err := ParsePort(s)
		if err != nil || p.String() != s {
			t.Errorf("ParsePort(%q) = %v, %v", s, p, err)
		}
	}
	for _, s := range []string{"", "25", "0/tcp", "65536/tcp", "025/tcp", "25/sctp", "-1/udp", "25/TCP"} {
		if _, err := ParsePort(s); err == nil {
			t.Errorf("ParsePort(%q) succeeded", s)
		}
	}
	if _, err := ParsePorts([]string{"25/tcp", "x"}); err == nil {
		t.Error("ParsePorts took a bad port")
	}
}
