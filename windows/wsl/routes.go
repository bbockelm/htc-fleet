package wsl

import (
	"net/netip"
	"slices"
	"strings"
)

// A Route is one of Windows' IPv4 routes.
type Route struct {
	Prefix   netip.Prefix
	NextHop  netip.Addr // unspecified for a network Windows is directly on
	Metric   uint32     // the route's metric plus its interface's
	Hardware bool       // its interface is a hardware interface
	Up       bool       // its interface is up
}

// Host is Windows' side of the network, as the link writes it to
// /run/htc-wsl/host.
type Host struct {
	Addresses      []netip.Addr
	Nets           []netip.Prefix
	DefaultRouteOK bool
	Mode           string // the WSL networking mode, "nat" if all is as expected
}

// fixed are networks that guard refuses anyway, and that need not be listed.
var fixed = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
}

// HostFrom works out what jobs may not reach from Windows' routes and its
// addresses. Every route that is not a default route is one of Windows'
// networks. The best default route must leave through a hardware interface:
// one through a VPN's adapter, or none, makes DefaultRouteOK false.
func HostFrom(routes []Route, addrs []netip.Addr, mode string) Host {
	h := Host{Mode: mode}
	seen := map[netip.Prefix]bool{}
	var best *Route
	for i := range routes {
		r := &routes[i]
		if !r.Prefix.Addr().Is4() || !r.Up {
			continue
		}
		if r.Prefix.Bits() == 0 {
			if best == nil || r.Metric < best.Metric || r.Metric == best.Metric && !r.Hardware {
				best = r
			}
			continue
		}
		p := r.Prefix.Masked()
		if covered(p) || seen[p] {
			continue
		}
		seen[p] = true
		h.Nets = append(h.Nets, p)
	}
	for _, a := range addrs {
		if a.Is4() && !a.IsLoopback() && !slices.Contains(h.Addresses, a) {
			h.Addresses = append(h.Addresses, a)
		}
	}
	slices.SortFunc(h.Nets, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr())*64 + a.Bits() - b.Bits() })
	slices.SortFunc(h.Addresses, netip.Addr.Compare)
	h.DefaultRouteOK = best != nil && best.Hardware && best.NextHop.IsValid() && !best.NextHop.IsUnspecified()
	return h
}

func covered(p netip.Prefix) bool {
	for _, f := range fixed {
		if f.Bits() <= p.Bits() && f.Contains(p.Addr()) {
			return true
		}
	}
	return false
}

// Report is the host as the report that the link writes.
func (h Host) Report() *Report {
	addrs := make([]string, 0, len(h.Addresses))
	for _, a := range h.Addresses {
		addrs = append(addrs, a.String())
	}
	nets := make([]string, 0, len(h.Nets))
	for _, n := range h.Nets {
		nets = append(nets, n.String())
	}
	return NewReport(KindHost).
		Set("HostAddresses", strings.Join(addrs, ", ")).
		Set("HostNets", strings.Join(nets, ", ")).
		Set("DefaultRouteOK", titleBool(h.DefaultRouteOK)).
		Set("NetworkingMode", h.Mode)
}
