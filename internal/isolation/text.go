package isolation

import (
	"fmt"
	"net/netip"
	"strings"
)

// Text prints the rules as nft -f reads them: one transaction that deletes the
// superseded tables and replaces the table. Loaded with nft, the kernel has
// what NFTables loads.
func Text(r *Rules) string {
	var b strings.Builder
	for _, t := range r.Supersede {
		fmt.Fprintf(&b, "table %s {}\ndelete table %s\n", t, t)
	}
	fmt.Fprintf(&b, "table inet %s {}\ndelete table inet %s\ntable inet %s {\n", Table, Table, Table)
	for i, s := range r.Sets {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "\tset %s {\n\t\ttype %s\n", s.Name, s.Type)
		if s.Interval {
			b.WriteString("\t\tflags interval\n")
		}
		var items []string
		for _, e := range s.Elements {
			items = append(items, e.String())
		}
		for _, g := range s.Gateways {
			items = append(items, fmt.Sprintf("%q . %s", g.Interface, g.Addr))
		}
		if len(items) > 0 {
			fmt.Fprintf(&b, "\t\telements = { %s }\n", strings.Join(items, ", "))
		}
		b.WriteString("\t}\n")
	}
	for _, c := range r.Chains {
		fmt.Fprintf(&b, "\n\tchain %s {\n", c.Name)
		if c.Hook != "" {
			fmt.Fprintf(&b, "\t\ttype filter hook %s priority %d; policy accept;\n", c.Hook, Priority)
		}
		for _, rule := range c.Rules {
			fmt.Fprintf(&b, "\t\t%s\n", rule)
		}
		b.WriteString("\t}\n")
	}
	b.WriteString("}\n")
	return b.String()
}

// String is the type as nft names it.
func (t SetType) String() string {
	switch t {
	case IPv6:
		return "ipv6_addr"
	case IfIPv6:
		return "ifname . ipv6_addr"
	case IfIPv4:
		return "ifname . ipv4_addr"
	default:
		return "ipv4_addr"
	}
}

// String prints a range as nft does: an address, a prefix, or from-to.
func (x Range) String() string {
	if x.From == x.To {
		return x.From.String()
	}
	for bits := 0; bits < x.From.BitLen(); bits++ {
		if p := netip.PrefixFrom(x.From, bits); p.Masked().Addr() == x.From && last(p) == x.To {
			return p.String()
		}
	}
	return x.From.String() + "-" + x.To.String()
}

// String prints a rule as nft reads it.
func (r Rule) String() string {
	var parts []string
	add := func(format string, args ...any) { parts = append(parts, fmt.Sprintf(format, args...)) }
	if r.IIf != "" {
		add("iifname %q", r.IIf)
	}
	if r.OIf != "" {
		add("oifname %q", r.OIf)
	}
	if r.CtState != 0 {
		add("ct state %s", r.CtState)
	}
	if r.CtNot != 0 {
		add("ct state ! %s", r.CtNot)
	}
	if r.CtDNAT {
		add("ct status dnat")
	}
	switch r.FibType {
	case AddrLocal:
		add("fib daddr type local")
	case AddrBroadcast:
		add("fib daddr type broadcast")
	case AddrMulticast:
		add("fib daddr type multicast")
	}
	switch r.ND {
	case 0:
	case NDSolicit:
		add("icmpv6 type nd-neighbor-solicit ip6 hoplimit 255")
	case NDAdvert:
		add("icmpv6 type nd-neighbor-advert ip6 hoplimit 255")
	default:
		add("icmpv6 type %d ip6 hoplimit 255", r.ND)
	}
	if r.DAddr != "" {
		add("ip daddr @%s", r.DAddr)
	}
	if r.IfDAddr != "" {
		add("oifname . ip daddr @%s", r.IfDAddr)
	}
	if r.DAddr6 != "" {
		add("ip6 daddr @%s", r.DAddr6)
	}
	if r.IfDAddr6 != "" {
		add("oifname . ip6 daddr @%s", r.IfDAddr6)
	}
	if r.Port.Proto != "" {
		add("%s dport %d", r.Port.Proto, r.Port.Number)
	}
	if r.IfNexthop != "" {
		add("oifname . rt ip nexthop @%s", r.IfNexthop)
	}
	if r.IfNexthop6 != "" {
		add("oifname . rt ip6 nexthop @%s", r.IfNexthop6)
	}
	switch r.Verdict.Kind {
	case Accept:
		add("accept")
	case Drop:
		add("drop")
	case Jump:
		add("jump %s", r.Verdict.Chain)
	case RejectAdmin:
		add("reject with icmpx admin-prohibited")
	case RejectAdmin4:
		add("reject with icmp admin-prohibited")
	case RejectAdmin6:
		add("reject with icmpv6 admin-prohibited")
	case RejectPort:
		add("reject")
	}
	return strings.Join(parts, " ")
}

// String gives the states as nft lists them, "established,related".
func (c CtState) String() string {
	var states []string
	for _, s := range []struct {
		bit  CtState
		name string
	}{{CtEstablished, "established"}, {CtRelated, "related"}, {CtNew, "new"}} {
		if c&s.bit != 0 {
			states = append(states, s.name)
		}
	}
	return strings.Join(states, ",")
}
