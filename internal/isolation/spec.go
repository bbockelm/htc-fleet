// Package isolation keeps containers on some bridges, the zones, away from the
// host and its local networks with one nftables table, inet htc_zygote.
//
// From a zone's bridge nothing reaches the host (any of its addresses, and the
// ports it publishes for containers), the IPv4 ranges 10/8, 172.16/12,
// 192.168/16, 100.64/10, 169.254/16, 127/8, 0/8, 192.0.0/24, 198.18/15, 224/4
// and 240/4, the IPv6 ranges fc00::/7, fe80::/10, fec0::/10 and ff00::/8 and
// those that embed IPv4
// addresses (::/96, ::ffff:0:0/96, ::ffff:0:0:0/96, 64:ff9b::/96,
// 64:ff9b:1::/48, 2002::/16 and 2001::/32), a network the host is directly
// on, even one it joined a moment ago, the networks of Block, or the host's
// gateways themselves, the far ends of its point-to-point addresses, or the
// networks its routes lead to through a point-to-point interface, such as a
// VPN's tunnel; and nothing outside opens a connection into the bridge. Over
// IPv6, other networks of the site, and a NAT64 prefix of its own, are
// refused only if Block has them. A packet leaves only when the route it
// takes leads to one of the host's gateways (an IPv4 gateway, or an IPv6 one
// through the interface it is on). Each way a route goes is judged by its
// interface: a gateway reached through a zone's bridge, a point-to-point
// interface or one the host does not list does not count, nor, for IPv4,
// does its address through any interface, nor does a far end. A network that
// a multipath route spreads over a point-to-point interface and another way
// is refused outright. Each zone has its exceptions (Reach),
// accepted before any of that but after the refusal of the host itself;
// without an IPv6 gateway, they are all that leaves over IPv6. The input
// hook takes IPv6 neighbour solicitations and advertisements with hop limit
// 255 from the bridges.
//
// Compile makes the rules from a Spec; Text prints them as nft reads them; on
// Linux, NFTables loads them in one transaction and tells whether the kernel
// has them, and Watch follows what can change them. A Keeper keeps them
// loaded.
package isolation

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// Spec is what the rules are made from: the zones, what the release blocks,
// and the host's resolvers and routes as they are now.
type Spec struct {
	Zones []Zone
	// BlockNets are refused from every zone, beyond the fixed ranges. IPv4
	// and IPv6.
	BlockNets []netip.Prefix
	// BlockPorts are refused to every destination.
	BlockPorts []Port
	// Resolvers are the host's name servers, for Reach.Resolvers. Loopback
	// and link-local addresses are left out.
	Resolvers []netip.Addr
	// Network is the host's routes, as ReadNetwork gives them.
	Network Network
	// OpenNets bound Reach.Host: an address that a host name resolves to and
	// that lies in a refused range (Blocked, Blocked6) is used only inside one
	// of these. The pool's addresses are not bound by them. IPv4 and IPv6.
	OpenNets []netip.Prefix
	// Supersede names tables, as "inet NAME", deleted in the transaction that
	// loads the rules.
	Supersede []string
}

// Zone is one group of bridges and what their containers may reach.
type Zone struct {
	// Name is the zone's label; it names the zone's chain.
	Name string
	// Bridges are interface names. A bridge that does not exist matches
	// nothing.
	Bridges []string
	Reach   []Reach
}

// Reach is an exception, accepted in order before the refusals. Exactly one
// of Resolvers, Host and Nets says what it opens.
type Reach struct {
	// Resolvers opens DNS, TCP and UDP port 53, to Spec.Resolvers. It takes
	// no ports.
	Resolvers bool
	// Host is a name, for messages; Addrs are its IPv4 and IPv6 addresses.
	Host  string
	Addrs []netip.Addr
	// Pool marks Host as the pool's central manager, as the guard's pool
	// rule: Ports must be exactly PoolPort, and its addresses are used
	// wherever they are, outside OpenNets too. At most one exception of a
	// zone is the pool.
	Pool bool
	// Nets are IPv4 and IPv6 networks.
	Nets []netip.Prefix
	// Ports limit the exception; without them every port is open.
	Ports []Port
}

// PoolPort is the one port on which a zone reaches the pool.
var PoolPort = Port{Proto: "tcp", Number: 9618}

// Port is a TCP or UDP port.
type Port struct {
	Proto  string // "tcp" or "udp"
	Number uint16
}

func (p Port) String() string { return fmt.Sprintf("%d/%s", p.Number, p.Proto) }

// ParsePort reads "N/tcp" or "N/udp".
func ParsePort(s string) (Port, error) {
	n, proto, _ := strings.Cut(s, "/")
	number, err := strconv.ParseUint(n, 10, 16)
	if err != nil || number == 0 || strconv.FormatUint(number, 10) != n || proto != "tcp" && proto != "udp" {
		return Port{}, fmt.Errorf("port %q is not N/tcp or N/udp with N from 1 to 65535", s)
	}
	return Port{Proto: proto, Number: uint16(number)}, nil
}

// ParsePorts reads a list of ports.
func ParsePorts(list []string) ([]Port, error) {
	out := make([]Port, 0, len(list))
	for _, s := range list {
		p, err := ParsePort(s)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// Network is what the rules need of the host's routes.
type Network struct {
	// Gateways are the IPv4 gateways of every route, in every table, that a
	// zone may leave through, with the interface each is reached through.
	// None is reached through a point-to-point interface, such as a VPN's
	// tunnel, or one the host does not list, nor is any reached through one
	// of those too, nor is any a far end of a point-to-point address.
	Gateways []Gateway
	// Gateways6 are the IPv6 gateways of every route, in every table, that a
	// zone may leave through, with the interface each is reached through,
	// other than a point-to-point one or one the host does not list.
	Gateways6 []Gateway
	// Refused are the gateways, IPv4 and IPv6, reached through a
	// point-to-point interface or one the host does not list, and the far
	// ends of point-to-point addresses. They are refused, and are never a
	// way out.
	Refused []netip.Addr
	// PointToPoint are the names of the point-to-point interfaces, other
	// than loopback, that a unicast route leads through, other than to the
	// interface's far end alone. The report names them.
	PointToPoint []string
	// Tunnelled are the networks, IPv4 and IPv6, that unicast routes lead to
	// through a point-to-point interface or one the host does not list. The
	// rules need no list of them; the report names them.
	Tunnelled []netip.Prefix
	// Multipath are those of Tunnelled whose routes also go other ways,
	// which the rules refuse outright.
	Multipath []netip.Prefix
	// OnLink are the networks the host is directly on, IPv4 and IPv6:
	// unicast routes without a gateway through interfaces that the host
	// lists and that are not point-to-point, of scope link for IPv4, and
	// other than link-local and multicast ones for IPv6. The rules need no
	// list of them; the report names them.
	OnLink []netip.Prefix
	// BareDefault is a default route, IPv4 or IPv6, without a gateway or
	// through a point-to-point interface or one the host does not list,
	// which no zone can use.
	BareDefault bool
}

// Gateway is a gateway and the interface it is reached through. An IPv6
// gateway's address is often link-local, the same on every network.
type Gateway struct {
	Interface string
	Addr      netip.Addr
}

// String gives "ADDRESS%INTERFACE".
func (g Gateway) String() string { return g.Addr.WithZone(g.Interface).String() }
