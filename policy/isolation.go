package policy

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/htcondor/htc-fleet/release"
)

// Isolation is what the administrator asks of a release's isolation.
type Isolation struct {
	// Required refuses a release without isolation, with a network outside its
	// zones, or with a component on Docker's own bridge network or the
	// machine's. It covers the release's own networks, not the containers that
	// a component with the Docker socket starts.
	Required bool `json:"required,omitempty"`
	// OpenNets are the IPv4 and IPv6 networks that a zone may be opened to,
	// IPv6 ones in their shortest, lower-case form. Every
	// network a release's zones reach must lie inside one of them, and so must
	// an address in a blocked range that a zone's host resolves to, unless
	// that host is the pool (9618/tcp only).
	OpenNets []string `json:"open_nets,omitempty"`
}

func (p *Isolation) validate() error {
	for _, n := range p.OpenNets {
		prefix, err := netip.ParsePrefix(n)
		if err != nil || prefix.Addr().Is4In6() || prefix.Masked() != prefix {
			return fmt.Errorf("allow.isolation.open_nets has %q, which is not an IPv4 or IPv6 network such as 10.1.2.0/24 or fd00:1::/64", n)
		}
		if prefix.String() != n {
			return fmt.Errorf("allow.isolation.open_nets has %q, which is to be written %q", n, prefix.String())
		}
	}
	return nil
}

// check reports what in a rendered release the policy does not allow.
func (p *Isolation) check(r *release.Release) (errs []error) {
	iso := r.Isolation
	if p.Required {
		if iso == nil {
			return []error{errors.New("the release has no isolation, which this machine requires")}
		}
		for _, n := range r.Networks {
			if !slices.ContainsFunc(iso.Zones, func(z release.Zone) bool { return z.Network == n.Name }) {
				errs = append(errs, fmt.Errorf("network %s is in no isolation zone, which this machine requires", n.Name))
			}
		}
		for _, c := range r.Components {
			switch c.Network {
			case "bridge":
				errs = append(errs, fmt.Errorf("%s: Docker's bridge network cannot be isolated, which this machine requires", c.Name))
			case "host":
				errs = append(errs, fmt.Errorf("%s: the machine's own network cannot be isolated, which this machine requires", c.Name))
			}
		}
	}
	if iso == nil {
		return errs
	}
	open := make([]netip.Prefix, 0, len(p.OpenNets))
	for _, n := range p.OpenNets {
		if prefix, err := netip.ParsePrefix(n); err == nil {
			open = append(open, prefix)
		}
	}
	for _, z := range iso.Zones {
		for _, x := range z.Reach {
			nets, err := release.ParseNets(x.Nets)
			if err != nil {
				errs = append(errs, fmt.Errorf("zone %s: %w", z.Name, err))
				continue
			}
			for _, n := range nets {
				if !slices.ContainsFunc(open, func(o netip.Prefix) bool { return o.Bits() <= n.Bits() && o.Contains(n.Addr()) }) {
					errs = append(errs, fmt.Errorf("zone %s: opening %s is not allowed", z.Name, n))
				}
			}
		}
	}
	return errs
}
