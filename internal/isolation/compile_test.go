package isolation

import (
	"flag"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

var (
	pfx  = netip.MustParsePrefix
	addr = netip.MustParseAddr
)

// sparkSpec is the Spark release's isolation on a host with one LAN.
func sparkSpec() *Spec {
	return &Spec{
		Zones: []Zone{
			{Name: "ep", Bridges: []string{"htc-ep0", "chtc-ep0"}, Reach: []Reach{
				{Resolvers: true},
				{Host: "cm.example.org", Addrs: []netip.Addr{addr("192.0.2.81"), addr("192.0.2.80"), addr("192.0.2.80")}, Ports: []Port{{"tcp", 9618}}},
				{Nets: []netip.Prefix{pfx("10.1.2.0/24")}},
			}},
			{Name: "jobs", Bridges: []string{"chtc-jobs0"}, Reach: []Reach{
				{Resolvers: true},
				{Nets: []netip.Prefix{pfx("10.1.2.0/24")}},
			}},
		},
		BlockNets:  []netip.Prefix{pfx("198.51.100.7/32"), pfx("10.0.0.0/9")},
		BlockPorts: []Port{{"tcp", 25}},
		Resolvers:  []netip.Addr{addr("203.0.113.53"), addr("127.0.0.53"), addr("2001:db8::53")},
		Network: Network{
			Gateways: []netip.Addr{addr("203.0.113.254")},
			OnLink:   []netip.Prefix{pfx("203.0.113.0/24"), pfx("172.30.0.0/24")},
		},
		Supersede: []string{"inet chtc_spark", "inet htc_ep"},
	}
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) // #nosec G304 -- the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs (go test -update rewrites it):\n%s", path, got)
	}
}

func TestSparkText(t *testing.T) {
	r, err := Compile(sparkSpec())
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "spark.nft", Text(r))
	if got, want := r.BlockedText(), "10.0.0.0/8,10.0.0.0/9,100.64.0.0/10,127.0.0.0/8,169.254.0.0/16,172.16.0.0/12,"+
		"172.30.0.0/24,192.168.0.0/16,198.51.100.7/32,203.0.113.0/24,203.0.113.254/32,224.0.0.0/4"; got != want {
		t.Errorf("BlockedText:\n got %s\nwant %s", got, want)
	}
	if want := []string{"htc-ep0", "chtc-ep0", "chtc-jobs0"}; !slices.Equal(r.Bridges, want) {
		t.Errorf("Bridges = %v, want %v", r.Bridges, want)
	}
	if len(r.Dropped) != 0 {
		t.Errorf("Dropped = %v", r.Dropped)
	}
}

// TestOrder checks the order that the guard's rules have, which the meaning
// depends on.
func TestOrder(t *testing.T) {
	r, err := Compile(sparkSpec())
	if err != nil {
		t.Fatal(err)
	}
	var zone []string
	for _, rule := range r.Chains[0].Rules {
		zone = append(zone, rule.String())
	}
	index := func(s string) int {
		i := slices.Index(zone, s)
		if i < 0 {
			t.Fatalf("no rule %q in %q", s, zone)
		}
		return i
	}
	order := []string{
		"ct state established,related accept",
		"fib daddr type local reject with icmpx admin-prohibited",
		"ct status dnat reject with icmpx admin-prohibited",
		"meta nfproto ipv6 drop",
		`iifname "htc-ep0" jump reach_ep`,
		"ip daddr @blocked reject with icmp admin-prohibited",
		"ip daddr @gateways reject with icmp admin-prohibited",
		"tcp dport 25 reject",
		"rt ip nexthop @gateways accept",
		"reject with icmpx admin-prohibited",
	}
	for i := 1; i < len(order); i++ {
		if index(order[i-1]) > index(order[i]) {
			t.Errorf("%q comes after %q", order[i-1], order[i])
		}
	}
	if last := zone[len(zone)-1]; last != "reject with icmpx admin-prohibited" {
		t.Errorf("the last rule is %q", last)
	}
}

func TestNothingToReach(t *testing.T) {
	spec := &Spec{Zones: []Zone{{Name: "jobs", Bridges: []string{"chtc-jobs0"}, Reach: []Reach{
		{Resolvers: true}, // no resolvers
		{Host: "cm.example.org", Ports: []Port{{"tcp", 9618}}}, // not resolved
		{Nets: []netip.Prefix{}},
	}}}}
	r, err := Compile(spec)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "bare.nft", Text(r))
	if len(r.Sets) != 2 {
		t.Errorf("sets: %v", r.Sets)
	}
}

func TestHostAddressesInRefusedRanges(t *testing.T) {
	spec := sparkSpec()
	spec.Zones[0].Reach[1].Addrs = []netip.Addr{addr("203.0.113.9"), addr("10.1.2.3"), addr("198.51.100.7"), addr("192.0.2.80")}
	spec.OpenNets = []netip.Prefix{pfx("10.1.0.0/16")}
	r, err := Compile(spec)
	if err != nil {
		t.Fatal(err)
	}
	var set Set
	for _, s := range r.Sets {
		if s.Name == "reach_ep_2" {
			set = s
		}
	}
	if want := points([]netip.Addr{addr("10.1.2.3"), addr("192.0.2.80")}); !slices.Equal(set.Elements, want) {
		t.Errorf("elements %v, want %v", set.Elements, want)
	}
	if len(r.Dropped) != 2 || !strings.Contains(r.Dropped[0], "203.0.113.9") || !strings.Contains(r.Dropped[1], "198.51.100.7") {
		t.Errorf("Dropped = %q", r.Dropped)
	}
}

func TestCompileRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Spec)
		want string
	}{
		{"zone name", func(s *Spec) { s.Zones[0].Name = "Ep" }, "zone name"},
		{"repeated zone", func(s *Spec) { s.Zones[1].Name = "ep" }, "repeated"},
		{"bridge name", func(s *Spec) { s.Zones[0].Bridges = []string{`a"b`} }, "not an interface name"},
		{"long bridge", func(s *Spec) { s.Zones[0].Bridges = []string{"a-very-long-name0"} }, "not an interface name"},
		{"bridge in two zones", func(s *Spec) { s.Zones[1].Bridges = []string{"htc-ep0"} }, "in zone ep too"},
		{"two kinds", func(s *Spec) { s.Zones[0].Reach[0].Nets = []netip.Prefix{pfx("10.1.2.0/24")} }, "exactly one"},
		{"no kind", func(s *Spec) { s.Zones[0].Reach[0] = Reach{} }, "exactly one"},
		{"resolver ports", func(s *Spec) { s.Zones[0].Reach[0].Ports = []Port{{"udp", 53}} }, "takes no ports"},
		{"port zero", func(s *Spec) { s.Zones[0].Reach[1].Ports = []Port{{"tcp", 0}} }, "is not N/tcp"},
		{"protocol", func(s *Spec) { s.BlockPorts = []Port{{"sctp", 25}} }, "is not N/tcp"},
		{"IPv6 nets", func(s *Spec) { s.Zones[0].Reach[2].Nets = []netip.Prefix{pfx("2001:db8::/32")} }, "not an IPv4 network"},
		{"IPv6 block", func(s *Spec) { s.BlockNets = []netip.Prefix{pfx("2001:db8::/32")} }, "not an IPv4 network"},
		{"supersede family", func(s *Spec) { s.Supersede = []string{"ip filter"} }, "not \"inet NAME\""},
		{"supersede own", func(s *Spec) { s.Supersede = []string{"inet htc_zygote"} }, "this table"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := sparkSpec()
			tc.edit(spec)
			_, err := Compile(spec)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want one with %q", err, tc.want)
			}
		})
	}
}

func TestSupersedeOnce(t *testing.T) {
	spec := sparkSpec()
	spec.Supersede = []string{"inet htc_ep", "inet htc_ep"}
	r, err := Compile(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.Supersede, []string{"inet htc_ep"}) {
		t.Errorf("Supersede = %v", r.Supersede)
	}
}

func TestMerge(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want string
	}{
		{nil, ""},
		{[]string{"10.0.0.0/8", "10.1.0.0/16"}, "10.0.0.0/8"},
		{[]string{"10.1.0.0/16", "10.0.0.0/8"}, "10.0.0.0/8"},
		{[]string{"10.0.0.0/9", "10.128.0.0/9"}, "10.0.0.0/8"},
		{[]string{"10.0.0.0/8", "11.0.0.0/8"}, "10.0.0.0/7"},
		{[]string{"10.0.0.0/8", "12.0.0.0/8"}, "10.0.0.0/8 12.0.0.0/8"},
		{[]string{"11.0.0.0/8", "12.0.0.0/8"}, "11.0.0.0-12.255.255.255"},
		{[]string{"192.0.2.1/32", "192.0.2.2/32"}, "192.0.2.1-192.0.2.2"},
		{[]string{"192.0.2.1/32"}, "192.0.2.1"},
		{[]string{"240.0.0.0/4", "255.255.255.255/32"}, "240.0.0.0/4"},
		{[]string{"0.0.0.0/0", "10.0.0.0/8"}, "0.0.0.0/0"},
		{[]string{"10.1.2.3/8"}, "10.0.0.0/8"},
	} {
		var nets []netip.Prefix
		for _, s := range tc.in {
			nets = append(nets, pfx(s))
		}
		var got []string
		for _, r := range merge(nets) {
			got = append(got, r.String())
		}
		if s := strings.Join(got, " "); s != tc.want {
			t.Errorf("merge(%v) = %q, want %q", tc.in, s, tc.want)
		}
	}
}

func TestParsePort(t *testing.T) {
	for _, s := range []string{"25/tcp", "53/udp", "65535/tcp"} {
		p, err := ParsePort(s)
		if err != nil || p.String() != s {
			t.Errorf("ParsePort(%q) = %v, %v", s, p, err)
		}
	}
	for _, s := range []string{"", "25", "0/tcp", "65536/tcp", "025/tcp", "25/sctp", "-1/udp", "25/TCP"} {
		if _, err := ParsePort(s); err == nil {
			t.Errorf("ParsePort(%q) succeeded", s)
		}
	}
	if _, err := ParsePorts([]string{"25/tcp", "x"}); err == nil {
		t.Error("ParsePorts took a bad port")
	}
}
