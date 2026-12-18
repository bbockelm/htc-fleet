package release

import (
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// isolated is sample() with two zoned bridge networks, in the shape of the
// Spark release.
func isolated() *Release {
	r := sample()
	r.Variables["pool"] = Variable{Type: "string", Default: ptr("cm.example.org"), Pattern: "[A-Za-z0-9.-]+"}
	nets := Variable{Type: "string", Default: ptr(""), Pattern: "([0-9.]+(/[0-9]+)?(,[0-9.]+(/[0-9]+)?)*)?"}
	r.Variables["allow_nets"], r.Variables["block_nets"] = nets, nets
	r.Networks = append(r.Networks,
		Network{Name: "htc-ep", Driver: "bridge", Options: map[string]string{bridgeOption: "htc-ep0"}},
		Network{Name: "chtc-jobs", Driver: "bridge", Options: map[string]string{bridgeOption: "chtc-jobs0"}})
	r.Components[1].Network = "htc-ep"
	r.Isolation = &Isolation{
		Zones: []Zone{
			{Name: "ep", Network: "htc-ep", Reach: []Reach{
				{Resolvers: true},
				{Host: "{{pool}}", Ports: []string{"9618/tcp"}, Pool: true},
				{Nets: "{{allow_nets}}"},
			}},
			{Name: "jobs", Network: "chtc-jobs", Reach: []Reach{{Resolvers: true}, {Nets: "{{allow_nets}}"}}},
		},
		Block:      &Block{Nets: "240.0.0.0/4,{{block_nets}}", Ports: []string{"25/tcp"}},
		Supersedes: []string{"inet chtc_spark", "inet htc_ep"},
	}
	return r
}

func TestIsolationValidate(t *testing.T) {
	if err := isolated().Validate(); err != nil {
		t.Fatal(err)
	}
	ok := map[string]func(*Release){
		"no isolation":       func(r *Release) { r.Isolation = nil },
		"no zones":           func(r *Release) { r.Isolation.Zones = nil },
		"no block":           func(r *Release) { r.Isolation.Block = nil },
		"zone without reach": func(r *Release) { r.Isolation.Zones[1].Reach = nil },
		"literal nets":       func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "10.1.2.0/24,192.168.7.7" },
		"IPv6 nets":          func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "fd00:1::/64,10.1.2.0/24,2001:db8::7" },
		"IPv6 block":         func(r *Release) { r.Isolation.Block.Nets = "2001:db8::/32,{{block_nets}}" },
		"nets with ports":    func(r *Release) { r.Isolation.Zones[0].Reach[2].Ports = []string{"443/tcp", "53/udp"} },
		"literal host":       func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "cm.example.org" },
		"host, not the pool": func(r *Release) {
			r.Isolation.Zones[0].Reach[1].Pool, r.Isolation.Zones[0].Reach[1].Ports = false, []string{"22/tcp"}
		},
		"host with hyphens":    func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "cm-1.x-y.example.org" },
		"host, numeric label":  func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "cm.123.example.org" },
		"host, longest label":  func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = strings.Repeat("a", 63) + ".org" },
		"bridge of 15 bytes":   func(r *Release) { r.Networks[1].Options[bridgeOption] = "htc-" + strings.Repeat("b", 11) },
		"chtc- bridge, 15":     func(r *Release) { r.Networks[2].Options[bridgeOption] = "chtc-" + strings.Repeat("b", 10) },
		"unzoned bridge alike": func(r *Release) { r.Networks[0].Options = map[string]string{bridgeOption: "other0"} },
		"highest port":         func(r *Release) { r.Isolation.Block.Ports = []string{"65535/udp"} },
		"supersedes chtc_":     func(r *Release) { r.Isolation.Supersedes = []string{"inet chtc_x"} },
		"two bridges, unzoned": func(r *Release) { r.Isolation.Zones = r.Isolation.Zones[:1] },
	}
	for name, change := range ok {
		r := isolated()
		change(r)
		if err := r.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, change := range map[string]func(*Release){
		"zone name":                func(r *Release) { r.Isolation.Zones[0].Name = "Ep" },
		"empty zone name":          func(r *Release) { r.Isolation.Zones[0].Name = "" },
		"repeated zone name":       func(r *Release) { r.Isolation.Zones[1].Name = "ep" },
		"unknown network":          func(r *Release) { r.Isolation.Zones[0].Network = "other" },
		"builtin network":          func(r *Release) { r.Isolation.Zones[0].Network = "bridge" },
		"network in two zones":     func(r *Release) { r.Isolation.Zones[1].Network = "htc-ep" },
		"not a bridge":             func(r *Release) { r.Isolation.Zones[0].Network = "jobs" },
		"no bridge name":           func(r *Release) { delete(r.Networks[1].Options, bridgeOption) },
		"bridge name too long":     func(r *Release) { r.Networks[1].Options[bridgeOption] = strings.Repeat("b", 16) },
		"bridge name with a slash": func(r *Release) { r.Networks[1].Options[bridgeOption] = "a/b" },
		"bridge in two zones":      func(r *Release) { r.Networks[2].Options[bridgeOption] = "htc-ep0" },
		"reach with nothing":       func(r *Release) { r.Isolation.Zones[0].Reach[0] = Reach{} },
		"resolvers and host":       func(r *Release) { r.Isolation.Zones[0].Reach[0].Host = "cm.example.org" },
		"host and nets":            func(r *Release) { r.Isolation.Zones[0].Reach[1].Nets = "10.0.0.0/8" },
		"resolvers with ports":     func(r *Release) { r.Isolation.Zones[0].Reach[0].Ports = []string{"53/udp"} },
		"host without ports":       func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = nil },
		"pool on another port":     func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"22/tcp"} },
		"pool on more ports":       func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"9618/tcp", "22/tcp"} },
		"pool on udp":              func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"9618/udp"} },
		"pool nets": func(r *Release) {
			r.Isolation.Zones[0].Reach[2].Pool, r.Isolation.Zones[0].Reach[2].Ports = true, []string{"9618/tcp"}
		},
		"pool resolvers": func(r *Release) { r.Isolation.Zones[0].Reach[0].Pool = true },
		"two pools": func(r *Release) {
			r.Isolation.Zones[1].Reach = append(r.Isolation.Zones[1].Reach, Reach{Host: "{{pool}}", Ports: []string{"9618/tcp"}, Pool: true})
		},
		"host undeclared variable":         func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "{{nope}}" },
		"host not a name":                  func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "cm example" },
		"host with a port":                 func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "cm.example.org:9618" },
		"nets undeclared variable":         func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "{{nope}}" },
		"nets not a network":               func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "10.0.0.0/33" },
		"nets IPv4 in IPv6":                func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "::ffff:10.0.0.1" },
		"nets IPv4 in IPv6 network":        func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "::ffff:10.0.0.0/104" },
		"nets with a zone":                 func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "fe80::1%eth0" },
		"nets IPv6 out of range":           func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "fd00::/129" },
		"block IPv4 in IPv6":               func(r *Release) { r.Isolation.Block.Nets = "::ffff:10.0.0.0/104" },
		"nets with a space":                func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "10.0.0.0/8, 192.168.0.0/16" },
		"port zero":                        func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"0/tcp"} },
		"port too high":                    func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"65536/tcp"} },
		"port without protocol":            func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"9618"} },
		"port other protocol":              func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"9618/sctp"} },
		"port upper case":                  func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"9618/TCP"} },
		"port leading zero":                func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"09618/tcp"} },
		"port with a sign":                 func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"+9618/tcp"} },
		"port range":                       func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"9618-9620/tcp"} },
		"block undeclared variable":        func(r *Release) { r.Isolation.Block.Nets = "{{nope}}" },
		"block bad network":                func(r *Release) { r.Isolation.Block.Nets = "240.0.0.0/4,x" },
		"block bad port":                   func(r *Release) { r.Isolation.Block.Ports = []string{"25"} },
		"supersedes other family":          func(r *Release) { r.Isolation.Supersedes = []string{"ip htc_ep"} },
		"supersedes other prefix":          func(r *Release) { r.Isolation.Supersedes = []string{"inet filter"} },
		"supersedes bare prefix":           func(r *Release) { r.Isolation.Supersedes = []string{"inet htc_"} },
		"supersedes no family":             func(r *Release) { r.Isolation.Supersedes = []string{"htc_ep"} },
		"supersedes odd characters":        func(r *Release) { r.Isolation.Supersedes = []string{"inet htc_a;b"} },
		"host IPv4 address":                func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "127.0.0.1" },
		"host link-local address":          func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "169.254.169.254" },
		"host decimal address":             func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "2130706433" },
		"host hex address":                 func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "0x7f000001" },
		"host hex last label 127.0x1":      func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "127.0x1" },
		"host hex last label 0x7f.0x1":     func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "0x7f.0x1" },
		"host hex last label 0x7f.0.0.0x1": func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "0x7f.0.0.0x1" },
		"host hex last label 127.0.0.0X1":  func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "127.0.0.0X1" },
		"host hex last label a.0x":         func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "a.0x" },
		"host short address":               func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "127.1" },
		"host localhost":                   func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "localhost" },
		"host LOCALHOST":                   func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "LOCALHOST" },
		"host under localhost":             func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "cm.localhost" },
		"host one label":                   func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "cm" },
		"host empty label":                 func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "a..b" },
		"host label starts with a hyphen":  func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "a.-b" },
		"host label ends with a hyphen":    func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "a-.b" },
		"host leading dot":                 func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = ".a.b" },
		"host trailing dot":                func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "a.b." },
		"host underscore":                  func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "a_b.example.org" },
		"host label too long":              func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = strings.Repeat("a", 64) + ".org" },
		"host name too long":               func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = strings.Repeat("a.", 127) + "org" },
		"nets only commas":                 func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "," },
		"nets only commas with ports":      func(r *Release) { r.Isolation.Zones[0].Reach[2] = Reach{Nets: ",,", Ports: []string{"22/tcp"}} },
		"bridge docker0":                   func(r *Release) { r.Networks[1].Options[bridgeOption] = "docker0" },
		"bridge eth0":                      func(r *Release) { r.Networks[1].Options[bridgeOption] = "eth0" },
		"bridge lo":                        func(r *Release) { r.Networks[1].Options[bridgeOption] = "lo" },
		"bridge dot":                       func(r *Release) { r.Networks[1].Options[bridgeOption] = "." },
		"bridge dot dot":                   func(r *Release) { r.Networks[1].Options[bridgeOption] = ".." },
		"bridge bare prefix":               func(r *Release) { r.Networks[1].Options[bridgeOption] = "htc-" },
		"bridge prefix without hyphen":     func(r *Release) { r.Networks[1].Options[bridgeOption] = "htcx0" },
		"bridge of another network":        func(r *Release) { r.Networks[0].Options = map[string]string{bridgeOption: "htc-ep0"} },
		"supersedes twice":                 func(r *Release) { r.Isolation.Supersedes = []string{"inet htc_ep", "inet htc_ep"} },
		"supersedes own table":             func(r *Release) { r.Isolation.Supersedes = []string{"inet htc_zygote"} },
	} {
		r := isolated()
		change(r)
		if err := r.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestIsolationRender(t *testing.T) {
	r := isolated()
	out, err := r.Render(map[string]string{"host_name": "a", "pool": "cm.chtc.wisc.edu", "allow_nets": "10.1.2.0/24,10.9.9.9"})
	if err != nil {
		t.Fatal(err)
	}
	iso := out.Isolation
	if got := iso.Zones[0].Reach[1]; got.Host != "cm.chtc.wisc.edu" || !slices.Equal(got.Ports, []string{"9618/tcp"}) {
		t.Errorf("host: %+v", got)
	}
	if iso.Zones[0].Reach[2].Nets != "10.1.2.0/24,10.9.9.9" || iso.Zones[1].Reach[1].Nets != "10.1.2.0/24,10.9.9.9" {
		t.Errorf("nets: %+v", iso.Zones)
	}
	if iso.Block.Nets != "240.0.0.0/4," {
		t.Errorf("block: %q", iso.Block.Nets)
	}
	if r.Isolation.Zones[0].Reach[1].Host != "{{pool}}" || r.Isolation.Block.Nets != "240.0.0.0/4,{{block_nets}}" {
		t.Error("Render changed its receiver")
	}
	out.Isolation.Zones[0].Reach[1].Ports[0] = "1/tcp"
	out.Isolation.Block.Ports[0] = "1/tcp"
	out.Isolation.Supersedes[0] = "x"
	if r.Isolation.Zones[0].Reach[1].Ports[0] != "9618/tcp" || r.Isolation.Block.Ports[0] != "25/tcp" || r.Isolation.Supersedes[0] != "inet chtc_spark" {
		t.Error("the rendered copy shares slices with the release")
	}
	nets, err := ParseNets(iso.Zones[0].Reach[2].Nets)
	if want := []netip.Prefix{netip.MustParsePrefix("10.1.2.0/24"), netip.MustParsePrefix("10.9.9.9/32")}; err != nil || !slices.Equal(nets, want) {
		t.Errorf("ParseNets: %v, %v", nets, err)
	}

	// A nets exception that renders to no network opens nothing, and is gone.
	r.Variables["allow_nets"] = Variable{Type: "string", Default: ptr("")}
	for _, empty := range []string{"", ",", ",,"} {
		out, err := r.Render(map[string]string{"host_name": "a", "allow_nets": empty})
		if err != nil {
			t.Fatalf("allow_nets %q: %v", empty, err)
		}
		if z := out.Isolation.Zones; len(z[0].Reach) != 2 || z[0].Reach[1].Host == "" || len(z[1].Reach) != 1 || !z[1].Reach[0].Resolvers {
			t.Errorf("allow_nets %q: %+v", empty, z)
		}
	}
	if len(r.Isolation.Zones[0].Reach) != 3 {
		t.Error("Render dropped from its receiver")
	}

	// Without isolation, the copy has none either.
	r.Isolation = nil
	if out, err := r.Render(map[string]string{"host_name": "a"}); err != nil || out.Isolation != nil {
		t.Errorf("without isolation: %+v, %v", out, err)
	}
}

// TestIsolationRenderChecksValues covers values that pass their variable's
// pattern but are not what the field needs.
func TestIsolationRenderChecksValues(t *testing.T) {
	r := isolated()
	r.Variables["pool"] = Variable{Type: "string", Default: ptr("cm.example.org")}
	for name, values := range map[string]map[string]string{
		"host with a port":        {"pool": "cm.example.org:9618"},
		"empty host":              {"pool": ""},
		"allow_nets out of range": {"allow_nets": "10.0.0.0/40"},
		"allow_nets address":      {"allow_nets": "300.1.1.1"},
		"block_nets address":      {"block_nets": "10..1"},
		"host address":            {"pool": "127.0.0.1"},
		"host decimal address":    {"pool": "2130706433"},
		"host localhost":          {"pool": "localhost"},
	} {
		values["host_name"] = "a"
		if _, err := r.Render(values); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseNets(t *testing.T) {
	got, err := ParseNets(",10.1.2.3/24,,192.168.0.1,")
	if want := []netip.Prefix{netip.MustParsePrefix("10.1.2.0/24"), netip.MustParsePrefix("192.168.0.1/32")}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %v, %v", got, err)
	}
	if got, err := ParseNets(""); err != nil || len(got) != 0 {
		t.Errorf("empty: %v, %v", got, err)
	}
	got, err = ParseNets("fd00:1::5/64,2001:db8::7,10.0.0.0/8")
	if want := []netip.Prefix{netip.MustParsePrefix("fd00:1::/64"), netip.MustParsePrefix("2001:db8::7/128"), netip.MustParsePrefix("10.0.0.0/8")}; err != nil || !slices.Equal(got, want) {
		t.Errorf("IPv6: %v, %v", got, err)
	}
	for _, bad := range []string{"::ffff:10.0.0.1", "::ffff:10.0.0.0/104", "fe80::1%eth0", "fd00::/129", "fd00::/", "10.0.0.0/33"} {
		if got, err := ParseNets(bad); err == nil {
			t.Errorf("%s: %v", bad, got)
		}
	}
}

// TestIsolationJSON checks the field names, which signed releases depend on.
func TestIsolationJSON(t *testing.T) {
	text := `{"zones":[{"name":"ep","network":"htc-ep","reach":[{"resolvers":true},{"host":"{{pool}}","pool":true,"ports":["9618/tcp"]},{"nets":"{{allow_nets}}"}]}],` +
		`"block":{"nets":"{{block_nets}}","ports":["25/tcp"]},"supersedes":["inet chtc_spark"]}`
	var iso Isolation
	if err := decode([]byte(text), &iso); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(&iso)
	if err != nil || string(data) != text {
		t.Errorf("round trip:\n%s\n%s, %v", data, text, err)
	}
}
