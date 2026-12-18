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

func ip4(s string) []byte { return addr(s).AsSlice() }

// multipath makes RTA_MULTIPATH with a gateway on each hop.
func multipath(t *testing.T, gateways ...string) []byte {
	t.Helper()
	var out []byte
	for _, g := range gateways {
		a, err := netlink.MarshalAttributes([]netlink.Attribute{{Type: rtaGateway, Data: ip4(g)}})
		if err != nil {
			t.Fatal(err)
		}
		hop := binary.NativeEndian.AppendUint16(nil, uint16(rtnhLen+len(a))) // #nosec G115 -- a few bytes
		hop = append(hop, 0, 0, 2, 0, 0, 0)                                  // flags, hops, ifindex
		out = append(out, append(hop, a...)...)
	}
	return out
}

func TestNetworkOf(t *testing.T) {
	const universe, host = 0, 254
	msgs := [][]byte{
		// default via 203.0.113.254
		routeMsg(t, afInet, 0, universe, rtnUnicast, []netlink.Attribute{{Type: rtaGateway, Data: ip4("203.0.113.254")}}),
		// 203.0.113.0/24 dev lan0 scope link
		routeMsg(t, afInet, 24, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ip4("203.0.113.0")}}),
		// 172.30.0.0/24 dev chtc-jobs0, with the host bits set
		routeMsg(t, afInet, 24, scopeLink, rtnUnicast, []netlink.Attribute{{Type: rtaDst, Data: ip4("172.30.0.9")}}),
		// 10.9.0.0/16 over two gateways
		routeMsg(t, afInet, 16, universe, rtnUnicast, []netlink.Attribute{
			{Type: rtaDst, Data: ip4("10.9.0.0")},
			{Type: rtaMultpath, Data: multipath(t, "203.0.113.2", "203.0.113.3")},
		}),
		// local 203.0.113.1 dev lan0 table local scope host: not on-link
		routeMsg(t, afInet, 32, host, 2, []netlink.Attribute{{Type: rtaDst, Data: ip4("203.0.113.1")}}),
		// default dev ppp0 scope link: no gateway
		routeMsg(t, afInet, 0, scopeLink, rtnUnicast, nil),
	}
	var routes []route
	for _, m := range msgs {
		r, ok, err := parseRoute(m)
		if err != nil || !ok {
			t.Fatalf("parseRoute: %v, %v", ok, err)
		}
		routes = append(routes, r)
	}
	if _, ok, err := parseRoute(routeMsg(t, 10, 64, scopeLink, rtnUnicast, nil)); ok || err != nil {
		t.Errorf("an IPv6 route: %v, %v", ok, err)
	}
	if _, _, err := parseRoute([]byte{afInet}); err == nil {
		t.Error("a short message was read")
	}
	n := networkOf(routes)
	if want := []netip.Addr{addr("203.0.113.2"), addr("203.0.113.3"), addr("203.0.113.254")}; !slices.Equal(n.Gateways, want) {
		t.Errorf("Gateways = %v, want %v", n.Gateways, want)
	}
	if want := []netip.Prefix{pfx("172.30.0.0/24"), pfx("203.0.113.0/24")}; !slices.Equal(n.OnLink, want) {
		t.Errorf("OnLink = %v, want %v", n.OnLink, want)
	}
	if !n.BareDefault {
		t.Error("the default route without a gateway is not seen")
	}
}

func TestReadResolvers(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "missing")
	second := filepath.Join(dir, "resolv.conf")
	conf := "# comment\nnameserver 192.0.2.53\nnameserver 127.0.0.53\nnameserver ::1\nnameserver 2001:db8::1\n" +
		"nameserver 192.0.2.53\nnameserver 198.51.100.1%eth0\nnameserver\nsearch example.org\nnameserver 10.0.0.2 # x\n"
	if err := os.WriteFile(second, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	got := ReadResolvers(first, second)
	if want := []netip.Addr{addr("10.0.0.2"), addr("192.0.2.53")}; !slices.Equal(got, want) {
		t.Errorf("ReadResolvers = %v, want %v", got, want)
	}
	if got := ReadResolvers(first); got != nil {
		t.Errorf("no file: %v", got)
	}
}
