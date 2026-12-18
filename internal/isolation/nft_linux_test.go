package isolation

import (
	"encoding/hex"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

// TestExprs compares each kind of rule with the expressions that nft 1.1
// makes of the same text (nft --debug=netlink).
func TestExprs(t *testing.T) {
	sets := map[string]*nftables.Set{"blocked": {Name: "blocked", ID: 3}}
	n32 := binaryutil.NativeEndian.PutUint32
	zero := n32(0)
	meta := func(k expr.MetaKey) *expr.Meta { return &expr.Meta{Key: k, Register: 1} }
	eq := func(b ...byte) *expr.Cmp { return &expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: b} }
	ipv4 := []expr.Any{meta(expr.MetaKeyNFPROTO), eq(unix.NFPROTO_IPV4),
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4}}
	for _, tc := range []struct {
		rule Rule
		want []expr.Any
	}{{
		// [ ct load state => reg 1 ] [ bitwise reg 1 = ( reg 1 & 0x00000006 ) ^ 0x00000000 ]
		// [ cmp neq reg 1 0x00000000 ] [ immediate reg 0 accept ]
		Rule{CtState: CtEstablished | CtRelated, Verdict: Verdict{Kind: Accept}},
		[]expr.Any{
			&expr.Ct{Register: 1, Key: expr.CtKeySTATE},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: n32(6), Xor: zero},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: zero},
			&expr.Verdict{Kind: expr.VerdictAccept},
		},
	}, {
		// [ fib daddr type => reg 1 ] [ cmp eq reg 1 0x00000002 ] [ reject type 2 code 3 ]
		Rule{FibType: AddrLocal, Verdict: Verdict{Kind: RejectAdmin}},
		[]expr.Any{
			&expr.Fib{Register: 1, FlagDADDR: true, ResultADDRTYPE: true},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: n32(2)},
			&expr.Reject{Type: 2, Code: 3},
		},
	}, {
		// [ ct load status => reg 1 ] [ bitwise reg 1 = ( reg 1 & 0x00000020 ) ^ 0x00000000 ]
		// [ cmp neq reg 1 0x00000000 ] [ reject type 2 code 3 ]
		Rule{CtDNAT: true, Verdict: Verdict{Kind: RejectAdmin}},
		[]expr.Any{
			&expr.Ct{Register: 1, Key: expr.CtKeySTATUS},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: n32(0x20), Xor: zero},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: zero},
			&expr.Reject{Type: 2, Code: 3},
		},
	}, {
		// [ meta load nfproto => reg 1 ] [ cmp eq reg 1 0x0000000a ] [ immediate reg 0 drop ]
		Rule{IPv6: true, Verdict: Verdict{Kind: Drop}},
		[]expr.Any{meta(expr.MetaKeyNFPROTO), eq(10), &expr.Verdict{Kind: expr.VerdictDrop}},
	}, {
		// [ meta load iifname => reg 1 ] [ cmp eq reg 1 0x2d637468 0x00307065 0x00000000 0x00000000 ]
		// [ immediate reg 0 jump -> fc ]
		Rule{IIf: "htc-ep0", Verdict: Verdict{Kind: Jump, Chain: "fc"}},
		[]expr.Any{meta(expr.MetaKeyIIFNAME), eq([]byte("htc-ep0\x00\x00\x00\x00\x00\x00\x00\x00\x00")...),
			&expr.Verdict{Kind: expr.VerdictJump, Chain: "fc"}},
	}, {
		// [ meta load nfproto => reg 1 ] [ cmp eq reg 1 0x00000002 ]
		// [ payload load 4b @ network header + 16 => reg 1 ] [ lookup reg 1 set blocked 0x0 ]
		// [ reject type 0 code 13 ]
		Rule{DAddr: "blocked", Verdict: Verdict{Kind: RejectAdmin4}},
		append(append([]expr.Any{}, ipv4...),
			&expr.Lookup{SourceRegister: 1, SetName: "blocked", SetID: 3}, &expr.Reject{Type: 0, Code: 13}),
	}, {
		// ... [ lookup reg 1 set gateways 0x0 ] [ meta load l4proto => reg 1 ] [ cmp eq reg 1 0x00000011 ]
		// [ payload load 2b @ transport header + 2 => reg 1 ] [ cmp eq reg 1 0x00003500 ]
		// [ immediate reg 0 accept ]
		Rule{DAddr: "gateways", Port: Port{"udp", 53}, Verdict: Verdict{Kind: Accept}},
		append(append([]expr.Any{}, ipv4...),
			&expr.Lookup{SourceRegister: 1, SetName: "gateways"},
			meta(expr.MetaKeyL4PROTO), eq(17),
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
			eq(0, 53), &expr.Verdict{Kind: expr.VerdictAccept}),
	}, {
		// [ meta load l4proto => reg 1 ] [ cmp eq reg 1 0x00000006 ]
		// [ payload load 2b @ transport header + 2 => reg 1 ] [ cmp eq reg 1 0x00001900 ]
		// [ reject type 2 code 1 ]
		Rule{Port: Port{"tcp", 25}, Verdict: Verdict{Kind: RejectPort}},
		[]expr.Any{meta(expr.MetaKeyL4PROTO), eq(6),
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
			eq(0, 25), &expr.Reject{Type: 2, Code: 1}},
	}, {
		// [ rt load nexthop4 => reg 1 ] [ lookup reg 1 set gateways 0x0 ] [ immediate reg 0 accept ]
		Rule{Nexthop: "gateways", Verdict: Verdict{Kind: Accept}},
		[]expr.Any{&expr.Rt{Register: 1, Key: expr.RtNexthop4},
			&expr.Lookup{SourceRegister: 1, SetName: "gateways"}, &expr.Verdict{Kind: expr.VerdictAccept}},
	}, {
		// [ meta load oifname => reg 1 ] [ cmp eq reg 1 ... ] [ ct load state => reg 1 ]
		// [ bitwise reg 1 = ( reg 1 & 0x00000008 ) ^ 0x00000000 ] [ cmp neq reg 1 0x00000000 ]
		// [ immediate reg 0 drop ]
		Rule{OIf: "htc-ep0", CtState: CtNew, Verdict: Verdict{Kind: Drop}},
		[]expr.Any{meta(expr.MetaKeyOIFNAME), eq([]byte("htc-ep0\x00\x00\x00\x00\x00\x00\x00\x00\x00")...),
			&expr.Ct{Register: 1, Key: expr.CtKeySTATE},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: n32(8), Xor: zero},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: zero},
			&expr.Verdict{Kind: expr.VerdictDrop}},
	}} {
		if got := exprs(tc.rule, sets); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s:\n got %s\nwant %s", tc.rule, exprList(got), exprList(tc.want))
		}
	}
}

func exprList(es []expr.Any) string {
	var out []string
	for _, e := range es {
		out = append(out, exprString(e))
	}
	return strings.Join(out, " ")
}

// TestElements compares interval sets with what nft makes of them: an end at
// 0.0.0.0, then a start and an end one past each range, with no end past
// 255.255.255.255.
func TestElements(t *testing.T) {
	for _, tc := range []struct {
		set  Set
		want string
	}{
		{Set{Elements: points(uniqueAddrs([]netip.Addr{addr("192.0.2.2"), addr("192.0.2.1")}))}, "c0000201 c0000202"},
		{Set{Interval: true, Elements: merge([]netip.Prefix{pfx("10.0.0.0/8"), pfx("224.0.0.0/4")})},
			"00000000/end 0a000000 0b000000/end e0000000 f0000000/end"},
		{Set{Interval: true, Elements: merge([]netip.Prefix{pfx("0.0.0.0/8"), pfx("240.0.0.0/4")})},
			"00000000 01000000/end f0000000"},
		{Set{Interval: true}, ""},
	} {
		var got []string
		for _, e := range elements(tc.set) {
			s := hex.EncodeToString(e.Key)
			if e.IntervalEnd {
				s += "/end"
			}
			got = append(got, s)
		}
		if s := strings.Join(got, " "); s != tc.want {
			t.Errorf("elements(%v) = %q, want %q", tc.set.Elements, s, tc.want)
		}
	}
}

func TestListing(t *testing.T) {
	r, err := Compile(sparkSpec())
	if err != nil {
		t.Fatal(err)
	}
	want := listingOf(build(table(), r))
	if d := listingOf(build(table(), r)).diff(want); d != "" {
		t.Errorf("the same rules differ: %s", d)
	}
	spec := sparkSpec()
	spec.BlockPorts = nil
	r2, err := Compile(spec)
	if err != nil {
		t.Fatal(err)
	}
	if d := listingOf(build(table(), r2)).diff(want); !strings.Contains(d, "rule ") {
		t.Errorf("without port 25: %q", d)
	}
	spec = sparkSpec()
	spec.Network.Gateways = nil
	r3, err := Compile(spec)
	if err != nil {
		t.Fatal(err)
	}
	if d := listingOf(build(table(), r3)).diff(want); !strings.HasPrefix(d, "set 2:") {
		t.Errorf("without gateways: %q", d)
	}
	// The built chains are as Load adds them.
	b := build(table(), r)
	for _, c := range b.chains {
		if (c.Hooknum != nil) != (c.Name == chainForward || c.Name == chainInput) {
			t.Errorf("chain %s: hook %v", c.Name, c.Hooknum)
		}
	}
}

func TestOwnTable(t *testing.T) {
	msg := func(kind netlink.HeaderType, family byte, tableName string) netlink.Message {
		data := []byte{family, 0, 0, 0}
		if tableName != "" {
			a, err := netlink.MarshalAttributes([]netlink.Attribute{{Type: nftaTableName, Data: []byte(tableName + "\x00")}})
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, a...)
		}
		return netlink.Message{Header: netlink.Header{Type: unix.NFNL_SUBSYS_NFTABLES<<8 | kind}, Data: data}
	}
	gen := msg(unix.NFT_MSG_NEWGEN, 0, "")
	relevant := ownTable()
	for _, tc := range []struct {
		what string
		msgs []netlink.Message
		want bool
	}{
		{"a transaction on another table", []netlink.Message{msg(unix.NFT_MSG_NEWRULE, unix.NFPROTO_INET, "filter"), gen}, false},
		{"this table in another family", []netlink.Message{msg(unix.NFT_MSG_NEWTABLE, unix.NFPROTO_IPV4, Table), gen}, false},
		{"a transaction on this table", []netlink.Message{msg(unix.NFT_MSG_DELTABLE, unix.NFPROTO_INET, Table), gen}, true},
		{"its end alone", []netlink.Message{gen}, false},
		{"this table, its end to come", []netlink.Message{msg(unix.NFT_MSG_NEWSETELEM, unix.NFPROTO_INET, Table)}, false},
		{"the end", []netlink.Message{gen}, true},
	} {
		if got := relevant(tc.msgs); got != tc.want {
			t.Errorf("%s: %t, want %t", tc.what, got, tc.want)
		}
	}
}
