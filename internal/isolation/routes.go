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
	iffLoopback = 0x8
	iffPtP      = 0x10 // IFF_POINTOPOINT
	ifaddrLen   = 8
	ifaAddress  = 1
	ifaLocal    = 2
)

// farEnd is the far end of a point-to-point address: its IFA_ADDRESS where
// that is not its IFA_LOCAL.
type farEnd struct {
	ifindex int32
	addr    netip.Addr
}

// route is what the rules need of one route.
type route struct {
	dst   netip.Prefix
	kind  uint8 // RTN_*
	scope uint8
	// hops are the ways it goes, one or, for a multipath route, more. A route
	// over a nexthop object, as the kernel gives it without
	// nexthop_compat_mode, names no interface: its one hop has index 0.
	hops []hop
}

// gateways counts the hops with a gateway.
func (r route) gateways() int {
	n := 0
	for _, h := range r.hops {
		if h.addr.IsValid() {
			n++
		}
	}
	return n
}

// link is what the rules need of one interface.
type link struct {
	name  string
	flags uint32 // IFF_*
}

// pointToPoint is whether an interface is point-to-point, such as a VPN's
// tunnel, and not loopback.
func (l link) pointToPoint() bool {
	return l.flags&iffPtP != 0 && l.flags&iffLoopback == 0
}

// hop is the index of an interface a route goes through, and its gateway
// there, if it has one.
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
			r.hops = append(r.hops, nexthops(v, zero)...)
		}
	}
	if len(r.hops) == 0 {
		r.hops = []hop{{oif, gateway}}
	}
	return r, true, ad.Err()
}

// familyAddr reads an address of zero's family.
func familyAddr(b []byte, zero netip.Addr) (netip.Addr, bool) {
	a, ok := netip.AddrFromSlice(b)
	return a, ok && a.BitLen() == zero.BitLen()
}

// nexthops reads the hops of RTA_MULTIPATH: rtnexthop structures, each
// followed by its attributes.
func nexthops(b []byte, zero netip.Addr) (out []hop) {
	for len(b) >= rtnhLen {
		n := int(binary.NativeEndian.Uint16(b))
		if n < rtnhLen || n > len(b) {
			break
		}
		h := hop{ifindex: int32(binary.NativeEndian.Uint32(b[4:]))} // #nosec G115 -- an interface index
		if ad, err := netlink.NewAttributeDecoder(b[rtnhLen:n]); err == nil {
			for ad.Next() {
				if a, ok := familyAddr(ad.Bytes(), zero); ad.Type() == rtaGateway && ok {
					h.addr = a
				}
			}
		}
		out = append(out, h)
		b = b[min(len(b), (n+3)&^3):]
	}
	return out
}

// parseLink reads an RTM_NEWLINK message's payload: the interface's index,
// name and flags.
func parseLink(b []byte) (int32, link, error) {
	if len(b) < ifinfoLen {
		return 0, link{}, errors.New("a link message is too short")
	}
	index := int32(binary.NativeEndian.Uint32(b[4:])) // #nosec G115 -- an interface index
	l := link{flags: binary.NativeEndian.Uint32(b[8:])}
	ad, err := netlink.NewAttributeDecoder(b[ifinfoLen:])
	if err != nil {
		return 0, link{}, err
	}
	for ad.Next() {
		if ad.Type() == iflaIfname {
			l.name, _, _ = strings.Cut(ad.String(), "\x00")
		}
	}
	return index, l, ad.Err()
}

// parseAddr reads an RTM_NEWADDR message's payload: the far end of a
// point-to-point address, if it is one.
func parseAddr(b []byte) (farEnd, bool, error) {
	if len(b) < ifaddrLen {
		return farEnd{}, false, errors.New("an address message is too short")
	}
	var zero netip.Addr
	switch b[0] {
	case afInet:
		zero = netip.IPv4Unspecified()
	case afInet6:
		zero = netip.IPv6Unspecified()
	default:
		return farEnd{}, false, nil
	}
	index := int32(binary.NativeEndian.Uint32(b[4:])) // #nosec G115 -- an interface index
	ad, err := netlink.NewAttributeDecoder(b[ifaddrLen:])
	if err != nil {
		return farEnd{}, false, err
	}
	var address, local netip.Addr
	for ad.Next() {
		a, ok := familyAddr(ad.Bytes(), zero)
		switch {
		case !ok:
		case ad.Type() == ifaAddress:
			address = a
		case ad.Type() == ifaLocal:
			local = a
		}
	}
	if err := ad.Err(); err != nil {
		return farEnd{}, false, err
	}
	return farEnd{index, address}, address.IsValid() && local.IsValid() && address != local, nil
}

// networkOf works out what the rules need of the host's routes, interfaces
// and the far ends of its point-to-point addresses. links are the interfaces
// by index. Each way a route goes is judged by its interface: one that is
// point-to-point, such as a VPN's tunnel, or that is not in links, is a
// tunnel. A gateway through a tunnel is never a next hop, nor, for IPv4, is
// its address through any interface, nor is a far end; they are refused.
// Routes through a tunnel lead to Tunnelled, those that also go another way
// to Multipath too, and none to a network the host is on. A route to a far end
// alone, or to link-local or multicast addresses, does not count as leading
// through a tunnel. An IPv6 gateway on an interface without a name is left
// out.
func networkOf(routes []route, links map[int32]link, ends []farEnd) Network {
	var n Network
	tunnel := func(index int32) bool {
		l, ok := links[index]
		return !ok || l.pointToPoint()
	}
	isEnd, through := map[netip.Addr]bool{}, map[netip.Addr]bool{}
	for _, e := range ends {
		isEnd[e.addr] = true
		n.Refused = append(n.Refused, e.addr)
	}
	var gateways, gateways6 []Gateway
	for _, r := range routes {
		v4 := r.dst.Addr().Is4()
		var names []string
		tunnelled := false
		for _, h := range r.hops {
			t := tunnel(h.ifindex)
			if t {
				tunnelled = true
				if l, ok := links[h.ifindex]; ok {
					names = append(names, l.name)
				}
			}
			name := links[h.ifindex].name
			switch {
			case !h.addr.IsValid():
			case t:
				through[h.addr] = true
				n.Refused = append(n.Refused, h.addr)
			case v4:
				gateways = append(gateways, Gateway{Interface: name, Addr: h.addr})
			case name != "":
				gateways6 = append(gateways6, Gateway{Interface: name, Addr: h.addr})
			}
		}
		if r.kind != rtnUnicast {
			continue
		}
		if tunnelled {
			n.tunnelled(r, names, isEnd)
			continue
		}
		// IPv4 marks the routes to the networks it is on with scope link;
		// IPv6 does not.
		if r.gateways() > 0 || v4 && r.scope != scopeLink {
			continue
		}
		switch a := r.dst.Addr(); {
		case r.dst.Bits() == 0:
			n.BareDefault = true
		case v4 || !a.IsLinkLocalUnicast() && !a.IsMulticast():
			n.OnLink = append(n.OnLink, r.dst)
		}
	}
	n.Gateways = uniqueGateways4(slices.DeleteFunc(gateways, func(g Gateway) bool { return through[g.Addr] || isEnd[g.Addr] }))
	n.Gateways6 = uniqueGateways(gateways6)
	slices.SortFunc(n.Refused, netip.Addr.Compare)
	n.Refused = slices.Compact(n.Refused)
	slices.Sort(n.PointToPoint)
	n.PointToPoint = slices.Compact(n.PointToPoint)
	for _, list := range []*[]netip.Prefix{&n.OnLink, &n.Tunnelled, &n.Multipath} {
		slices.SortFunc(*list, comparePrefix)
		*list = slices.Compact(*list)
	}
	return n
}

// tunnelled notes a unicast route that goes through a tunnel, by the names
// of the point-to-point interfaces it goes through.
func (n *Network) tunnelled(r route, names []string, isEnd map[netip.Addr]bool) {
	if r.dst.Bits() == 0 {
		n.BareDefault = true
	}
	a := r.dst.Addr()
	if a.IsLinkLocalUnicast() || a.IsMulticast() || r.dst.IsSingleIP() && isEnd[a] {
		return
	}
	n.PointToPoint = append(n.PointToPoint, names...)
	n.Tunnelled = append(n.Tunnelled, r.dst)
	if len(r.hops) > 1 {
		n.Multipath = append(n.Multipath, r.dst)
	}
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
