package isolation

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/mdlayher/netlink"
)

// From linux/rtnetlink.h and linux/if_link.h; the numbers are the kernel's,
// so that this builds everywhere.
const (
	afInet      = 2
	afInet6     = 10
	rtaDst      = 1
	rtaOif      = 4
	rtaGateway  = 5
	rtaMultpath = 9
	rtnUnicast  = 1
	scopeLink   = 253
	rtmsgLen    = 12
	rtnhLen     = 8
	ifinfoLen   = 16
	iflaIfname  = 3
)

// route is what the rules need of one route.
type route struct {
	dst      netip.Prefix
	kind     uint8 // RTN_*
	scope    uint8
	gateways []hop
}

// hop is a gateway and the index of the interface it is reached through.
type hop struct {
	ifindex int32
	addr    netip.Addr
}

// parseRoute reads an RTM_NEWROUTE message's payload. It is false for a route
// of another family than IPv4 and IPv6.
func parseRoute(b []byte) (route, bool, error) {
	if len(b) < rtmsgLen {
		return route{}, false, errors.New("a route message is too short")
	}
	var zero netip.Addr
	switch b[0] {
	case afInet:
		zero = netip.IPv4Unspecified()
	case afInet6:
		zero = netip.IPv6Unspecified()
	default:
		return route{}, false, nil
	}
	r := route{kind: b[7], scope: b[6], dst: netip.PrefixFrom(zero, 0)}
	dstLen := int(b[1])
	ad, err := netlink.NewAttributeDecoder(b[rtmsgLen:])
	if err != nil {
		return route{}, false, err
	}
	var gateway netip.Addr
	var oif int32
	for ad.Next() {
		v := ad.Bytes()
		switch ad.Type() {
		case rtaDst:
			if a, ok := familyAddr(v, zero); ok && dstLen <= a.BitLen() {
				r.dst = netip.PrefixFrom(a, dstLen).Masked()
			}
		case rtaOif:
			if len(v) == 4 {
				oif = int32(binary.NativeEndian.Uint32(v)) // #nosec G115 -- an interface index
			}
		case rtaGateway:
			if a, ok := familyAddr(v, zero); ok {
				gateway = a
			}
		case rtaMultpath:
			r.gateways = append(r.gateways, nexthops(v, zero)...)
		}
	}
	if gateway.IsValid() {
		r.gateways = append([]hop{{oif, gateway}}, r.gateways...)
	}
	return r, true, ad.Err()
}

// familyAddr reads an address of zero's family.
func familyAddr(b []byte, zero netip.Addr) (netip.Addr, bool) {
	a, ok := netip.AddrFromSlice(b)
	return a, ok && a.BitLen() == zero.BitLen()
}

// nexthops reads the gateways of RTA_MULTIPATH: rtnexthop structures, each
// followed by its attributes.
func nexthops(b []byte, zero netip.Addr) (out []hop) {
	for len(b) >= rtnhLen {
		n := int(binary.NativeEndian.Uint16(b))
		if n < rtnhLen || n > len(b) {
			break
		}
		ifindex := int32(binary.NativeEndian.Uint32(b[4:])) // #nosec G115 -- an interface index
		if ad, err := netlink.NewAttributeDecoder(b[rtnhLen:n]); err == nil {
			for ad.Next() {
				if a, ok := familyAddr(ad.Bytes(), zero); ad.Type() == rtaGateway && ok {
					out = append(out, hop{ifindex, a})
				}
			}
		}
		b = b[min(len(b), (n+3)&^3):]
	}
	return out
}

// parseLink reads an RTM_NEWLINK message's payload: the interface's index and
// name.
func parseLink(b []byte) (int32, string, error) {
	if len(b) < ifinfoLen {
		return 0, "", errors.New("a link message is too short")
	}
	index := int32(binary.NativeEndian.Uint32(b[4:])) // #nosec G115 -- an interface index
	ad, err := netlink.NewAttributeDecoder(b[ifinfoLen:])
	if err != nil {
		return 0, "", err
	}
	var name string
	for ad.Next() {
		if ad.Type() == iflaIfname {
			name, _, _ = strings.Cut(ad.String(), "\x00")
		}
	}
	return index, name, ad.Err()
}

// networkOf works out the gateways, the networks the host is directly on and
// whether a default route has no gateway. names are the interfaces' names by
// index; an IPv6 gateway on an interface without one is left out.
func networkOf(routes []route, names map[int32]string) Network {
	var n Network
	for _, r := range routes {
		v4 := r.dst.Addr().Is4()
		for _, g := range r.gateways {
			switch {
			case v4:
				n.Gateways = append(n.Gateways, Gateway{Interface: names[g.ifindex], Addr: g.addr})
			case names[g.ifindex] != "":
				n.Gateways6 = append(n.Gateways6, Gateway{Interface: names[g.ifindex], Addr: g.addr})
			}
		}
		// IPv4 marks the routes to the networks it is on with scope link;
		// IPv6 does not.
		if r.kind != rtnUnicast || len(r.gateways) > 0 || v4 && r.scope != scopeLink {
			continue
		}
		switch a := r.dst.Addr(); {
		case r.dst.Bits() == 0:
			n.BareDefault = true
		case v4 || !a.IsLinkLocalUnicast() && !a.IsMulticast():
			n.OnLink = append(n.OnLink, r.dst)
		}
	}
	n.Gateways = uniqueGateways4(n.Gateways)
	n.Gateways6 = uniqueGateways(n.Gateways6)
	slices.SortFunc(n.OnLink, comparePrefix)
	n.OnLink = slices.Compact(n.OnLink)
	return n
}

// ResolvConfs are where ReadResolvers looks, in order: the first that can be
// read is used.
var ResolvConfs = []string{"/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"}

// ReadResolvers gives the host's own name servers, IPv4 and then IPv6, to
// which Docker sends the containers' lookups, from the first of the files
// that can be read. Loopback addresses are left out, and so are IPv6
// link-local ones.
func ReadResolvers(paths ...string) []netip.Addr {
	for _, p := range paths {
		data, err := os.ReadFile(p) // #nosec G304 -- the caller's paths
		if err == nil {
			return parseResolvConf(data)
		}
	}
	return nil
}

func parseResolvConf(data []byte) []netip.Addr {
	var out []netip.Addr
	s := bufio.NewScanner(bytes.NewReader(data))
	for s.Scan() {
		words := strings.Fields(s.Text())
		if len(words) < 2 || words[0] != "nameserver" {
			continue
		}
		if a, err := netip.ParseAddr(words[1]); err == nil && (a.Is4() && !a.IsLoopback() || resolver6(a)) {
			out = append(out, a)
		}
	}
	return append(uniqueAddrs(out), uniqueAddrs6(out)...)
}
