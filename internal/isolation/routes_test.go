package isolation

import (
	"encoding/binary"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mdlayher/netlink"
)

// routeMsg makes an RTM_NEWROUTE payload.
func routeMsg(t *testing.T, family, dstLen, scope, kind uint8, attrs []netlink.Attribute) []byte {
	t.Helper()
	b := []byte{family, dstLen, 0, 0, 254, 0, scope, kind, 0, 0, 0, 0}
	if len(attrs) > 0 {
		a, err := netlink.MarshalAttributes(attrs)
		if err != nil {
			t.Fatal(err)
		}
		b = append(b, a...)
	}
	return b
}

func ipBytes(s string) []byte { return addr(s).AsSlice() }

// multipath makes RTA_MULTIPATH with a gateway on each hop, each on the
// interface whose index is the hop's place plus 2.
func multipath(t *testing.T, gateways ...string) []byte {
	t.Helper()
	hops := make([]hop, len(gateways))
	for i, g := range gateways {
		hops[i] = hop{int32(i + 2), addr(g)} // #nosec G115 -- a few hops
	}
	return multipathHops(t, hops...)
}

// multipathHops makes RTA_MULTIPATH with the hops given; a hop without an
// address has no gateway.
func multipathHops(t *testing.T, hops ...hop) []byte {
	t.Helper()
	var out []byte
	for _, h := range hops {
		var a []byte
		if h.addr.IsValid() {
			var err error
			if a, err = netlink.MarshalAttributes([]netlink.Attribute{{Type: rtaGateway, Data: h.addr.AsSlice()}}); err != nil {
				t.Fatal(err)
			}
		}
		b := binary.NativeEndian.AppendUint16(nil, uint16(rtnhLen+len(a))) // #nosec G115 -- a few bytes
		b = append(b, 0, 0)                                                // flags, hops
		b = binary.NativeEndian.AppendUint32(b, uint32(h.ifindex))         // #nosec G115 -- ifindex
		out = append(out, append(b, a...)...)
	}
	return out
}

func oif(i uint32) []byte { return binary.NativeEndian.AppendUint32(nil, i) }

func TestNetworkOf(t *testing.T) {
	const universe, host = 0, 254
	msgs := [][]byte{
		// default via 203.0.113.254 dev lan0 (2)
		routeMsg(t, afInet, 0, universe, rtnUnicast, []netlink.Attribute{
			{Type: rtaGateway, Data: ipBytes("203.0.113.254")}, {Type: rtaOif, Data: oif(2)}}),
		// 203.0.113.0/24 dev lan0 scope link
		routeMsg(t, afInet, 24, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("203.0.113.0")}, {Type: rtaOif, Data: oif(2)}}),
		// 172.30.0.0/24 dev chtc-jobs0 (4), with the host bits set
		routeMsg(t, afInet, 24, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("172.30.0.9")}, {Type: rtaOif, Data: oif(4)}}),
		// 10.9.0.0/16 over 203.0.113.2 on lan0 and 203.0.113.3 on eth1
		routeMsg(t, afInet, 16, universe, rtnUnicast, []netlink.Attribute{
			{Type: rtaDst, Data: ipBytes("10.9.0.0")},
			{Type: rtaMultpath, Data: multipath(t, "203.0.113.2", "203.0.113.3")},
		}),
		// local 203.0.113.1 dev lan0 table local scope host: not on-link
		routeMsg(t, afInet, 32, host, 2, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("203.0.113.1")}}),
		// default dev eth1 scope link: no gateway
		routeMsg(t, afInet, 0, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaOif, Data: oif(3)}}),
		// IPv6: default via fe80::1 dev lan0 (2)
		routeMsg(t, afInet6, 0, universe, rtnUnicast, []netlink.Attribute{
			{Type: rtaGateway, Data: ipBytes("fe80::1")}, {Type: rtaOif, Data: oif(2)}}),
		// 2001:db8:1::/64 dev lan0, of scope universe
		routeMsg(t, afInet6, 64, universe, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("2001:db8:1::")}, {Type: rtaOif, Data: oif(2)}}),
		// fe80::/64 dev lan0 and multicast ff00::/8 dev lan0: neither is a network the host is on
		routeMsg(t, afInet6, 64, universe, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("fe80::")}, {Type: rtaOif, Data: oif(2)}}),
		routeMsg(t, afInet6, 8, universe, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("ff00::")}, {Type: rtaOif, Data: oif(2)}}),
		// 2001:db8:5::/48 over fe80::2 on lan0 and fe80::3 on eth1 (3)
		routeMsg(t, afInet6, 48, universe, rtnUnicast, []netlink.Attribute{
			{Type: rtaDst, Data: ipBytes("2001:db8:5::")},
			{Type: rtaMultpath, Data: multipath(t, "fe80::2", "fe80::3")},
		}),
		// 2001:db8:6::/48 via fe80::9 on an interface that is gone (9)
		routeMsg(t, afInet6, 48, universe, rtnUnicast, []netlink.Attribute{
			{Type: rtaDst, Data: ipBytes("2001:db8:6::")}, {Type: rtaGateway, Data: ipBytes("fe80::9")}, {Type: rtaOif, Data: oif(9)}}),
		// local 2001:db8:1::1 dev lan0 table local
		routeMsg(t, afInet6, 128, universe, 2, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("2001:db8:1::1")}, {Type: rtaOif, Data: oif(2)}}),
		// A split-tunnel VPN's routes through tun0 (5): a public network and a
		// private one, a public network over a gateway, an IPv6 network, and a
		// default route of another table
		routeMsg(t, afInet, 23, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("128.105.82.0")}, {Type: rtaOif, Data: oif(5)}}),
		routeMsg(t, afInet, 8, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("10.0.0.0")}, {Type: rtaOif, Data: oif(5)}}),
		routeMsg(t, afInet, 16, universe, rtnUnicast, []netlink.Attribute{
			{Type: rtaDst, Data: ipBytes("128.104.0.0")}, {Type: rtaGateway, Data: ipBytes("10.8.0.1")}, {Type: rtaOif, Data: oif(5)}}),
		routeMsg(t, afInet6, 64, universe, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("2001:db8:9::")}, {Type: rtaOif, Data: oif(5)}}),
		routeMsg(t, afInet, 0, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaOif, Data: oif(5)}}),
		// 198.51.100.0/24 through a point-to-point interface with an odd name
		// (6), and 198.51.101.0/24 through loopback (1)
		routeMsg(t, afInet, 24, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("198.51.100.0")}, {Type: rtaOif, Data: oif(6)}}),
		routeMsg(t, afInet, 24, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("198.51.101.0")}, {Type: rtaOif, Data: oif(1)}}),
		// 128.106.0.0/16 over 203.0.113.2 on lan0 and 10.8.0.2 on tun0
		routeMsg(t, afInet, 16, universe, rtnUnicast, []netlink.Attribute{
			{Type: rtaDst, Data: ipBytes("128.106.0.0")},
			{Type: rtaMultpath, Data: multipathHops(t, hop{2, addr("203.0.113.2")}, hop{5, addr("10.8.0.2")})},
		}),
		// 128.107.0.0/16 over a nexthop object, without nexthop_compat_mode
		routeMsg(t, afInet, 16, universe, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("128.107.0.0")}, {Type: 30, Data: oif(7)}}),
	}
	var routes []route
	for _, m := range msgs {
		r, ok, err := parseRoute(m)
		if err != nil || !ok {
			t.Fatalf("parseRoute: %v, %v", ok, err)
		}
		routes = append(routes, r)
	}
	if _, ok, err := parseRoute(routeMsg(t, 128, 32, universe, rtnUnicast, nil)); ok || err != nil {
		t.Errorf("a multicast forwarding route: %v, %v", ok, err)
	}
	if _, _, err := parseRoute([]byte{afInet}); err == nil {
		t.Error("a short message was read")
	}
	links := map[int32]link{1: {"lo", iffLoopback | iffPtP}, 2: {"lan0", 0x1002}, 3: {"eth1", 0x1002}, 4: {"chtc-jobs0", 0x1002}, 5: {"tun0", iffPtP | 0x1080},
		6: {`a"b`, iffPtP}, 7: {"ccb0", iffPtP | 0x1}, 8: {"wg0", iffPtP | 0x1}}
	// The far ends of tun0 and of ccb0, which has no other route, and of wg0
	// over IPv6
	ends := []farEnd{{5, addr("128.105.82.1")}, {7, addr("10.77.0.2")}, {8, addr("2001:db8:9::1")}}
	routes = append(routes, route{dst: pfx("10.77.0.2/32"), kind: rtnUnicast, scope: scopeLink, hops: []hop{{ifindex: 7}}},
		route{dst: pfx("fe80::/64"), kind: rtnUnicast, hops: []hop{{ifindex: 8}}}, route{dst: pfx("10.77.0.1/32"), kind: 2, scope: 254, hops: []hop{{ifindex: 7}}})
	n := networkOf(routes, links, ends)
	if want := []Gateway{{"lan0", addr("203.0.113.2")}, {"eth1", addr("203.0.113.3")}, {"lan0", addr("203.0.113.254")}}; !slices.Equal(n.Gateways, want) {
		t.Errorf("Gateways = %v, want %v: none through a tunnel, and no far end", n.Gateways, want)
	}
	if want := []Gateway{{"lan0", addr("fe80::1")}, {"lan0", addr("fe80::2")}, {"eth1", addr("fe80::3")}}; !slices.Equal(n.Gateways6, want) {
		t.Errorf("Gateways6 = %v, want %v", n.Gateways6, want)
	}
	if want := []netip.Addr{addr("10.8.0.1"), addr("10.8.0.2"), addr("10.77.0.2"), addr("128.105.82.1"), addr("2001:db8:9::1"), addr("fe80::9")}; !slices.Equal(n.Refused, want) {
		t.Errorf("Refused = %v, want %v", n.Refused, want)
	}
	if want := []netip.Prefix{pfx("128.106.0.0/16")}; !slices.Equal(n.Multipath, want) {
		t.Errorf("Multipath = %v, want %v", n.Multipath, want)
	}
	if want := []netip.Prefix{pfx("172.30.0.0/24"), pfx("198.51.101.0/24"), pfx("203.0.113.0/24"), pfx("2001:db8:1::/64")}; !slices.Equal(n.OnLink, want) {
		t.Errorf("OnLink = %v, want %v", n.OnLink, want)
	}
	if want := []string{`a"b`, "tun0"}; !slices.Equal(n.PointToPoint, want) {
		t.Errorf("PointToPoint = %v, want %v: ccb0 and wg0 lead nowhere but to their far ends", n.PointToPoint, want)
	}
	if want := []netip.Prefix{pfx("0.0.0.0/0"), pfx("10.0.0.0/8"), pfx("128.104.0.0/16"), pfx("128.105.82.0/23"), pfx("128.106.0.0/16"),
		pfx("128.107.0.0/16"), pfx("198.51.100.0/24"), pfx("2001:db8:6::/48"), pfx("2001:db8:9::/64")}; !slices.Equal(n.Tunnelled, want) {
		t.Errorf("Tunnelled = %v, want %v", n.Tunnelled, want)
	}
	// Without the default route through eth1, the one through tun0 is bare
	// too: no zone leaves through it.
	if n := networkOf(slices.DeleteFunc(slices.Clone(routes), func(r route) bool { return r.dst.Bits() == 0 && r.hops[0].ifindex == 3 }), links, nil); !n.BareDefault {
		t.Error("a default route through a point-to-point interface is not bare")
	}
	if !n.BareDefault {
		t.Error("the default route without a gateway is not seen")
	}
	// An IPv6 default route without a gateway
	r, _, err := parseRoute(routeMsg(t, afInet6, 0, universe, rtnUnicast, []netlink.Attribute{{Type: rtaOif, Data: oif(2)}}))
	if err != nil {
		t.Fatal(err)
	}
	if n := networkOf([]route{r}, links, nil); !n.BareDefault || len(n.OnLink) != 0 || len(n.Tunnelled) != 0 {
		t.Errorf("an IPv6 default route without a gateway: %+v", n)
	}
	// A multipath default route with a hop through a tunnel
	r, _, err = parseRoute(routeMsg(t, afInet, 0, universe, rtnUnicast, []netlink.Attribute{
		{Type: rtaMultpath, Data: multipathHops(t, hop{2, addr("203.0.113.254")}, hop{5, addr("10.8.0.1")})}}))
	if err != nil {
		t.Fatal(err)
	}
	if n := networkOf([]route{r}, links, nil); !n.BareDefault || !slices.Equal(n.Multipath, []netip.Prefix{pfx("0.0.0.0/0")}) ||
		!slices.Equal(n.Gateways, []Gateway{{"lan0", addr("203.0.113.254")}}) || !slices.Equal(n.Refused, []netip.Addr{addr("10.8.0.1")}) {
		t.Errorf("a multipath default route with a hop through a tunnel: %+v", n)
	}
	// A far end is never a way out, even before a route leads through it or
	// when it is reached through the LAN too.
	r, _, err = parseRoute(routeMsg(t, afInet, 16, universe, rtnUnicast, []netlink.Attribute{
		{Type: rtaDst, Data: ipBytes("128.108.0.0")}, {Type: rtaGateway, Data: ipBytes("128.105.82.1")}, {Type: rtaOif, Data: oif(2)}}))
	if err != nil {
		t.Fatal(err)
	}
	if n := networkOf([]route{r}, links, ends); len(n.Gateways) != 0 {
		t.Errorf("a far end through the LAN is a gateway: %v", n.Gateways)
	}
}

func TestParseRouteHops(t *testing.T) {
	r, _, err := parseRoute(routeMsg(t, afInet, 16, 0, rtnUnicast, []netlink.Attribute{
		{Type: rtaDst, Data: ipBytes("128.104.0.0")},
		{Type: rtaMultpath, Data: multipathHops(t, hop{2, addr("203.0.113.254")}, hop{5, netip.Addr{}})}}))
	if err != nil || !slices.Equal(r.hops, []hop{{2, addr("203.0.113.254")}, {5, netip.Addr{}}}) || r.gateways() != 1 {
		t.Errorf("a multipath route: %+v, %v", r, err)
	}
	r, _, err = parseRoute(routeMsg(t, afInet, 16, 0, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("128.104.0.0")}, {Type: 30, Data: oif(7)}}))
	if err != nil || !slices.Equal(r.hops, []hop{{}}) {
		t.Errorf("a route over a nexthop object: %+v, %v", r, err)
	}
}

func TestParseLink(t *testing.T) {
	a, err := netlink.MarshalAttributes([]netlink.Attribute{{Type: 1, Data: []byte{1, 2, 3, 4, 5, 6}}, {Type: iflaIfname, Data: []byte("lan0\x00")}})
	if err != nil {
		t.Fatal(err)
	}
	msg := binary.NativeEndian.AppendUint32([]byte{0, 0, 1, 0}, 7) // family, pad, type; index
	msg = append(msg, make([]byte, 8)...)                          // flags, change
	binary.NativeEndian.PutUint32(msg[8:], iffPtP|0x1)
	index, l, err := parseLink(append(msg, a...))
	if index != 7 || l != (link{"lan0", iffPtP | 0x1}) || err != nil {
		t.Errorf("parseLink = %d, %+v, %v", index, l, err)
	}
	if _, _, err := parseLink(msg[:8]); err == nil {
		t.Error("a short message was read")
	}
}

func TestParseAddr(t *testing.T) {
	msg := func(family byte, local, address string) []byte {
		b := binary.NativeEndian.AppendUint32([]byte{family, 32, 0, 0}, 5)
		a, err := netlink.MarshalAttributes([]netlink.Attribute{{Type: ifaAddress, Data: ipBytes(address)}, {Type: ifaLocal, Data: ipBytes(local)}})
		if err != nil {
			t.Fatal(err)
		}
		return append(b, a...)
	}
	if e, ok, err := parseAddr(msg(afInet, "10.99.0.1", "128.105.82.1")); !ok || err != nil || e != (farEnd{5, addr("128.105.82.1")}) {
		t.Errorf("a point-to-point address: %v %v %v", e, ok, err)
	}
	if _, ok, err := parseAddr(msg(afInet, "203.0.113.1", "203.0.113.1")); ok || err != nil {
		t.Errorf("an address of a LAN: %v %v", ok, err)
	}
	if e, ok, err := parseAddr(msg(afInet6, "2001:db8:9::2", "2001:db8:9::1")); !ok || err != nil || e.addr != addr("2001:db8:9::1") {
		t.Errorf("an IPv6 point-to-point address: %v %v %v", e, ok, err)
	}
	if _, _, err := parseAddr([]byte{afInet}); err == nil {
		t.Error("a short message was read")
	}
}

func TestReadResolvers(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "missing")
	second := filepath.Join(dir, "resolv.conf")
	conf := "# comment\nnameserver 192.0.2.53\nnameserver 127.0.0.53\nnameserver ::1\nnameserver 2001:db8::1\n" +
		"nameserver 192.0.2.53\nnameserver 198.51.100.1%eth0\nnameserver\nsearch example.org\nnameserver 10.0.0.2 # x\n" +
		"nameserver fe80::1%eth0\nnameserver fe80::2\nnameserver ::ffff:192.0.2.9\nnameserver fd00::53\nnameserver 2001:db8::1\n"
	if err := os.WriteFile(second, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	got := ReadResolvers(first, second)
	if want := []netip.Addr{addr("10.0.0.2"), addr("192.0.2.53"), addr("2001:db8::1"), addr("fd00::53")}; !slices.Equal(got, want) {
		t.Errorf("ReadResolvers = %v, want %v", got, want)
	}
	if got := ReadResolvers(first); got != nil {
		t.Errorf("no file: %v", got)
	}
}
