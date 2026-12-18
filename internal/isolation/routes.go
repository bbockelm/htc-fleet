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

// From linux/rtnetlink.h; the numbers are the kernel's, so that this builds
// everywhere.
const (
	afInet      = 2
	rtaDst      = 1
	rtaGateway  = 5
	rtaMultpath = 9
	rtnUnicast  = 1
	scopeLink   = 253
	rtmsgLen    = 12
	rtnhLen     = 8
)

// route is what the rules need of one route.
type route struct {
	dst      netip.Prefix
	kind     uint8 // RTN_*
	scope    uint8
	gateways []netip.Addr
}

// parseRoute reads an RTM_NEWROUTE message's payload. It is false for a route
// of another family than IPv4, which a kernel without IPv6 may send when
// asked for IPv4 only.
func parseRoute(b []byte) (route, bool, error) {
	if len(b) < rtmsgLen {
		return route{}, false, errors.New("a route message is too short")
	}
	if b[0] != afInet {
		return route{}, false, nil
	}
	r := route{kind: b[7], scope: b[6], dst: netip.PrefixFrom(netip.IPv4Unspecified(), 0)}
	dstLen := int(b[1])
	ad, err := netlink.NewAttributeDecoder(b[rtmsgLen:])
	if err != nil {
		return route{}, false, err
	}
	for ad.Next() {
		v := ad.Bytes()
		switch ad.Type() {
		case rtaDst:
			if a, ok := netip.AddrFromSlice(v); ok && a.Is4() && dstLen <= 32 {
				r.dst = netip.PrefixFrom(a, dstLen).Masked()
			}
		case rtaGateway:
			if a, ok := netip.AddrFromSlice(v); ok && a.Is4() {
				r.gateways = append(r.gateways, a)
			}
		case rtaMultpath:
			r.gateways = append(r.gateways, nexthops(v)...)
		}
	}
	return r, true, ad.Err()
}

// nexthops reads the gateways of RTA_MULTIPATH: rtnexthop structures, each
// followed by its attributes.
func nexthops(b []byte) (out []netip.Addr) {
	for len(b) >= rtnhLen {
		n := int(binary.NativeEndian.Uint16(b))
		if n < rtnhLen || n > len(b) {
			break
		}
		if ad, err := netlink.NewAttributeDecoder(b[rtnhLen:n]); err == nil {
			for ad.Next() {
				if a, ok := netip.AddrFromSlice(ad.Bytes()); ad.Type() == rtaGateway && ok && a.Is4() {
					out = append(out, a)
				}
			}
		}
		b = b[min(len(b), (n+3)&^3):]
	}
	return out
}

// networkOf works out the gateways, the networks the host is directly on and
// whether a default route has no gateway.
func networkOf(routes []route) Network {
	var n Network
	for _, r := range routes {
		n.Gateways = append(n.Gateways, r.gateways...)
		if r.kind == rtnUnicast && r.scope == scopeLink && len(r.gateways) == 0 {
			if r.dst.Bits() > 0 {
				n.OnLink = append(n.OnLink, r.dst)
			} else {
				n.BareDefault = true
			}
		}
	}
	n.Gateways = uniqueAddrs(n.Gateways)
	slices.SortFunc(n.OnLink, comparePrefix)
	n.OnLink = slices.Compact(n.OnLink)
	return n
}

// ResolvConfs are where ReadResolvers looks, in order: the first that can be
// read is used.
var ResolvConfs = []string{"/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"}

// ReadResolvers gives the host's own IPv4 name servers, to which Docker sends
// the containers' lookups, from the first of the files that can be read.
// Loopback addresses are left out: a container cannot reach them.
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
		if a, err := netip.ParseAddr(words[1]); err == nil && a.Is4() && !a.IsLoopback() {
			out = append(out, a)
		}
	}
	return uniqueAddrs(out)
}
