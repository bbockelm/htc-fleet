// Package isolation keeps containers on some bridges, the zones, away from the
// host and its local networks with one nftables table, inet htc_zygote.
//
// From a zone's bridge nothing reaches the host (any of its addresses, and the
// ports it publishes for containers), the IPv4 ranges 10/8, 172.16/12,
// 192.168/16, 100.64/10, 169.254/16, 127/8 and 224/4, the networks of Block,
// or anything over IPv6; and nothing outside opens a connection into the
// bridge. A packet leaves only when the route it takes leads to one of the
// host's gateways, so a network the host is directly on is refused, even one
// it joined a moment ago. Each zone has its exceptions (Reach), accepted
// before any of that but after the refusal of the host itself.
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
	// BlockNets are refused from every zone, beyond the fixed ranges.
	BlockNets []netip.Prefix
	// BlockPorts are refused to every destination.
	BlockPorts []Port
	// Resolvers are the host's IPv4 name servers, for Reach.Resolvers.
	Resolvers []netip.Addr
	// Network is the host's routes, as ReadNetwork gives them.
	Network Network
	// OpenNets bound Reach.Host: an address that a host name resolves to and
	// that lies in a refused range (Blocked) is used only inside one of these.
	// The pool's addresses are not bound by them.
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
	// Host is a name, for messages; Addrs are its IPv4 addresses.
	Host  string
	Addrs []netip.Addr
	// Pool marks Host as the pool's central manager, as the guard's pool
	// rule: Ports must be exactly PoolPort, and its addresses are used
	// wherever they are, outside OpenNets too. At most one exception of a
	// zone is the pool.
	Pool bool
	// Nets are IPv4 networks.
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

// Network is what the rules need of the host's IPv4 routes.
type Network struct {
	// Gateways are every gateway of every route, in every table.
	Gateways []netip.Addr
	// OnLink are the networks the host is directly on: unicast routes of
	// scope link without a gateway. The rules need no list of them; the
	// report names them.
	OnLink []netip.Prefix
	// BareDefault is a default route without a gateway, which no zone can use.
	BareDefault bool
}
