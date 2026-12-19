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
func routeMsg(t testing.TB, family, dstLen, scope, kind uint8, attrs []netlink.Attribute) []byte {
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
func multipath(t testing.TB, gateways ...string) []byte {
	t.Helper()
	var out []byte
	for i, g := range gateways {
		a, err := netlink.MarshalAttributes([]netlink.Attribute{{Type: rtaGateway, Data: ipBytes(g)}})
		if err != nil {
			t.Fatal(err)
		}
		hop := binary.NativeEndian.AppendUint16(nil, uint16(rtnhLen+len(a))) // #nosec G115 -- a few bytes
		hop = append(hop, 0, 0)                                              // flags, hops
		hop = binary.NativeEndian.AppendUint32(hop, uint32(i+2))             // #nosec G115 -- ifindex
		out = append(out, append(hop, a...)...)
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
		routeMsg(t, afInet, 24, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("203.0.113.0")}}),
		// 172.30.0.0/24 dev chtc-jobs0, with the host bits set
		routeMsg(t, afInet, 24, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("172.30.0.9")}}),
		// 10.9.0.0/16 over 203.0.113.2 on lan0 and 203.0.113.3 on eth1
		routeMsg(t, afInet, 16, universe, rtnUnicast, []netlink.Attribute{
			{Type: rtaDst, Data: ipBytes("10.9.0.0")},
			{Type: rtaMultpath, Data: multipath(t, "203.0.113.2", "203.0.113.3")},
		}),
		// local 203.0.113.1 dev lan0 table local scope host: not on-link
		routeMsg(t, afInet, 32, host, 2, []netlink.Attribute{{Type: rtaDst, Data: ipBytes("203.0.113.1")}}),
		// default dev ppp0 scope link: no gateway
		routeMsg(t, afInet, 0, scopeLink, rtnUnicast, nil),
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
	n := networkOf(routes, map[int32]string{2: "lan0", 3: "eth1"})
	if want := []Gateway{{"lan0", addr("203.0.113.2")}, {"eth1", addr("203.0.113.3")}, {"lan0", addr("203.0.113.254")}}; !slices.Equal(n.Gateways, want) {
		t.Errorf("Gateways = %v, want %v", n.Gateways, want)
	}
	if want := []Gateway{{"lan0", addr("fe80::1")}, {"lan0", addr("fe80::2")}, {"eth1", addr("fe80::3")}}; !slices.Equal(n.Gateways6, want) {
		t.Errorf("Gateways6 = %v, want %v", n.Gateways6, want)
	}
	if want := []netip.Prefix{pfx("172.30.0.0/24"), pfx("203.0.113.0/24"), pfx("2001:db8:1::/64")}; !slices.Equal(n.OnLink, want) {
		t.Errorf("OnLink = %v, want %v", n.OnLink, want)
	}
	if !n.BareDefault {
		t.Error("the default route without a gateway is not seen")
	}
	// An IPv6 default route without a gateway
	r, _, err := parseRoute(routeMsg(t, afInet6, 0, universe, rtnUnicast, []netlink.Attribute{{Type: rtaOif, Data: oif(2)}}))
	if err != nil {
		t.Fatal(err)
	}
	if n := networkOf([]route{r}, nil); !n.BareDefault || len(n.OnLink) != 0 {
		t.Errorf("an IPv6 default route without a gateway: %+v", n)
	}
}

func TestParseLink(t *testing.T) {
	a, err := netlink.MarshalAttributes([]netlink.Attribute{{Type: 1, Data: []byte{1, 2, 3, 4, 5, 6}}, {Type: iflaIfname, Data: []byte("lan0\x00")}})
	if err != nil {
		t.Fatal(err)
	}
	msg := binary.NativeEndian.AppendUint32([]byte{0, 0, 1, 0}, 7) // family, pad, type; index
	msg = append(msg, make([]byte, 8)...)                          // flags, change
	index, name, err := parseLink(append(msg, a...))
	if index != 7 || name != "lan0" || err != nil {
		t.Errorf("parseLink = %d, %q, %v", index, name, err)
	}
	if _, _, err := parseLink(msg[:8]); err == nil {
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
