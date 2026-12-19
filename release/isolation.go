package release

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

// Isolation keeps the containers on some of the release's networks, its zones,
// away from the host and its local networks. The host makes the rules itself.
//
// From a zone's bridge, nothing reaches the host, the IPv4 ranges 10/8,
// 172.16/12, 192.168/16, 100.64/10, 169.254/16, 127/8, 0/8, 192.0.0/24,
// 198.18/15, 224/4 and 240/4, the IPv6 ranges ::/96, ::ffff:0:0/96,
// ::ffff:0:0:0/96, 64:ff9b::/96, 64:ff9b:1::/48, 2001::/32, 2002::/16,
// fc00::/7, fe80::/10, fec0::/10 and ff00::/8, any
// network the host is directly on or reaches through a point-to-point
// interface, such as its VPNs' tunnels, or the host's gateways themselves,
// and nothing outside opens a connection into the bridge. Other networks are
// reached through the host's gateways, other than those through a
// point-to-point interface. A release cannot change that. Reach makes exceptions,
// within what the host's policy allows; Block adds to it.
//
// Over IPv6, the site's other networks, and a NAT64 prefix of its own, are
// refused only if Block lists them. Through DNS64, a Reach.Host resolves to
// addresses in 64:ff9b::/96, which are refused unless they lie in the
// open_nets of the host's policy or Pool is set. Without an IPv6
// gateway on the host, only the exceptions leave over IPv6. A gateway that
// is reached through a zone's bridge is not one of the host's gateways.
type Isolation struct {
	Zones []Zone `json:"zones"`
	Block *Block `json:"block,omitempty"`
	// Supersedes names nftables tables, as "inet NAME", that earlier releases
	// loaded for the same purpose and that the host deletes once nothing of
	// those releases runs. NAME starts with "htc_" or "chtc_".
	Supersedes []string `json:"supersedes,omitempty"`
}

// Zone is one network whose containers are isolated. The network must be one of
// the release's, with driver "bridge" and the option
// com.docker.network.bridge.name set to a name that starts with "htc-" or
// "chtc-".
type Zone struct {
	Name    string  `json:"name"`
	Network string  `json:"network"`
	Reach   []Reach `json:"reach,omitempty"`
}

// Reach is an exception: something containers in the zone may connect to.
// Exactly one of Resolvers, Host and Nets is set.
type Reach struct {
	// Resolvers allows DNS, TCP and UDP port 53, to the host's resolvers,
	// other than loopback and IPv6 link-local ones.
	Resolvers bool `json:"resolvers,omitempty"`
	// Host is a DNS name, not an address, that the host looks up (IPv4 and
	// IPv6).
	// Ports is then required. When the host makes the rules, an address the
	// name resolves to that lies in a blocked range is used only if it is
	// inside the open_nets of the host's policy, unless Pool is set.
	Host string `json:"host,omitempty"`
	// Pool marks Host as the pool's central manager. Ports must then be
	// exactly ["9618/tcp"], and its addresses are reachable on that port
	// wherever they are, on a network the host is on included. At most one
	// exception of a release is the pool.
	Pool bool `json:"pool,omitempty"`
	// Nets is a comma-separated list of IPv4 and IPv6 networks. Without Ports, every
	// port is allowed. Each must lie inside the open_nets of the host's
	// policy. If a template leaves no network, the exception is dropped.
	Nets string `json:"nets,omitempty"`
	// Ports are "N/tcp" or "N/udp".
	Ports []string `json:"ports,omitempty"`
}

// Block adds to what is never reached from a zone.
type Block struct {
	Nets  string   `json:"nets,omitempty"`  // as Reach.Nets
	Ports []string `json:"ports,omitempty"` // refused to every destination
}

// PoolPort is the one port on which a zone reaches the pool.
const PoolPort = "9618/tcp"

// bridgeOption is the Docker network option that names the bridge.
const bridgeOption = "com.docker.network.bridge.name"

// ownTable is the table that htc-zygote loads; no release may supersede it.
const ownTable = "inet htc_zygote"

var (
	// bridgeRE keeps zones to bridges named like the release's own, never one
	// such as docker0 or eth0.
	bridgeRE    = regexp.MustCompile(`^c?htc-[A-Za-z0-9_.-]+$`)
	labelRE     = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	numericRE   = regexp.MustCompile(`^([0-9]+|0[xX][0-9A-Fa-f]*)$`)
	supersedeRE = regexp.MustCompile(`^inet (htc|chtc)_[A-Za-z0-9_]{1,58}$`)
)

// Bridge is the name of the bridge of a zone's network, or "" if the release
// has no such network.
func (r *Release) Bridge(zone *Zone) string {
	for _, n := range r.Networks {
		if n.Name == zone.Network {
			return n.Options[bridgeOption]
		}
	}
	return ""
}

func (r *Release) validateIsolation() (errs []error) {
	iso := r.Isolation
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	names, networks := map[string]bool{}, map[string]bool{}
	others := map[string]int{} // bridge name: how many of the release's networks have it
	pools := 0
	for _, n := range r.Networks {
		if b := n.Options[bridgeOption]; b != "" {
			others[b]++
		}
	}
	for i := range iso.Zones {
		z := &iso.Zones[i]
		if !nameRE.MatchString(z.Name) || names[z.Name] {
			bad("zone name %q is malformed or repeated", z.Name)
		}
		names[z.Name] = true
		if networks[z.Network] {
			bad("zone %s: network %q is in another zone", z.Name, z.Network)
		}
		networks[z.Network] = true
		var n *Network
		for j := range r.Networks {
			if r.Networks[j].Name == z.Network {
				n = &r.Networks[j]
			}
		}
		switch bridge := r.Bridge(z); {
		case n == nil:
			bad("zone %s: network %q is not one of the release's", z.Name, z.Network)
		case n.Driver != "bridge":
			bad("zone %s: network %s has driver %s, not bridge", z.Name, n.Name, n.Driver)
		case !bridgeRE.MatchString(bridge) || len(bridge) > 15:
			bad("zone %s: network %s needs %s, starting with htc- or chtc-, of at most 15 letters, digits, '_', '.' or '-'",
				z.Name, n.Name, bridgeOption)
		case others[bridge] > 1:
			bad("zone %s: bridge %s is another network's too", z.Name, bridge)
		}
		for j, x := range z.Reach {
			for _, err := range r.validateReach(x) {
				bad("zone %s: reach %d: %w", z.Name, j+1, err)
			}
			if x.Pool {
				pools++
			}
		}
	}
	if pools > 1 {
		bad("%d exceptions are the pool; at most one may be", pools)
	}
	if b := iso.Block; b != nil {
		for _, err := range r.validateNets(b.Nets) {
			bad("block: %w", err)
		}
		for _, err := range checkPorts(b.Ports) {
			bad("block: %w", err)
		}
	}
	seen := map[string]bool{}
	for _, s := range iso.Supersedes {
		switch {
		case !supersedeRE.MatchString(s):
			bad("supersedes %q: not \"inet htc_...\" or \"inet chtc_...\"", s)
		case s == ownTable:
			bad("supersedes %q: that is htc-zygote's own", s)
		case seen[s]:
			bad("supersedes %q twice", s)
		}
		seen[s] = true
	}
	return errs
}

func (r *Release) validateReach(x Reach) (errs []error) {
	kinds := 0
	for _, set := range []bool{x.Resolvers, x.Host != "", x.Nets != ""} {
		if set {
			kinds++
		}
	}
	if kinds != 1 {
		return []error{errors.New("needs exactly one of resolvers, host and nets")}
	}
	if x.Pool && (x.Host == "" || len(x.Ports) != 1 || x.Ports[0] != PoolPort) {
		errs = append(errs, fmt.Errorf("the pool is a host on %s only", PoolPort))
	}
	switch {
	case x.Resolvers:
		if len(x.Ports) > 0 {
			errs = append(errs, errors.New("resolvers takes no ports"))
		}
	case x.Host != "":
		if len(x.Ports) == 0 {
			errs = append(errs, fmt.Errorf("host %s has no ports", x.Host))
		}
		errs = append(errs, r.checkTemplate(x.Host)...)
		if !varRE.MatchString(x.Host) {
			if err := checkHost(x.Host); err != nil {
				errs = append(errs, err)
			}
		}
	case varRE.MatchString(x.Nets):
		errs = append(errs, r.checkTemplate(x.Nets)...)
	default:
		if nets, err := ParseNets(x.Nets); err != nil {
			errs = append(errs, err)
		} else if len(nets) == 0 {
			errs = append(errs, fmt.Errorf("nets %q has no network", x.Nets))
		}
	}
	return append(errs, checkPorts(x.Ports)...)
}

// validateNets checks the variables of a template, or the networks of text
// without variables.
func (r *Release) validateNets(text string) []error {
	if varRE.MatchString(text) {
		return r.checkTemplate(text)
	}
	if _, err := ParseNets(text); err != nil {
		return []error{err}
	}
	return nil
}

// checkHost wants a DNS name of two labels or more, whose last label is not a
// number, decimal or hexadecimal, so that no spelling of an address passes.
func checkHost(host string) error {
	labels := strings.Split(host, ".")
	ok := len(host) <= 253 && len(labels) >= 2 && !numericRE.MatchString(labels[len(labels)-1])
	for _, l := range labels {
		ok = ok && labelRE.MatchString(l)
	}
	lower := strings.ToLower(host)
	if !ok || lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return fmt.Errorf("host %q is not a DNS name", host)
	}
	return nil
}

func checkPorts(ports []string) (errs []error) {
	for _, p := range ports {
		n, proto, _ := strings.Cut(p, "/")
		port, err := strconv.Atoi(n)
		if err != nil || strconv.Itoa(port) != n || port < 1 || port > 65535 || proto != "tcp" && proto != "udp" {
			errs = append(errs, fmt.Errorf("port %q is not N/tcp or N/udp with N from 1 to 65535", p))
		}
	}
	return errs
}

// ParseNets reads a comma-separated list of IPv4 and IPv6 networks, skipping
// empty items. An address without a length is a network of one address. Bits
// beyond the length are cleared. IPv4-mapped IPv6 networks and addresses with
// a zone are refused.
func ParseNets(text string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for item := range strings.SplitSeq(text, ",") {
		if item == "" {
			continue
		}
		var p netip.Prefix
		var err error
		if strings.Contains(item, "/") {
			p, err = netip.ParsePrefix(item)
		} else {
			var a netip.Addr
			if a, err = netip.ParseAddr(item); err == nil && a.Zone() == "" {
				p = netip.PrefixFrom(a, a.BitLen())
			}
		}
		if err != nil || !p.IsValid() || p.Addr().Is4In6() {
			return nil, fmt.Errorf("%q is not an IPv4 or IPv6 network", item)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// renderIsolation returns a copy with the templates filled in, and checks what
// they became.
func renderIsolation(iso *Isolation, fill func(string) string) (*Isolation, error) {
	var errs []error
	out := *iso
	out.Supersedes = append([]string(nil), iso.Supersedes...)
	out.Zones = make([]Zone, len(iso.Zones))
	for i, z := range iso.Zones {
		reach := make([]Reach, 0, len(z.Reach))
		for j, x := range z.Reach {
			x.Ports = append([]string(nil), x.Ports...)
			switch {
			case x.Host != "":
				x.Host = fill(x.Host)
				if err := checkHost(x.Host); err != nil {
					errs = append(errs, fmt.Errorf("zone %s: reach %d: %w", z.Name, j+1, err))
				}
			case x.Nets != "":
				x.Nets = fill(x.Nets)
				nets, err := ParseNets(x.Nets)
				if err != nil {
					errs = append(errs, fmt.Errorf("zone %s: reach %d: %w", z.Name, j+1, err))
				}
				if len(nets) == 0 {
					continue // it opens nothing
				}
			}
			reach = append(reach, x)
		}
		z.Reach = reach
		out.Zones[i] = z
	}
	if iso.Block != nil {
		b := *iso.Block
		b.Ports = append([]string(nil), b.Ports...)
		b.Nets = fill(b.Nets)
		if _, err := ParseNets(b.Nets); err != nil {
			errs = append(errs, fmt.Errorf("block: %w", err))
		}
		out.Block = &b
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("isolation: %w", err)
	}
	return &out, nil
}
