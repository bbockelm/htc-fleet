package isolation

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

// NFTables loads rules through nftables' netlink interface, with no nft
// program. NetNS is a file descriptor of the network namespace to work in;
// zero is the caller's.
type NFTables struct {
	NetNS int
}

func (n *NFTables) conn() (*nftables.Conn, error) {
	var opts []nftables.ConnOption
	if n.NetNS != 0 {
		opts = append(opts, nftables.WithNetNSFd(n.NetNS))
	}
	return nftables.New(opts...)
}

func table() *nftables.Table {
	return &nftables.Table{Name: Table, Family: nftables.TableFamilyINet}
}

// superseded is the table of "inet NAME".
func superseded(t string) *nftables.Table {
	return &nftables.Table{Name: strings.TrimPrefix(t, "inet "), Family: nftables.TableFamilyINet}
}

// Load replaces the table with the rules, and deletes the tables they
// supersede, in one transaction: packets see the old table or the new one.
func (n *NFTables) Load(r *Rules) error {
	c, err := n.conn()
	if err != nil {
		return err
	}
	// Adding a table before deleting it makes the deletion succeed whether
	// or not the table was there.
	for _, t := range r.Supersede {
		c.AddTable(superseded(t))
		c.DelTable(superseded(t))
	}
	t := table()
	c.AddTable(t)
	c.DelTable(t)
	c.AddTable(t)
	b := build(t, r)
	for _, ch := range b.chains {
		c.AddChain(ch)
	}
	for i, s := range b.sets {
		if err := c.AddSet(s, b.elements[i]); err != nil {
			return fmt.Errorf("set %s: %w", s.Name, err)
		}
	}
	for _, rule := range b.rules {
		c.AddRule(rule)
	}
	if err := c.Flush(); err != nil {
		return fmt.Errorf("loading table inet %s: %w", Table, err)
	}
	return nil
}

// Remove deletes the table and the tables named, those absent included.
func (n *NFTables) Remove(supersede []string) error {
	c, err := n.conn()
	if err != nil {
		return err
	}
	for _, name := range append(slices.Clone(supersede), "inet "+Table) {
		c.AddTable(superseded(name))
		c.DelTable(superseded(name))
	}
	if err := c.Flush(); err != nil {
		return fmt.Errorf("deleting table inet %s: %w", Table, err)
	}
	return nil
}

// Has lists the table as the kernel has it and compares it with the rules:
// its flags and every chain, rule, set and element, and nothing else. The superseded
// tables are not looked at.
func (n *NFTables) Has(r *Rules) (bool, error) {
	d, err := n.Diff(r)
	return d == "" && err == nil, err
}

// Diff says how the kernel's table differs from the rules, or "" if it does
// not.
func (n *NFTables) Diff(r *Rules) (string, error) {
	got, err := n.listing()
	if err != nil {
		return "", err
	}
	if got == nil {
		return "there is no table inet " + Table, nil
	}
	return got.diff(listingOf(build(table(), r))), nil
}

// diff says what the first difference is.
func (l *listing) diff(want *listing) string {
	for _, part := range []struct {
		what      string
		got, want []string
	}{{"table", l.Table, want.Table}, {"set", l.Sets, want.Sets}, {"chain", l.Chains, want.Chains}, {"rule", l.Rules, want.Rules}} {
		for i := range max(len(part.got), len(part.want)) {
			g, w := "(none)", "(none)"
			if i < len(part.got) {
				g = part.got[i]
			}
			if i < len(part.want) {
				w = part.want[i]
			}
			if g != w {
				return fmt.Sprintf("%s %d: the kernel has %s, not %s", part.what, i+1, g, w)
			}
		}
	}
	return ""
}

// built is the rules as the library takes them.
type built struct {
	sets     []*nftables.Set
	elements [][]nftables.SetElement
	chains   []*nftables.Chain
	rules    []*nftables.Rule
}

func build(t *nftables.Table, r *Rules) *built {
	b := &built{}
	sets := map[string]*nftables.Set{}
	for i, s := range r.Sets {
		set := &nftables.Set{
			Table: t, Name: s.Name, ID: uint32(i + 1), Interval: s.Interval,
			KeyType: nftables.TypeIPAddr, KeyByteOrder: binaryutil.BigEndian,
		}
		switch s.Type {
		case IPv6:
			set.KeyType = nftables.TypeIP6Addr
		case IfIPv6:
			// As nft makes it: no concatenation flag, nor key byte order.
			set.KeyType, set.KeyByteOrder = ifIPv6, nil
		case IfIPv4:
			set.KeyType, set.KeyByteOrder = ifIPv4, nil
		}
		sets[s.Name] = set
		b.sets = append(b.sets, set)
		b.elements = append(b.elements, elements(s))
	}
	chains := map[string]*nftables.Chain{}
	for _, c := range r.Chains {
		ch := &nftables.Chain{Name: c.Name, Table: t}
		if c.Hook != "" {
			ch.Type = nftables.ChainTypeFilter
			ch.Hooknum = nftables.ChainHookForward
			if c.Hook == "input" {
				ch.Hooknum = nftables.ChainHookInput
			}
			ch.Priority = nftables.ChainPriorityRef(Priority)
			ch.Policy = new(nftables.ChainPolicyAccept)
		}
		chains[c.Name] = ch
		b.chains = append(b.chains, ch)
	}
	for _, c := range r.Chains {
		for _, rule := range c.Rules {
			b.rules = append(b.rules, &nftables.Rule{Table: t, Chain: chains[c.Name], Exprs: exprs(rule, sets)})
		}
	}
	return b
}

// ifIPv6 is the key type ifname . ipv6_addr.
var ifIPv6 = nftables.MustConcatSetType(nftables.TypeIFName, nftables.TypeIP6Addr)

// ifIPv4 is the key type ifname . ipv4_addr.
var ifIPv4 = nftables.MustConcatSetType(nftables.TypeIFName, nftables.TypeIPAddr)

// elements are a set's elements as the kernel keeps them. An interval set
// has a start and an end, one past the last address, for each range, and as
// nft makes them, an end at 0.0.0.0 or :: unless a range starts there.
func elements(s Set) []nftables.SetElement {
	var out []nftables.SetElement
	for _, g := range s.Gateways {
		out = append(out, nftables.SetElement{Key: append(ifname(g.Interface), g.Addr.AsSlice()...)})
	}
	if !s.Interval {
		for _, e := range s.Elements {
			out = append(out, nftables.SetElement{Key: e.From.AsSlice()})
		}
		return out
	}
	zero := netip.IPv4Unspecified()
	if s.Type == IPv6 {
		zero = netip.IPv6Unspecified()
	}
	if len(s.Elements) > 0 && s.Elements[0].From != zero {
		out = append(out, nftables.SetElement{Key: zero.AsSlice(), IntervalEnd: true})
	}
	for _, e := range s.Elements {
		out = append(out, nftables.SetElement{Key: e.From.AsSlice()})
		if next := e.To.Next(); next.IsValid() {
			out = append(out, nftables.SetElement{Key: next.AsSlice(), IntervalEnd: true})
		}
	}
	return out
}

// ipsDstNAT is IPS_DST_NAT of linux/netfilter/nf_conntrack_common.h.
const ipsDstNAT = 1 << 5

func native32(v uint32) []byte { return binaryutil.NativeEndian.PutUint32(v) }

// ifname is an interface name as meta iifname loads it.
func ifname(name string) []byte {
	b := make([]byte, unix.IFNAMSIZ)
	copy(b, name)
	return b
}

// exprs are a rule's expressions, as nft makes them for the same text.
func exprs(r Rule, sets map[string]*nftables.Set) []expr.Any {
	var out []expr.Any
	add := func(e ...expr.Any) { out = append(out, e...) }
	cmpEq := func(data []byte) *expr.Cmp { return &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: data} }
	// bits matches any of mask's bits, or, with none, none of them.
	bits := func(mask uint32, none bool) []expr.Any {
		op := expr.CmpOpNeq
		if none {
			op = expr.CmpOpEq
		}
		return []expr.Any{
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: native32(mask), Xor: native32(0)},
			&expr.Cmp{Op: op, Register: 1, Data: native32(0)},
		}
	}
	lookup := func(name string) *expr.Lookup {
		l := &expr.Lookup{SourceRegister: 1, SetName: name}
		if s := sets[name]; s != nil {
			l.SetID = s.ID
		}
		return l
	}
	if r.IIf != "" {
		add(&expr.Meta{Key: expr.MetaKeyIIFNAME, Register: 1}, cmpEq(ifname(r.IIf)))
	}
	if r.OIf != "" {
		add(&expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1}, cmpEq(ifname(r.OIf)))
	}
	if r.CtState != 0 {
		add(&expr.Ct{Register: 1, Key: expr.CtKeySTATE})
		add(bits(uint32(r.CtState), false)...)
	}
	if r.CtNot != 0 {
		add(&expr.Ct{Register: 1, Key: expr.CtKeySTATE})
		add(bits(uint32(r.CtNot), true)...)
	}
	if r.CtDNAT {
		add(&expr.Ct{Register: 1, Key: expr.CtKeySTATUS})
		add(bits(ipsDstNAT, false)...)
	}
	if r.FibType != 0 {
		add(&expr.Fib{Register: 1, FlagDADDR: true, ResultADDRTYPE: true}, cmpEq(native32(uint32(r.FibType))))
	}
	ipv6 := func() *expr.Meta { return &expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1} }
	daddr6 := func(reg uint32) *expr.Payload {
		return &expr.Payload{DestRegister: reg, Base: expr.PayloadBaseNetworkHeader, Offset: 24, Len: 16}
	}
	oifname := func() *expr.Meta { return &expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1} }
	if r.ND != 0 {
		add(ipv6(), cmpEq([]byte{unix.NFPROTO_IPV6}),
			&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1}, cmpEq([]byte{unix.IPPROTO_ICMPV6}),
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 0, Len: 1}, cmpEq([]byte{r.ND}),
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 7, Len: 1}, cmpEq([]byte{255}))
	}
	if r.DAddr != "" {
		add(&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1}, cmpEq([]byte{unix.NFPROTO_IPV4}),
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
			lookup(r.DAddr))
	}
	if r.IfDAddr != "" {
		// The address goes in the register after the 16 bytes of the name.
		add(&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1}, cmpEq([]byte{unix.NFPROTO_IPV4}), oifname(),
			&expr.Payload{DestRegister: 2, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
			lookup(r.IfDAddr))
	}
	if r.DAddr6 != "" {
		add(ipv6(), cmpEq([]byte{unix.NFPROTO_IPV6}), daddr6(1), lookup(r.DAddr6))
	}
	if r.IfDAddr6 != "" {
		// The address goes in the register after the 16 bytes of the name.
		add(ipv6(), cmpEq([]byte{unix.NFPROTO_IPV6}), oifname(), daddr6(2), lookup(r.IfDAddr6))
	}
	if r.Port.Proto != "" {
		proto := byte(unix.IPPROTO_TCP)
		if r.Port.Proto == "udp" {
			proto = unix.IPPROTO_UDP
		}
		add(&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1}, cmpEq([]byte{proto}),
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
			cmpEq(binary.BigEndian.AppendUint16(nil, r.Port.Number)))
	}
	if r.IfNexthop != "" {
		add(oifname(), &expr.Rt{Register: 2, Key: expr.RtNexthop4}, lookup(r.IfNexthop))
	}
	if r.IfNexthop6 != "" {
		add(oifname(), &expr.Rt{Register: 2, Key: expr.RtNexthop6}, lookup(r.IfNexthop6))
	}
	switch r.Verdict.Kind {
	case Accept:
		add(&expr.Verdict{Kind: expr.VerdictAccept})
	case Drop:
		add(&expr.Verdict{Kind: expr.VerdictDrop})
	case Jump:
		add(&expr.Verdict{Kind: expr.VerdictJump, Chain: r.Verdict.Chain})
	case RejectAdmin:
		add(&expr.Reject{Type: unix.NFT_REJECT_ICMPX_UNREACH, Code: unix.NFT_REJECT_ICMPX_ADMIN_PROHIBITED})
	case RejectAdmin4:
		add(&expr.Reject{Type: unix.NFT_REJECT_ICMP_UNREACH, Code: 13}) // ICMP_PKT_FILTERED
	case RejectAdmin6:
		add(&expr.Reject{Type: unix.NFT_REJECT_ICMP_UNREACH, Code: 1}) // ICMPV6_ADM_PROHIBITED
	case RejectPort:
		add(&expr.Reject{Type: unix.NFT_REJECT_ICMPX_UNREACH, Code: unix.NFT_REJECT_ICMPX_PORT_UNREACH})
	}
	return out
}

// listing is a table as compared: what the kernel says of each set, chain
// and rule, in its order.
type listing struct {
	Table  []string // its flags: a dormant table is in the kernel but does nothing
	Sets   []string
	Chains []string
	Rules  []string
}

// tableText is what is compared of the table itself.
func tableText(t *nftables.Table) string { return fmt.Sprintf("flags=%#x", t.Flags) }

func listingOf(b *built) *listing {
	l := &listing{Table: []string{tableText(table())}}
	for i, s := range b.sets {
		l.Sets = append(l.Sets, setText(s, b.elements[i]))
	}
	for _, c := range b.chains {
		l.Chains = append(l.Chains, chainText(c))
	}
	for _, r := range b.rules {
		l.Rules = append(l.Rules, ruleText(r))
	}
	return l
}

// listing reads the table from the kernel; nil if it has none.
func (n *NFTables) listing() (*listing, error) {
	c, err := n.conn()
	if err != nil {
		return nil, err
	}
	tables, err := c.ListTablesOfFamily(nftables.TableFamilyINet)
	if err != nil {
		return nil, fmt.Errorf("listing tables: %w", err)
	}
	i := slices.IndexFunc(tables, func(t *nftables.Table) bool { return t.Name == Table })
	if i < 0 {
		return nil, nil
	}
	t := table()
	l := &listing{Table: []string{tableText(tables[i])}}
	sets, err := c.GetSets(t)
	if err != nil {
		return nil, fmt.Errorf("listing sets: %w", err)
	}
	for _, s := range sets {
		elems, err := c.GetSetElements(s)
		if err != nil {
			return nil, fmt.Errorf("listing set %s: %w", s.Name, err)
		}
		l.Sets = append(l.Sets, setText(s, elems))
	}
	chains, err := c.ListChainsOfTableFamily(nftables.TableFamilyINet)
	if err != nil {
		return nil, fmt.Errorf("listing chains: %w", err)
	}
	for _, ch := range chains {
		if ch.Table.Name != Table {
			continue
		}
		l.Chains = append(l.Chains, chainText(ch))
		rules, err := n.rules(ch.Name)
		if err != nil {
			return nil, fmt.Errorf("listing chain %s: %w", ch.Name, err)
		}
		l.Rules = append(l.Rules, rules...)
	}
	return l, nil
}

// rules lists a chain's rules. The library leaves out expressions that it
// cannot read, rt among them, so this reads them itself, and gives an
// expression it does not know by its name and bytes: a rule that something
// else changed in any way does not come out as the one loaded.
func (n *NFTables) rules(chain string) ([]string, error) {
	c, err := netlink.Dial(unix.NETLINK_NETFILTER, &netlink.Config{NetNS: n.NetNS})
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	attrs, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: unix.NFTA_RULE_TABLE, Data: []byte(Table + "\x00")},
		{Type: unix.NFTA_RULE_CHAIN, Data: []byte(chain + "\x00")},
	})
	if err != nil {
		return nil, err
	}
	msgs, err := c.Execute(netlink.Message{
		Header: netlink.Header{
			Type:  netlink.HeaderType(unix.NFNL_SUBSYS_NFTABLES<<8 | unix.NFT_MSG_GETRULE),
			Flags: netlink.Request | netlink.Dump,
		},
		Data: append([]byte{unix.NFPROTO_INET, unix.NFNETLINK_V0, 0, 0}, attrs...),
	})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range msgs {
		if len(m.Data) < 4 {
			return nil, errors.New("a rule message is too short")
		}
		ad, err := netlink.NewAttributeDecoder(m.Data[4:])
		if err != nil {
			return nil, err
		}
		var exprs []string
		for ad.Next() {
			if ad.Type() == unix.NFTA_RULE_EXPRESSIONS {
				ad.Nested(func(list *netlink.AttributeDecoder) error {
					for list.Next() {
						list.Nested(func(e *netlink.AttributeDecoder) error {
							exprs = append(exprs, exprText(e))
							return nil
						})
					}
					return nil
				})
			}
		}
		if err := ad.Err(); err != nil {
			return nil, err
		}
		out = append(out, chain+" "+strings.Join(exprs, " "))
	}
	return out, nil
}

// exprText reads one expression, NFTA_EXPR_NAME and NFTA_EXPR_DATA.
func exprText(ad *netlink.AttributeDecoder) string {
	var name string
	var data []byte
	for ad.Next() {
		switch ad.Type() {
		case unix.NFTA_EXPR_NAME:
			name = ad.String()
		case unix.NFTA_EXPR_DATA:
			data = ad.Bytes()
		}
	}
	unknown := fmt.Sprintf("%s(%x)", name, data)
	var e expr.Any
	switch name {
	case "meta":
		e = &expr.Meta{}
	case "cmp":
		e = &expr.Cmp{}
	case "payload":
		e = &expr.Payload{}
	case "lookup":
		e = &expr.Lookup{}
	case "bitwise":
		e = &expr.Bitwise{}
	case "ct":
		e = &expr.Ct{}
	case "fib":
		e = &expr.Fib{}
	case "reject":
		e = &expr.Reject{}
	case "immediate":
		// A verdict is an immediate that writes the verdict register.
		var imm expr.Immediate
		if expr.Unmarshal(unix.NFPROTO_INET, data, &imm) == nil && imm.Register == unix.NFT_REG_VERDICT && len(imm.Data) == 0 {
			e = &expr.Verdict{}
		} else {
			e = &imm
		}
	case "rt":
		return rtText(data, unknown)
	default:
		return unknown
	}
	if err := expr.Unmarshal(unix.NFPROTO_INET, data, e); err != nil {
		return unknown
	}
	return exprString(e)
}

// rtText reads an rt expression, which the library cannot.
func rtText(data []byte, unknown string) string {
	ad, err := netlink.NewAttributeDecoder(data)
	if err != nil {
		return unknown
	}
	ad.ByteOrder = binary.BigEndian
	rt := &expr.Rt{}
	for ad.Next() {
		switch ad.Type() {
		case unix.NFTA_RT_KEY:
			rt.Key = expr.RtKey(ad.Uint32())
		case unix.NFTA_RT_DREG:
			rt.Register = ad.Uint32()
		default:
			return unknown
		}
	}
	if ad.Err() != nil {
		return unknown
	}
	return exprString(rt)
}

// exprString prints an expression with every field, except a lookup's set
// ID, which only a transaction uses.
func exprString(e expr.Any) string {
	if l, ok := e.(*expr.Lookup); ok {
		c := *l
		c.SetID = 0
		e = &c
	}
	return fmt.Sprintf("%T%+v", e, e)
}

func setText(s *nftables.Set, elems []nftables.SetElement) string {
	items := make([]string, 0, len(elems))
	for _, e := range elems {
		items = append(items, fmt.Sprintf("%x/%t", e.Key, e.IntervalEnd))
	}
	slices.Sort(items)
	return fmt.Sprintf("%s anonymous=%t constant=%t interval=%t map=%t timeout=%t concat=%t dynamic=%t key=%s/%d {%s}",
		s.Name, s.Anonymous, s.Constant, s.Interval, s.IsMap, s.HasTimeout, s.Concatenation, s.Dynamic,
		s.KeyType.Name, s.KeyType.Bytes, strings.Join(items, " "))
}

func chainText(c *nftables.Chain) string {
	out := c.Name
	if c.Hooknum != nil {
		out += fmt.Sprintf(" hook=%d", *c.Hooknum)
	}
	if c.Priority != nil {
		out += fmt.Sprintf(" priority=%d", *c.Priority)
	}
	if c.Policy != nil {
		out += fmt.Sprintf(" policy=%d", *c.Policy)
	}
	return out + " type=" + string(c.Type)
}

// ruleText is a rule as rules lists it.
func ruleText(r *nftables.Rule) string {
	parts := []string{r.Chain.Name}
	for _, e := range r.Exprs {
		parts = append(parts, exprString(e))
	}
	return strings.Join(parts, " ")
}
