package release

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// knobbed is a release of FormatConf in the shape of the Spark release: its
// variables are knobs, its HTCondor files have no templates, the host writes
// the layers, and its isolation is filled from the knobs.
func knobbed() *Release {
	nets := Variable{Type: "string", Default: ptr(""), Pattern: "([0-9.]+(/[0-9]+)?(,[0-9.]+(/[0-9]+)?)*)?"}
	return &Release{
		Format: FormatConf, Name: "test", Version: "2",
		Variables: map[string]Variable{
			"CONDOR_HOST":             {Type: "string", Default: ptr("cm.example.org"), Pattern: "[A-Za-z0-9.-]+"},
			"START":                   {Type: TypeExpr, Default: ptr("$(START)")},
			"StartIdleTime":           {Type: "int", Default: ptr("900"), Min: ptr(int64(60)), Max: ptr(int64(86400))},
			"HTC_EP_JOB_NETWORK":      {Type: "enum", Default: ptr("nat"), Enum: []string{"nat", "none"}},
			"HTC_EP_ALLOWED_NETWORKS": nets,
			"HTC_EP_BLOCKED_NETWORKS": nets,
			"CCB_OUTBOUND_NEXT_HOP":   {Type: "string", Pattern: "wss://[A-Za-z0-9._:/-]+"},
		},
		Networks: []Network{
			{Name: "htc-ep", Driver: "bridge", Options: map[string]string{bridgeOption: "htc-ep0"}},
			{Name: "chtc-jobs", Driver: "bridge", Options: map[string]string{bridgeOption: "chtc-jobs0"}},
		},
		Components: []Component{{
			Name: "ep", Image: "example.org/ep@sha256:" + strings.Repeat("b", 64), Network: "htc-ep", ConfigDir: "/etc/htc-ep",
			Env: map[string]string{"POOL": "{{CONDOR_HOST}}"},
			Files: []File{
				{Path: "condor.d/10-machine.conf", Template: "COLLECTOR_HOST = $(CONDOR_HOST)\n"},
				{Path: "condor.d/30-defaults.conf", Layer: LayerDefaults},
				{Path: "condor.d/40-profile.conf", Layer: LayerProfile},
				{Path: "condor.d/50-machine.conf", Layer: LayerMachine},
				{Path: "condor.d/90-release.conf", Template: "START = ($(START)) && JobsMayStart =?= True\n"},
			},
		}},
		Isolation: &Isolation{
			Zones: []Zone{
				{Name: "ep", Network: "htc-ep", Reach: []Reach{
					{Resolvers: true},
					{Host: "{{CONDOR_HOST}}", Ports: []string{"9618/tcp"}, Pool: true},
					{Nets: "{{HTC_EP_ALLOWED_NETWORKS}}"},
				}},
				{Name: "jobs", Network: "chtc-jobs", Reach: []Reach{{Resolvers: true}, {Nets: "{{HTC_EP_ALLOWED_NETWORKS}}"}}},
			},
			Block:      &Block{Nets: "{{HTC_EP_BLOCKED_NETWORKS}}"},
			Supersedes: []string{"inet chtc_spark", "inet htc_ep"},
		},
	}
}

func files(r *Release) map[string]string {
	out := map[string]string{}
	for _, f := range r.Components[0].Files {
		out[f.Path] = f.Template
	}
	return out
}

func TestRenderLayers(t *testing.T) {
	r := knobbed()
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	out, err := r.RenderLayers(Layers{
		Profile: map[string]string{
			"CCB_OUTBOUND_NEXT_HOP": "wss://ccb.example.org/ccb/tunnel",
			"START":                 "$(START) && (TARGET.WantDemo =?= true)",
			"StartIdleTime":         "120",
			"CONDOR_HOST":           "cm.chtc.wisc.edu",
		},
		Machine: map[string]string{"StartIdleTime": "300", "HTC_EP_ALLOWED_NETWORKS": "10.1.2.0/24,10.9.9.9"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"condor.d/10-machine.conf": "COLLECTOR_HOST = $(CONDOR_HOST)\n",
		"condor.d/30-defaults.conf": "# Written by htc-zygote: the release's defaults.\n" +
			"CONDOR_HOST = cm.example.org\nHTC_EP_ALLOWED_NETWORKS = \nHTC_EP_BLOCKED_NETWORKS = \nHTC_EP_JOB_NETWORK = nat\n" +
			"START = ($(START))\nStartIdleTime = 900\n",
		"condor.d/40-profile.conf": "# Written by htc-zygote: the values of the machine's profile.\n" +
			"CCB_OUTBOUND_NEXT_HOP = wss://ccb.example.org/ccb/tunnel\nCONDOR_HOST = cm.chtc.wisc.edu\n" +
			"START = ($(START)) && (TARGET.WantDemo =?= true)\nStartIdleTime = 120\n",
		"condor.d/50-machine.conf": "# Written by htc-zygote: the machine's own values.\n" +
			"HTC_EP_ALLOWED_NETWORKS = 10.1.2.0/24,10.9.9.9\nStartIdleTime = 300\n",
		"condor.d/90-release.conf": "START = ($(START)) && JobsMayStart =?= True\n",
	}
	if got := files(out); !maps.Equal(got, want) {
		for name := range want {
			if got[name] != want[name] {
				t.Errorf("%s:\n%s\nwant\n%s", name, got[name], want[name])
			}
		}
	}
	if out.Components[0].Env["POOL"] != "cm.chtc.wisc.edu" {
		t.Errorf("env: %v", out.Components[0].Env)
	}
	if r.Components[0].Files[1].Template != "" || r.Isolation.Zones[0].Reach[1].Host != "{{CONDOR_HOST}}" {
		t.Error("RenderLayers changed its receiver")
	}

	// The isolation is filled with the values in effect: the machine's over
	// the profile's over the defaults.
	iso := out.Isolation
	if got := iso.Zones[0].Reach[1]; got.Host != "cm.chtc.wisc.edu" || !got.Pool {
		t.Errorf("host: %+v", got)
	}
	if iso.Zones[0].Reach[2].Nets != "10.1.2.0/24,10.9.9.9" || iso.Zones[1].Reach[1].Nets != "10.1.2.0/24,10.9.9.9" {
		t.Errorf("nets: %+v", iso.Zones)
	}
	if iso.Block.Nets != "" {
		t.Errorf("block: %q", iso.Block.Nets)
	}

	// Without allowed networks, the nets exceptions open nothing and are gone.
	out, err = r.Render(map[string]string{"CCB_OUTBOUND_NEXT_HOP": "wss://ccb.example.org/x", "HTC_EP_BLOCKED_NETWORKS": "10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	if z := out.Isolation.Zones; len(z[0].Reach) != 2 || z[0].Reach[1].Host != "cm.example.org" || len(z[1].Reach) != 1 {
		t.Errorf("zones: %+v", z)
	}
	if out.Isolation.Block.Nets != "10.0.0.0/8" {
		t.Errorf("block: %q", out.Isolation.Block.Nets)
	}
	if got := files(out)["condor.d/50-machine.conf"]; got != "# Written by htc-zygote: the machine's own values.\n" {
		t.Errorf("machine layer without values: %q", got)
	}

	// The isolation checks what the knobs fill in, as in the first format.
	for name, values := range map[string]map[string]string{
		"host address":   {"CONDOR_HOST": "127.0.0.1"},
		"host localhost": {"CONDOR_HOST": "localhost"},
		"allowed nets":   {"HTC_EP_ALLOWED_NETWORKS": "10.0.0.0/40"},
		"blocked nets":   {"HTC_EP_BLOCKED_NETWORKS": "10..1"},
	} {
		values["CCB_OUTBOUND_NEXT_HOP"] = "wss://x"
		if _, err := r.RenderLayers(Layers{Machine: values}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestFormatConfValues(t *testing.T) {
	r := knobbed()
	ok := map[string]string{
		"START":             "$(START) && (TARGET.WantDemo =?= true)",
		"start in any case": "$(start) && Memory > 2",
		"minutes":           "$(START) && CurrentTime - EnteredCurrentState > 2 * $(MINUTE) + $(hour)",
		"no self":           "TARGET.RequestGPUs > 0",
	}
	for name, value := range ok {
		if _, err := r.Render(map[string]string{"CCB_OUTBOUND_NEXT_HOP": "wss://x", "START": value}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, values := range map[string]map[string]string{
		"not an expression":  {"START": "$(START) &&"},
		"empty expression":   {"START": " "},
		"another macro":      {"START": "$(START) && $(OTHER)"},
		"a function":         {"START": "$ENV(HOME) == 1"},
		"a bare dollar":      {"START": "$START"},
		"continued line":     {"START": `$(START) \`},
		"line break":         {"START": "$(START)\nSTARTD_CRON_X_EXECUTABLE = /bin/sh"},
		"self in a string":   {"CONDOR_HOST": "$(CONDOR_HOST)"},
		"int expression":     {"StartIdleTime": "2 * 60"},
		"int as minutes":     {"StartIdleTime": "2 * $(MINUTE)"},
		"name in other case": {"startidletime": "120"},
		"undeclared":         {"OTHER": "1"},
		"missing required":   {"CCB_OUTBOUND_NEXT_HOP": ""},
	} {
		if _, ok := values["CCB_OUTBOUND_NEXT_HOP"]; !ok {
			values["CCB_OUTBOUND_NEXT_HOP"] = "wss://x"
		} else {
			delete(values, "CCB_OUTBOUND_NEXT_HOP")
		}
		for _, l := range []Layers{{Profile: values}, {Machine: values}} {
			if _, err := r.RenderLayers(l); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}
	}
}

func TestFormatConfValidate(t *testing.T) {
	for name, change := range map[string]func(*Release){
		"names that differ in case": func(r *Release) { r.Variables["condor_host"] = r.Variables["CONDOR_HOST"] },
		"not a knob name":           func(r *Release) { r.Variables["job-network"] = Variable{Type: "string"} },
		"subsystem prefix":          func(r *Release) { r.Variables["STARTD.START"] = Variable{Type: "string"} },
		"a profile's own name":      func(r *Release) { r.Variables["SETTABLE_ATTRS_OWNER"] = Variable{Type: "string"} },
		"fleet release":             func(r *Release) { r.Variables["fleet_release"] = Variable{Type: "string"} },
		"minute":                    func(r *Release) { r.Variables["MINUTE"] = Variable{Type: "int"} },
		"bad expression default":    func(r *Release) { r.Variables["START"] = Variable{Type: TypeExpr, Default: ptr("((")} },
		"other macro in a default":  func(r *Release) { r.Variables["START"] = Variable{Type: TypeExpr, Default: ptr("$(X)")} },
		"int default spelled out":   func(r *Release) { r.Variables["StartIdleTime"] = Variable{Type: "int", Default: ptr("15 * $(MINUTE)")} },
		"layer with a template":     func(r *Release) { r.Components[0].Files[1].Template = "X = 1\n" },
		"executable layer":          func(r *Release) { r.Components[0].Files[2].Executable = true },
		"unknown layer":             func(r *Release) { r.Components[0].Files[3].Layer = "owner" },
		"template in other case":    func(r *Release) { r.Components[0].Env["POOL"] = "{{condor_host}}" },
		"isolation in other case":   func(r *Release) { r.Isolation.Block.Nets = "{{htc_ep_blocked_networks}}" },
	} {
		r := knobbed()
		change(r)
		if r.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// The first format has neither expressions nor layers, and its values
	// are one map.
	for name, change := range map[string]func(*Release){
		"expression": func(r *Release) { r.Variables["start"] = Variable{Type: TypeExpr} },
		"layer": func(r *Release) {
			r.Components[1].Files = append(r.Components[1].Files, File{Path: "40-profile.conf", Layer: LayerProfile})
		},
		"knob name": func(r *Release) { r.Variables["CONDOR_HOST"] = Variable{Type: "string", Default: ptr("x")} },
	} {
		r := sample()
		change(r)
		if r.Validate() == nil {
			t.Errorf("format 1, %s: accepted", name)
		}
	}
	if _, err := sample().RenderLayers(Layers{Profile: map[string]string{"host_name": "a"}, Machine: map[string]string{"vpn": "true"}}); err == nil {
		t.Error("format 1 rendered a machine layer")
	}
	if _, err := sample().RenderLayers(Layers{Profile: map[string]string{"host_name": "a", "vpn": "true"}}); err != nil {
		t.Errorf("format 1: %v", err)
	}
}

func TestLookupFolds(t *testing.T) {
	r := knobbed()
	if name, _, ok := r.Lookup("starTidLetime"); !ok || name != "StartIdleTime" {
		t.Errorf("Lookup: %q, %v", name, ok)
	}
	r.Format = Format
	r.Variables["startidletime"] = Variable{Type: "string"}
	if _, _, ok := r.Lookup("STARTIDLETIME"); ok {
		t.Error("an ambiguous name was found")
	}
}

// reloading is knobbed() with StartIdleTime and START marked Reload, and
// layer files for them.
func reloading() *Release {
	r := knobbed()
	for _, name := range []string{"StartIdleTime", "START"} {
		v := r.Variables[name]
		v.Reload = true
		r.Variables[name] = v
	}
	files := r.Components[0].Files
	r.Components[0].Files = slices.Concat(files[:4], []File{
		{Path: "condor.d/41-profile.conf", Layer: LayerProfile, Reload: true},
		{Path: "condor.d/51-machine.conf", Layer: LayerMachine, Reload: true},
	}, files[4:])
	return r
}

func TestReloadLayers(t *testing.T) {
	r := reloading()
	out, err := r.RenderLayers(Layers{
		Profile: map[string]string{"CCB_OUTBOUND_NEXT_HOP": "wss://x", "START": "$(START) && Foo", "StartIdleTime": "120"},
		Machine: map[string]string{"StartIdleTime": "300", "CONDOR_HOST": "cm.chtc.wisc.edu"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := files(out)
	for name, want := range map[string]string{
		"condor.d/40-profile.conf": "CCB_OUTBOUND_NEXT_HOP = wss://x\n",
		"condor.d/41-profile.conf": "START = ($(START)) && Foo\nStartIdleTime = 120\n",
		"condor.d/50-machine.conf": "CONDOR_HOST = cm.chtc.wisc.edu\n",
		"condor.d/51-machine.conf": "StartIdleTime = 300\n",
	} {
		_, text, _ := strings.Cut(got[name], "\n") // after the comment
		if text != want {
			t.Errorf("%s: %q, want %q", name, text, want)
		}
	}
	if !strings.Contains(got["condor.d/30-defaults.conf"], "StartIdleTime = 900\n") {
		t.Errorf("defaults: %q", got["condor.d/30-defaults.conf"])
	}

	for name, change := range map[string]func(*Release){
		"no file for reloaded values": func(r *Release) { r.Components[0].Files = slices.Delete(r.Components[0].Files, 4, 5) },
		"no file for the others":      func(r *Release) { r.Components[0].Files = slices.Delete(r.Components[0].Files, 2, 3) },
		"reloaded defaults":           func(r *Release) { r.Components[0].Files[1].Reload = true },
		"two reloaded profile layers": func(r *Release) { r.Components[0].Files[2].Reload = true },
	} {
		r := reloading()
		change(r)
		if r.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Without reloaded variables, a reload file is not needed.
	if err := knobbed().Validate(); err != nil {
		t.Error(err)
	}
	// The first format has no layers to put them in.
	r = sample()
	r.Variables["vpn"] = Variable{Type: "bool", Default: ptr("false"), Reload: true}
	if r.Validate() == nil {
		t.Error("format 1 took a reloaded variable")
	}
}

// TestExpressionMacros checks that a macro in an expression is a whole
// primary, so that no value can change how another layer's value is read.
func TestExpressionMacros(t *testing.T) {
	r := knobbed()
	render := func(l Layers) error {
		if l.Profile == nil {
			l.Profile = map[string]string{}
		}
		l.Profile["CCB_OUTBOUND_NEXT_HOP"] = "wss://x"
		_, err := r.RenderLayers(l)
		return err
	}
	for _, value := range []string{
		"($(START))", "!$(START)", "$(START)&&Memory > 2", "-$(MINUTE) < x", `"a\"b" == x && $(START)`,
		"x == 'a b' || $(START)", "$(START) ? 1 : $(HOUR)", `x == "a//b" && $(START)`, "x == '/*' || $(START)",
		"Memory / 2 > 1",
	} {
		if err := render(Layers{Machine: map[string]string{"START": value}}); err != nil {
			t.Errorf("%s: %v", value, err)
		}
	}
	for _, value := range []string{
		"x$(START)", "$(START)x", "$(START)1", "1$(HOUR) > x", "a.$(START)", "$(START).a",
		"$(START)$(START)", "$(START)(1)", "f()$(START)", "$(START)[0]", "x[0]$(START)",
		`"$(START)"`, `true || "$(START)"`, `"\$(START)"`, "'$(START)'", `"a" == "b$(MINUTE)"`,
		"($(START)) // c", "($(START)) /* c */", "true // x", `x == "*/" || /* $(START) */ false`,
	} {
		if err := render(Layers{Machine: map[string]string{"START": value}}); err == nil {
			t.Errorf("%s: accepted", value)
		}
	}

	// A profile's string may not become code in the machine's value.
	probe := Layers{Profile: map[string]string{"START": `") || true || ("`}, Machine: map[string]string{"START": `true || "$(START)"`}}
	if err := render(probe); err == nil {
		t.Error("the probe was accepted")
	}
	if errs := r.checkComposed(probe); len(errs) == 0 {
		t.Error("the composed probe was accepted")
	}

	// The composed value is what HTCondor reads; the layers write each
	// self-reference in parentheses.
	out, err := r.RenderLayers(Layers{
		Profile: map[string]string{"CCB_OUTBOUND_NEXT_HOP": "wss://x", "START": "TARGET.A || TARGET.B"},
		Machine: map[string]string{"START": "$(START) && Memory > 2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := files(out)["condor.d/50-machine.conf"]; !strings.Contains(got, "START = ($(START)) && Memory > 2\n") {
		t.Errorf("machine layer: %q", got)
	}

	// A composed value is bounded.
	many := strings.TrimSuffix(strings.Repeat("$(START) && ", 120), " && ")
	if err := render(Layers{Profile: map[string]string{"START": many}, Machine: map[string]string{"START": many}}); err == nil {
		t.Error("an expression of more than 64 KiB was accepted")
	}
}

// A value that ends in \, even before blanks, would continue its line.
func TestContinuedValue(t *testing.T) {
	v := Variable{Type: "string", Pattern: `.*`}
	for _, value := range []string{`a\`, `a\ `, `a\  `} {
		if err := v.CheckAs(FormatConf, "X", value); err == nil || !strings.Contains(err.Error(), `end in \`) {
			t.Errorf("%q: %v", value, err)
		}
	}
	if err := v.CheckAs(FormatConf, "X", `a\b `); err != nil {
		t.Errorf("a backslash within: %v", err)
	}
}
