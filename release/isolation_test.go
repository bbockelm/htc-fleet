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
				{Host: "{{pool}}", Ports: []string{"9618/tcp"}},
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
		"no isolation":         func(r *Release) { r.Isolation = nil },
		"no zones":             func(r *Release) { r.Isolation.Zones = nil },
		"no block":             func(r *Release) { r.Isolation.Block = nil },
		"zone without reach":   func(r *Release) { r.Isolation.Zones[1].Reach = nil },
		"literal nets":         func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "10.1.2.0/24,192.168.7.7" },
		"nets with ports":      func(r *Release) { r.Isolation.Zones[0].Reach[2].Ports = []string{"443/tcp", "53/udp"} },
		"literal host":         func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "cm.example.org" },
		"address as host":      func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "192.0.2.1" },
		"bridge of 15 bytes":   func(r *Release) { r.Networks[1].Options[bridgeOption] = strings.Repeat("b", 15) },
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
		"zone name":                 func(r *Release) { r.Isolation.Zones[0].Name = "Ep" },
		"empty zone name":           func(r *Release) { r.Isolation.Zones[0].Name = "" },
		"repeated zone name":        func(r *Release) { r.Isolation.Zones[1].Name = "ep" },
		"unknown network":           func(r *Release) { r.Isolation.Zones[0].Network = "other" },
		"builtin network":           func(r *Release) { r.Isolation.Zones[0].Network = "bridge" },
		"network in two zones":      func(r *Release) { r.Isolation.Zones[1].Network = "htc-ep" },
		"not a bridge":              func(r *Release) { r.Isolation.Zones[0].Network = "jobs" },
		"no bridge name":            func(r *Release) { delete(r.Networks[1].Options, bridgeOption) },
		"bridge name too long":      func(r *Release) { r.Networks[1].Options[bridgeOption] = strings.Repeat("b", 16) },
		"bridge name with a slash":  func(r *Release) { r.Networks[1].Options[bridgeOption] = "a/b" },
		"bridge in two zones":       func(r *Release) { r.Networks[2].Options[bridgeOption] = "htc-ep0" },
		"reach with nothing":        func(r *Release) { r.Isolation.Zones[0].Reach[0] = Reach{} },
		"resolvers false":           func(r *Release) { r.Isolation.Zones[0].Reach[0].Resolvers = false },
		"resolvers and host":        func(r *Release) { r.Isolation.Zones[0].Reach[0].Host = "cm.example.org" },
		"host and nets":             func(r *Release) { r.Isolation.Zones[0].Reach[1].Nets = "10.0.0.0/8" },
		"resolvers with ports":      func(r *Release) { r.Isolation.Zones[0].Reach[0].Ports = []string{"53/udp"} },
		"host without ports":        func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = nil },
		"host undeclared variable":  func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "{{nope}}" },
		"host not a name":           func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "cm example" },
		"host with a port":          func(r *Release) { r.Isolation.Zones[0].Reach[1].Host = "cm.example.org:9618" },
		"nets undeclared variable":  func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "{{nope}}" },
		"nets not a network":        func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "10.0.0.0/33" },
		"nets IPv6":                 func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "fd00::/8" },
		"nets IPv4 in IPv6":         func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "::ffff:10.0.0.1" },
		"nets with a space":         func(r *Release) { r.Isolation.Zones[0].Reach[2].Nets = "10.0.0.0/8, 192.168.0.0/16" },
		"port zero":                 func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"0/tcp"} },
		"port too high":             func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"65536/tcp"} },
		"port without protocol":     func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"9618"} },
		"port other protocol":       func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"9618/sctp"} },
		"port upper case":           func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"9618/TCP"} },
		"port leading zero":         func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"09618/tcp"} },
		"port with a sign":          func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"+9618/tcp"} },
		"port range":                func(r *Release) { r.Isolation.Zones[0].Reach[1].Ports = []string{"9618-9620/tcp"} },
		"block undeclared variable": func(r *Release) { r.Isolation.Block.Nets = "{{nope}}" },
		"block bad network":         func(r *Release) { r.Isolation.Block.Nets = "240.0.0.0/4,x" },
		"block bad port":            func(r *Release) { r.Isolation.Block.Ports = []string{"25"} },
		"supersedes other family":   func(r *Release) { r.Isolation.Supersedes = []string{"ip htc_ep"} },
		"supersedes other prefix":   func(r *Release) { r.Isolation.Supersedes = []string{"inet filter"} },
		"supersedes bare prefix":    func(r *Release) { r.Isolation.Supersedes = []string{"inet htc_"} },
		"supersedes no family":      func(r *Release) { r.Isolation.Supersedes = []string{"htc_ep"} },
		"supersedes odd characters": func(r *Release) { r.Isolation.Supersedes = []string{"inet htc_a;b"} },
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
}

// TestIsolationJSON checks the field names, which signed releases depend on.
func TestIsolationJSON(t *testing.T) {
	text := `{"zones":[{"name":"ep","network":"htc-ep","reach":[{"resolvers":true},{"host":"{{pool}}","ports":["9618/tcp"]},{"nets":"{{allow_nets}}"}]}],` +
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
