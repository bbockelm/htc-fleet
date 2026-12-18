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
		fmt.Fprintf(&b, "\tset %s {\n\t\ttype ipv4_addr\n", s.Name)
		if s.Interval {
			b.WriteString("\t\tflags interval\n")
		}
		if len(s.Elements) > 0 {
			items := make([]string, len(s.Elements))
			for j, e := range s.Elements {
				items[j] = e.String()
			}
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

// String prints a range as nft does: an address, a prefix, or from-to.
func (x Range) String() string {
	if x.From == x.To {
		return x.From.String()
	}
	for bits := 0; bits < 32; bits++ {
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
		var states []string
		for _, s := range []struct {
			bit  CtState
			name string
		}{{CtEstablished, "established"}, {CtRelated, "related"}, {CtNew, "new"}} {
			if r.CtState&s.bit != 0 {
				states = append(states, s.name)
			}
		}
		add("ct state %s", strings.Join(states, ","))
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
	if r.IPv6 {
		add("meta nfproto ipv6")
	}
	if r.DAddr != "" {
		add("ip daddr @%s", r.DAddr)
	}
	if r.Port.Proto != "" {
		add("%s dport %d", r.Port.Proto, r.Port.Number)
	}
	if r.Nexthop != "" {
		add("rt ip nexthop @%s", r.Nexthop)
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
	case RejectPort:
		add("reject")
	}
	return strings.Join(parts, " ")
}
