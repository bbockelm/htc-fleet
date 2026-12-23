package server

import (
	"log/slog"
	"maps"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
	"github.com/bbockelm/htc-fleet/release"
)

func TestLimitWithin(t *testing.T) {
	type check struct {
		value string
		ok    bool
	}
	for _, c := range []struct {
		name   string
		l      limit
		checks []check
	}{
		{"higher gives less", limit{giving: giving{way: wayAtLeast}, value: "120"},
			[]check{{"120", true}, {"121", true}, {"86400", true}, {"119", false}, {"0", false}, {"-5", false}, {"soon", false}}},
		{"lower gives less", limit{giving: giving{way: wayAtMost}, value: "3600"},
			[]check{{"3600", true}, {"0", true}, {"3601", false}, {"x", false}}},
		{"ordered", limit{giving: knobGiving["HTC_EP_JOB_NETWORK"], value: "vpn"},
			[]check{{"vpn", true}, {"none", true}, {"nat", false}, {"other", false}, {"", false}}},
		{"ordered, least", limit{giving: knobGiving["HTC_EP_JOB_NETWORK"], value: "none"},
			[]check{{"none", true}, {"vpn", false}, {"nat", false}}},
		{"ordered, most", limit{giving: knobGiving["HTC_EP_JOB_NETWORK"], value: "nat"},
			[]check{{"nat", true}, {"vpn", true}, {"none", true}}},
		{"ordered, unknown limit", limit{giving: knobGiving["HTC_EP_JOB_NETWORK"], value: "other"},
			[]check{{"other", true}, {"none", false}}},
		{"subset", limit{giving: giving{way: waySubset}, value: "10.0.0.0/8,2001:db8::/32"}, []check{
			{"", true},
			{"10.0.0.0/8", true},
			{"10.1.0.0/16", true},
			{"10.1.2.3", true},
			{" 10.1.0.0/16 , 10.2.0.0/16 ", true},
			{"2001:db8:1::/48", true},
			{"2001:db8::1", true},
			{"10.1.0.0/16,192.168.1.0/24", false},
			{"8.0.0.0/6", false}, // overlaps 10.0.0.0/8 without being in it
			{"10.0.0.0/7", false},
			{"2001:db8::/31", false},
			{"2001:db9::/32", false},
			{"::/0", false},
			{"0.0.0.0/0", false},
			{"::ffff:10.0.0.1", false},
			{"10.0.0.0/33", false},
		}},
		{"subset of none", limit{giving: giving{way: waySubset}, value: ""},
			[]check{{"", true}, {"10.0.0.1", false}}},
		{"subset covered by two", limit{giving: giving{way: waySubset}, value: "10.0.0.0/25,10.0.0.128/25,fd00::/9,fd80::/9"},
			[]check{{"10.0.0.0/24", true}, {"10.0.0.0/23", false}, {"fd00::/8", true}, {"fc00::/7", false}}},
		{"superset", limit{giving: giving{way: waySuperset}, value: "192.168.0.0/16,fd00::/8"}, []check{
			{"192.168.0.0/16,fd00::/8", true},
			{"192.168.0.0/16,fd00::/8,172.16.0.0/12", true},
			{"0.0.0.0/0,::/0", true},
			{"192.168.0.0/15,fc00::/7", true},
			{"192.168.0.0/17,192.168.128.0/17,fd00::/9,fd80::/9", true},
			{"192.168.0.0/17,fd00::/8", false},
			{"192.168.0.0/16", false},
			{"192.0.0.0/8,fe00::/8", false},
			{"", false},
			{"10.0.0.0/8", false},
		}},
		{"superset of none", limit{giving: giving{way: waySuperset}, value: ""},
			[]check{{"", true}, {"10.0.0.0/8", true}, {"nonsense", false}}},
		{"hours", limit{giving: knobGiving["HTC_EP_LENDING_HOURS"], value: "Mon-Fri 18:00-08:00, Sat-Sun"}, []check{
			{"Mon-Fri 18:00-08:00, Sat-Sun", true},
			{"sat-sun", true},
			{"Fri 18:00-08:00", true},
			{"Mon-Fri 20:00-06:00", true},
			{"never", true},
			{"Sun 20:00-06:00", false}, // Monday morning is not lent
			{"Mon-Fri 17:00-08:00", false},
			{"", false},
			{"Monday", false},
		}},
		{"hours, every hour", limit{giving: knobGiving["HTC_EP_LENDING_HOURS"], value: ""},
			[]check{{"", true}, {"Mon-Sun", true}, {"Mon 09:00-17:00", true}, {"Mon,", false}}},
		{"hours, never", limit{giving: knobGiving["HTC_EP_LENDING_HOURS"], value: "never"},
			[]check{{"never", true}, {"NEVER", true}, {"Mon 09:00-09:01", false}}},
	} {
		for _, k := range c.checks {
			if got := c.l.within(k.value); got != k.ok {
				t.Errorf("%s: within(%q) = %v, want %v", c.name, k.value, got, k.ok)
			}
		}
	}
}

func TestLimitTighter(t *testing.T) {
	for _, c := range []struct {
		way          way
		limit, value string
		want         string
	}{
		{wayAtLeast, "900", "600", "900"},
		{wayAtMost, "600", "1800", "600"},
		{wayOrder, "none", "vpn", "none"},
		// What both allow.
		{waySubset, "10.1.2.0/24,192.168.0.0/16", "10.1.0.0/16,192.168.0.0/16,172.16.0.0/12", "10.1.2.0/24,192.168.0.0/16"},
		{waySubset, "2001:db8:1::/48", "2001:db8::/32,10.0.0.0/8", "2001:db8:1::/48"},
		{waySubset, "10.0.0.0/8", "8.0.0.0/6", "10.0.0.0/8"},
		{waySubset, "10.0.0.0/8", "192.168.0.0/16", ""},
		// What either blocks.
		{waySuperset, "10.0.0.0/8,172.16.0.0/12", "10.0.0.0/9,fd00::/8", "fd00::/8,10.0.0.0/8,172.16.0.0/12"},
		{waySuperset, "10.0.0.0/8", "", "10.0.0.0/8"},
		// What cannot be read gives way to the limit.
		{waySuperset, "10.0.0.0/8", "nonsense", "10.0.0.0/8"},
		// The hours of both, which may be none.
		{wayHours, "Mon-Fri 18:00-08:00, Sat-Sun", "Sun 20:00-06:00", "Sun 20:00-00:00"},
		{wayHours, "Mon-Fri 18:00-08:00", "", "Mon 18:00-08:00, Tue 18:00-08:00, Wed 18:00-08:00, Thu 18:00-08:00, Fri 18:00-08:00"},
		{wayHours, "Sat-Sun", "Mon-Fri", "never"},
		{wayHours, "Sat-Sun", "Monday", "Sat-Sun"},
	} {
		l := limit{giving: giving{way: c.way, order: knobGiving["HTC_EP_JOB_NETWORK"].order}, value: c.limit}
		if l.within(c.value) {
			t.Errorf("%s %q: %q is within", c.way, c.limit, c.value)
		}
		got := l.tighter(c.value)
		if got != c.want {
			t.Errorf("%s %q: tighter(%q) = %q, want %q", c.way, c.limit, c.value, got, c.want)
		}
		if !l.within(got) {
			t.Errorf("%s %q: tighter(%q) = %q, which is not within", c.way, c.limit, c.value, got)
		}
	}
}

func TestLimitRefusal(t *testing.T) {
	for _, c := range []struct {
		l     limit
		value string
		want  string
	}{
		{limit{giving: giving{way: wayAtLeast}, kind: kindDuration, value: "120", fromProfile: true}, "60",
			"The profile's value is 2m. You can only choose a value that gives the same or less: 2m or longer."},
		{limit{giving: giving{way: wayAtMost}, kind: kindDuration, value: "14280"}, "20000",
			"The default is 3h58m. You can only choose a value that gives the same or less: 3h58m or shorter."},
		{limit{giving: giving{way: wayAtLeast}, kind: kindMegabytes, value: "24576", fromProfile: true}, "1024",
			"The profile's value is 24 GB. You can only choose a value that gives the same or less: 24 GB or more."},
		{limit{giving: giving{way: wayAtMost}, value: "5", fromProfile: true}, "6",
			"The profile's value is 5. You can only choose a value that gives the same or less: 5 or less."},
		{limit{giving: knobGiving["HTC_EP_JOB_NETWORK"], value: "vpn", fromProfile: true, enum: []string{"vpn", "none"}}, "nat",
			"The profile's value is vpn. You can only choose a value that gives the same or less: vpn or none."},
		{limit{giving: knobGiving["HTC_EP_JOB_NETWORK"], value: "nat", fromProfile: true, enum: []string{"nat", "none"}}, "x",
			"The profile's value is nat. You can only choose a value that gives the same or less: nat or none."},
		{limit{giving: giving{way: waySubset}, kind: kindNetworks, value: "10.0.0.0/8,2001:db8::/32", fromProfile: true}, "10.1.0.0/16,192.168.1.5",
			"The profile's value is 10.0.0.0/8, 2001:db8::/32. You can only choose a value that gives the same or less: networks within these. 192.168.1.5 is not within it."},
		{limit{giving: giving{way: waySubset}, kind: kindNetworks, value: ""}, "10.0.0.0/8",
			"The default is none. You can only choose a value that gives the same or less: no networks. 10.0.0.0/8 is not within it."},
		{limit{giving: giving{way: waySuperset}, kind: kindNetworks, value: "192.168.0.0/16", fromProfile: true}, "192.168.0.0/17",
			"The profile's value is 192.168.0.0/16. You can only choose a value that gives the same or less: these networks and any others. 192.168.0.0/16 is missing."},
		{limit{giving: giving{way: waySubset}, kind: kindNetworks, value: "10.0.0.0/8", fromProfile: true}, "10.1.0.0/16,10.0.0.0/08",
			"The profile's value is 10.0.0.0/8. You can only choose a value that gives the same or less: networks within these. 10.0.0.0/08 is not an IPv4 or IPv6 network."},
		{limit{giving: giving{way: wayAdds}, name: "START", value: "$(START) && (x)", fromProfile: true}, "$(START) || true",
			"You can only add conditions to the profile's START, written as $(START) && (conditions)."},
		{limit{giving: giving{way: wayAdds}, name: "START", value: "$(START)"}, "true",
			"You can only add conditions to the default START, written as $(START) && (conditions)."},
		{limit{giving: giving{way: wayExact}, kind: kindDuration, value: "120", fromProfile: true}, "600",
			"The profile's value is 2m. You can only choose the same value."},
		{limit{giving: knobGiving["HTC_EP_LENDING_HOURS"], kind: kindHours, value: "Sat-Sun", fromProfile: true}, "Fri-Sun",
			"The profile's value is Sat-Sun. You can only choose a value that gives the same or less: hours within these."},
		{limit{giving: knobGiving["HTC_EP_LENDING_HOURS"], kind: kindHours, value: ""}, "Monday",
			`The default is every hour. You can only choose a value that gives the same or less: hours within these. "Monday" is not a day; write Mon, Tue, Wed, Thu, Fri, Sat or Sun.`},
	} {
		if got := c.l.refusal(c.value); got != c.want {
			t.Errorf("refusal(%q) =\n%s\nwant\n%s", c.value, got, c.want)
		}
	}
}

func TestAddsConditions(t *testing.T) {
	for value, ok := range map[string]bool{
		"$(START) && (TARGET.WantTest =?= true)":     true,
		"$(start) && ( a || b )":                     true,
		"  $(START)&&(x)  ":                          true,
		"$(START) && ((a) && (b))":                   true,
		`$(START) && (Owner == ")" || Owner == "(")`: true,
		"$(START) && ($(START) || true)":             true, // no more than $(START)
		"$(START) || (x)":                            false,
		"$(START) && (x) || true":                    false,
		"$(START) && (x) && (y)":                     false,
		"$(START) && (x) || $(START)":                false,
		"$(START) && (x)) || ((y)":                   false,
		"$(START) && x":                              false,
		"$(START) && (x":                             false,
		"$(START) && ()":                             false,
		"(x) && $(START)":                            false,
		"x && $(START) && (y)":                       false,
		"$(START)":                                   false,
		"$(START) && $(START)":                       false,
		"$(OTHER) && (x)":                            false,
		"true":                                       false,
		"":                                           false,
		"! $(START) && (x)":                          false,
		"$(START) ? (true) : (x)":                    false,
	} {
		if got := addsConditions("START", value); got != ok {
			t.Errorf("addsConditions(%q) = %v, want %v", value, got, ok)
		}
	}
}

// limitRelease is release k 1, whose knobs have directions.
func limitRelease() *release.Release {
	r := knobRelease()
	r.Variables = map[string]release.Variable{
		"START":                     {Type: release.TypeExpr, Default: ptr("$(START)")},
		"CONDOR_HOST":               {Type: "string", Default: ptr("cm.example.org")},
		"StartIdleTime":             {Type: "int", Default: ptr("900"), Min: ptr(int64(60))},
		"DrainRetirement":           {Type: "int", Default: ptr("14280")},
		"RESERVED_MEMORY":           {Type: "int", Default: ptr("24576")},
		"HTC_EP_PELICAN_CACHE_SIZE": {Type: "int", Default: ptr("0")},
		"HTC_EP_JOB_NETWORK":        {Type: "enum", Enum: []string{"nat", "vpn", "none"}, Default: ptr("nat")},
		"HTC_EP_ALLOWED_NETWORKS":   {Type: "string", Default: ptr("")},
		"HTC_EP_BLOCKED_NETWORKS":   {Type: "string", Default: ptr("")},
	}
	return r
}

const limitProfile = "FLEET_RELEASE = k/1\n" +
	"SETTABLE_ATTRS_OWNER = StartIdleTime DrainRetirement RESERVED_MEMORY HTC_EP_* CONDOR_HOST\n"

func setting(m *webMachineInfo, name string) webSetting {
	for _, s := range m.Settings {
		if s.Name == name {
			return s
		}
	}
	return webSetting{}
}

// limitFleet is a fleet whose default profile limits the owner's values of
// release k 1, with two of the owner's machines that run it, and its log.
func limitFleet(t *testing.T) (f *fleet, logs *lockedBuffer, olive, stan *browser, h, other *testhost.Host) {
	t.Helper()
	logs = &lockedBuffer{}
	f = newFleet(t, func(f *fleet) { f.opts.Logger = slog.New(slog.NewTextHandler(logs, nil)) })
	olive, stan = f.owner(), f.staff()
	h, other = f.joined(olive, "one"), f.joined(olive, "two")
	f.commit(map[string]any{
		"releases/k1.json":      limitRelease(),
		"profiles/default.json": nil,
		"profiles/default.conf": limitProfile + "StartIdleTime = 2 * $(MINUTE)\nDrainRetirement = 3600\nHTC_EP_JOB_NETWORK = vpn\nHTC_EP_PELICAN_CACHE_SIZE = 204800\n" +
			"HTC_EP_ALLOWED_NETWORKS = 10.0.0.0/8,2001:db8::/32\nHTC_EP_BLOCKED_NETWORKS = 192.168.0.0/16\n",
		"profiles/tight.conf": limitProfile + "StartIdleTime = 1 * $(HOUR)\n",
	})
	f.srv.Sync(t.Context())
	reportFormats(t, h, f.desired(h), release.Formats)
	reportFormats(t, other, f.desired(other), release.Formats)

	return f, logs, olive, stan, h, other
}

// setLimited sets values of h's owner within the default profile's limits,
// and values of staff beyond them on other, and returns the owner's.
func setLimited(t *testing.T, f *fleet, olive, stan *browser, h, other *testhost.Host) map[string]string {
	t.Helper()
	id := h.Token.HostID
	mine := map[string]any{"StartIdleTime": "600", "DrainRetirement": "1800", "RESERVED_MEMORY": "32768", "HTC_EP_JOB_NETWORK": "none", "HTC_EP_PELICAN_CACHE_SIZE": "102400",
		"HTC_EP_ALLOWED_NETWORKS": "10.1.0.0/16,2001:db8:1::/48", "HTC_EP_BLOCKED_NETWORKS": "192.168.0.0/16,172.16.0.0/12",
		"CONDOR_HOST": "cm2.example.org"}
	olive.set(200, id, mine)
	want := map[string]string{}
	for n, v := range mine {
		want[n] = v.(string)
	}
	if d := f.desired(h); !maps.Equal(d.MachineValues, want) {
		t.Fatalf("machine values = %v", d.MachineValues)
	}
	// The same as the profile's is fine too.
	olive.set(200, other.Token.HostID, map[string]any{"StartIdleTime": "120", "HTC_EP_JOB_NETWORK": "vpn",
		"HTC_EP_ALLOWED_NETWORKS": "2001:db8::/32,10.0.0.0/8"})
	// Staff may set anything.
	staffs := map[string]any{"StartIdleTime": "60", "HTC_EP_JOB_NETWORK": "nat", "HTC_EP_ALLOWED_NETWORKS": "0.0.0.0/0", "HTC_EP_BLOCKED_NETWORKS": ""}
	stan.set(200, other.Token.HostID, staffs)
	return want
}

// An owner may only choose values that give the fleet the same as the
// profile, or less; staff may choose anything.
func TestOwnerGivesLess(t *testing.T) {
	f, _, olive, stan, h, other := limitFleet(t)
	id := h.Token.HostID
	for name, c := range map[string]struct {
		value, says string
	}{
		"StartIdleTime":             {"1 * $(MINUTE)", "The profile's value is 2m. You can only choose a value that gives the same or less: 2m or longer."},
		"DrainRetirement":           {"7200", "1h or shorter"},
		"RESERVED_MEMORY":           {"1024", "The default is 24 GB."},
		"HTC_EP_PELICAN_CACHE_SIZE": {"204801", "200 GB or less"},
		"HTC_EP_JOB_NETWORK":        {"nat", "vpn or none"},
		"HTC_EP_ALLOWED_NETWORKS":   {"10.0.0.0/8,192.168.1.0/24", "192.168.1.0/24 is not within it."},
		"htc_ep_allowed_networks":   {"8.0.0.0/6", "8.0.0.0/6 is not within it."},
		"HTC_EP_BLOCKED_NETWORKS":   {"192.168.0.0/17", "192.168.0.0/16 is missing."},
	} {
		body := olive.expect(422, "POST", "/machines/"+id+"/values", map[string]any{"changes": map[string]any{name: c.value}}, nil)
		if !strings.Contains(body, c.says) || !strings.Contains(body, "Not saved. You can only choose values that give the same as the profile or less.") {
			t.Errorf("%s = %s: %s", name, c.value, body)
		}
	}
	if d := f.desired(h); d.MachineValues != nil {
		t.Fatalf("a refused value was kept: %v", d.MachineValues)
	}
	// One looser value refuses the others with it.
	olive.set(422, id, map[string]any{"StartIdleTime": "600", "DrainRetirement": "7200"})

	setLimited(t, f, olive, stan, h, other)
	m := olive.machine(id)
	if s := setting(m, "StartIdleTime"); s.Limit == nil || !equalJSON(s.Limit, webLimit{Way: "at_least", Value: "120", Binds: true}) || s.Effective != nil {
		t.Errorf("StartIdleTime: %+v %+v", s, s.Limit)
	}
	if s := setting(m, "HTC_EP_JOB_NETWORK"); s.Limit == nil || s.Limit.Way != "order" || strings.Join(s.Limit.Order, " ") != "none vpn nat" {
		t.Errorf("HTC_EP_JOB_NETWORK: %+v", s.Limit)
	}
	if s := setting(m, "CONDOR_HOST"); s.Limit != nil {
		t.Errorf("CONDOR_HOST has a limit: %+v", s.Limit)
	}
	if s := setting(stan.machine(id), "StartIdleTime"); s.Limit == nil || s.Limit.Binds {
		t.Errorf("the limit binds staff: %+v", s.Limit)
	}

}

// When the profile changes so that an owner's value gives more, the more
// conservative value is in effect, and the owner's is kept.
func TestOwnerValueLimitedByProfile(t *testing.T) {
	f, logs, olive, stan, h, other := limitFleet(t)
	id := h.Token.HostID
	want := setLimited(t, f, olive, stan, h, other)
	// The profile changes, and some of the owner's values now give more.
	f.commit(map[string]any{
		"profiles/default.conf": limitProfile + "StartIdleTime = 15 * $(MINUTE)\nDrainRetirement = 600\nHTC_EP_JOB_NETWORK = none\n" +
			"RESERVED_MEMORY = 65536\nHTC_EP_ALLOWED_NETWORKS = 10.1.2.0/24\nHTC_EP_BLOCKED_NETWORKS = 10.0.0.0/8\n",
	})
	f.srv.Sync(t.Context())
	d := f.desired(h)
	// What both allow is the profile's, which is in effect without one of
	// the machine's own; what either blocks is the machine's own.
	if want := map[string]string{"HTC_EP_JOB_NETWORK": "none", "CONDOR_HOST": "cm2.example.org",
		"HTC_EP_BLOCKED_NETWORKS": "192.168.0.0/16,172.16.0.0/12,10.0.0.0/8"}; !maps.Equal(d.MachineValues, want) {
		t.Errorf("machine values = %v", d.MachineValues)
	}
	if d.Values["StartIdleTime"] != "900" || d.Values["DrainRetirement"] != "600" || d.Values["RESERVED_MEMORY"] != "65536" ||
		d.Values["HTC_EP_ALLOWED_NETWORKS"] != "10.1.2.0/24" {
		t.Errorf("values = %v", d.Values)
	}
	if v := mustHost(f, h).Values["StartIdleTime"]; v.Value != "600" {
		t.Errorf("the owner's value was not kept: %+v", v)
	}
	m := olive.machine(id)
	for name, eff := range map[string]string{"StartIdleTime": "900", "DrainRetirement": "600", "RESERVED_MEMORY": "65536", "HTC_EP_PELICAN_CACHE_SIZE": "0",
		"HTC_EP_ALLOWED_NETWORKS": "10.1.2.0/24", "HTC_EP_BLOCKED_NETWORKS": "192.168.0.0/16,172.16.0.0/12,10.0.0.0/8"} {
		if s := setting(m, name); s.Effective == nil || *s.Effective != eff || s.Own == nil || *s.Own != want[name] {
			t.Errorf("%s: effective %v, own %v", name, s.Effective, s.Own)
		}
	}
	for _, name := range []string{"HTC_EP_JOB_NETWORK", "CONDOR_HOST"} {
		if s := setting(m, name); s.Effective != nil {
			t.Errorf("%s is limited: %v", name, *s.Effective)
		}
	}
	text := logs.String()
	for _, name := range []string{"StartIdleTime", "DrainRetirement", "RESERVED_MEMORY", "HTC_EP_PELICAN_CACHE_SIZE", "HTC_EP_ALLOWED_NETWORKS", "HTC_EP_BLOCKED_NETWORKS"} {
		if !strings.Contains(text, "the more conservative value is in effect") || !strings.Contains(text, "variable="+name+" ") {
			t.Errorf("no log line for %s:\n%s", name, text)
		}
	}
	if strings.Contains(text, "variable=HTC_EP_JOB_NETWORK") {
		t.Error("a value within the limit was logged")
	}
	// Staff's values are not limited.
	if d := f.desired(other); d.MachineValues["StartIdleTime"] != "60" || d.MachineValues["HTC_EP_JOB_NETWORK"] != "nat" ||
		d.MachineValues["HTC_EP_ALLOWED_NETWORKS"] != "0.0.0.0/0" {
		t.Errorf("staff's values: %v", d.MachineValues)
	}

	// Changing the machine's profile limits its values too, and says so.
	stan.post("/machines/"+id+"/profile", map[string]any{"profile": "tight"})
	if d := f.desired(h); d.Values["StartIdleTime"] != "3600" || d.MachineValues["StartIdleTime"] != "" {
		t.Errorf("values = %v, %v", d.Values, d.MachineValues)
	}
	if !strings.Contains(logs.String(), "profile=tight variable=StartIdleTime own=600 limit=3600 in_effect=3600") {
		t.Errorf("no log line for the change of profile:\n%s", logs.String())
	}
	// Back to a profile that allows it, the owner's value is in effect again.
	stan.post("/machines/"+id+"/profile", map[string]any{"profile": "default"})
	f.commit(map[string]any{"profiles/default.conf": limitProfile + "StartIdleTime = 5 * $(MINUTE)\n"})
	f.srv.Sync(t.Context())
	if d := f.desired(h); d.MachineValues["StartIdleTime"] != "600" {
		t.Errorf("machine values = %v", d.MachineValues)
	}
}

// An owner's value of a knob that cannot be compared is held to the limit's,
// or left to staff; the conditions of START may only be added to; and a
// value in effect is one that the release takes.
func TestOwnerLimitsFailClosed(t *testing.T) {
	f := newFleet(t)
	olive, stan := f.owner(), f.staff()
	h := f.joined(olive, "one")
	id := h.Token.HostID
	r := knobRelease()
	r.Variables = map[string]release.Variable{
		"START":                   {Type: release.TypeExpr, Default: ptr("$(START)")},
		"StartIdleTime":           {Type: release.TypeExpr, Default: ptr("900")}, // not the int its direction needs
		"RESERVED_DISK":           {Type: "int"},                                 // no default
		"HTC_EP_ALLOWED_NETWORKS": {Type: "string", Pattern: "[0-9./,]+", Default: ptr("10.0.0.0/8")},
	}
	const settable = "FLEET_RELEASE = k/1\nSETTABLE_ATTRS_OWNER = START StartIdleTime RESERVED_DISK HTC_EP_ALLOWED_NETWORKS\n"
	f.commit(map[string]any{
		"releases/k1.json":      r,
		"profiles/default.json": nil,
		"profiles/default.conf": settable + "START = $(START) && (TARGET.A =?= true)\nStartIdleTime = 120\n",
	})
	f.srv.Sync(t.Context())
	reportFormats(t, h, f.desired(h), release.Formats)
	refused := func(change map[string]any, says string) {
		t.Helper()
		if body := olive.expect(422, "POST", "/machines/"+id+"/values", map[string]any{"changes": change}, nil); !strings.Contains(body, says) {
			t.Errorf("%v: %s", change, body)
		}
	}

	refused(map[string]any{"START": "$(START) || true"}, "You can only add conditions to the profile's START, written as $(START) \\u0026\\u0026 (conditions).")
	refused(map[string]any{"START": "$(START) && (TARGET.B =?= true) || true"}, "You can only add conditions")
	olive.set(200, id, map[string]any{"START": "$(START) && (TARGET.B =?= true)"})

	refused(map[string]any{"StartIdleTime": "600"}, "The profile's value is 120. You can only choose the same value.")
	olive.set(200, id, map[string]any{"StartIdleTime": "120"})

	olive.set(403, id, map[string]any{"RESERVED_DISK": "2048"})
	if s := setting(olive.machine(id), "RESERVED_DISK"); s.Editable || s.Limit != nil {
		t.Errorf("RESERVED_DISK: %+v", s)
	}
	stan.set(200, id, map[string]any{"RESERVED_DISK": "4096"})

	// An owner may replace a value that staff set, only with one that gives less.
	stan.set(200, id, map[string]any{"HTC_EP_ALLOWED_NETWORKS": "0.0.0.0/0"})
	refused(map[string]any{"HTC_EP_ALLOWED_NETWORKS": "192.168.0.0/16"}, "192.168.0.0/16 is not within it.")
	olive.set(200, id, map[string]any{"HTC_EP_ALLOWED_NETWORKS": "10.2.0.0/16"})
	if v := mustHost(f, h).Values["HTC_EP_ALLOWED_NETWORKS"]; v.ByStaff || v.Value != "10.2.0.0/16" {
		t.Fatalf("stored %+v", v)
	}
	before := f.desired(h)
	if before.MachineValues["HTC_EP_ALLOWED_NETWORKS"] != "10.2.0.0/16" || before.MachineValues["START"] != "$(START) && (TARGET.B =?= true)" {
		t.Fatalf("machine values = %v", before.MachineValues)
	}

	// What both allow is nothing, which the release refuses: the limit's own
	// value is in effect, and the machine takes the commit.
	f.commit(map[string]any{"profiles/default.conf": settable + "START = $(START) && (TARGET.A =?= true)\nStartIdleTime = 120\n" +
		"HTC_EP_ALLOWED_NETWORKS = 10.1.0.0/16\n"})
	f.srv.Sync(t.Context())
	d := f.desired(h)
	if d.Generation == before.Generation || d.Values["HTC_EP_ALLOWED_NETWORKS"] != "10.1.0.0/16" || d.MachineValues["HTC_EP_ALLOWED_NETWORKS"] != "" {
		t.Errorf("values = %v, machine values = %v", d.Values, d.MachineValues)
	}
	m := olive.machine(id)
	if s := setting(m, "HTC_EP_ALLOWED_NETWORKS"); m.Held != "" || s.Problem != "" || s.Effective == nil || *s.Effective != "10.1.0.0/16" {
		t.Errorf("held %q, setting %+v", m.Held, s)
	}

	// A START saved before it had to add conditions is not in effect.
	if err := f.srv.store.SetValues(t.Context(), olive.who, id, map[string]*string{"START": ptr("true")}, false); err != nil {
		t.Fatal(err)
	}
	f.srv.hub.changed(id)
	if d := f.desired(h); d.Values["START"] != "$(START) && (TARGET.A =?= true)" || d.MachineValues["START"] != "" {
		t.Errorf("values = %v, machine values = %v", d.Values, d.MachineValues)
	}
	if s := setting(olive.machine(id), "START"); s.Effective == nil || s.Limit == nil || s.Limit.Way != "adds" {
		t.Errorf("START: %+v", s)
	}
}

// An owner may choose lending hours within the profile's; a value that
// cannot be read is refused for everybody, and saying what is wrong; and
// when the profile changes, the hours of both are in effect.
func TestOwnerLendingHours(t *testing.T) {
	f := newFleet(t)
	olive, stan := f.owner(), f.staff()
	h := f.joined(olive, "one")
	id := h.Token.HostID
	r := knobRelease()
	r.Variables["HTC_EP_LENDING_HOURS"] = release.Variable{Type: "string", Pattern: "[A-Za-z0-9 :,-]*", Default: ptr("")}
	const settable = "FLEET_RELEASE = k/1\nSETTABLE_ATTRS_OWNER = HTC_EP_LENDING_HOURS\n"
	f.commit(map[string]any{
		"releases/k1.json":      r,
		"profiles/default.json": nil,
		"profiles/default.conf": settable + "HTC_EP_LENDING_HOURS = Mon-Fri 18:00-08:00, Sat-Sun\n",
	})
	f.srv.Sync(t.Context())
	reportFormats(t, h, f.desired(h), release.Formats)
	refused := func(who *browser, value, says string) {
		t.Helper()
		body := who.expect(422, "POST", "/machines/"+id+"/values", map[string]any{"changes": map[string]any{"HTC_EP_LENDING_HOURS": value}}, nil)
		if !strings.Contains(body, says) {
			t.Errorf("%q: %s", value, body)
		}
	}
	refused(olive, "Mon-Fri 17:00-08:00", "The profile's value is Mon-Fri 18:00-08:00, Sat-Sun. You can only choose a value that gives the same or less: hours within these.")
	refused(olive, "", "hours within these")
	refused(olive, "Monday", `\"Monday\" is not a day; write Mon, Tue, Wed, Thu, Fri, Sat or Sun`)
	refused(stan, "Mon 18:00", `cannot read \"Mon 18:00\"`)
	olive.set(200, id, map[string]any{"HTC_EP_LENDING_HOURS": "Mon-Fri 20:00-06:00, Sat-Sun"})
	m := olive.machine(id)
	if s := setting(m, "HTC_EP_LENDING_HOURS"); s.Kind != kindHours || s.Limit == nil || s.Limit.Way != "hours" || s.Limit.Value != "Mon-Fri 18:00-08:00, Sat-Sun" {
		t.Errorf("setting %+v, limit %+v", s, s.Limit)
	}

	// Nights end at midnight: of the owner's hours, those of both are in effect.
	f.commit(map[string]any{"profiles/default.conf": settable + "HTC_EP_LENDING_HOURS = Mon-Fri 18:00-00:00, Sat-Sun\n"})
	f.srv.Sync(t.Context())
	want := "Mon 20:00-00:00, Tue 20:00-00:00, Wed 20:00-00:00, Thu 20:00-00:00, Fri 20:00-00:00, Sat-Sun"
	if d := f.desired(h); d.MachineValues["HTC_EP_LENDING_HOURS"] != want {
		t.Errorf("machine values = %v", d.MachineValues)
	}
	if s := setting(olive.machine(id), "HTC_EP_LENDING_HOURS"); s.Effective == nil || *s.Effective != want || s.Own == nil || *s.Own != "Mon-Fri 20:00-06:00, Sat-Sun" {
		t.Errorf("setting %+v", s)
	}
	// Staff may choose any hours.
	stan.set(200, id, map[string]any{"HTC_EP_LENDING_HOURS": ""})
	if d := f.desired(h); d.MachineValues["HTC_EP_LENDING_HOURS"] != "" || d.Values["HTC_EP_LENDING_HOURS"] != "" {
		t.Errorf("values = %v, machine values = %v", d.Values, d.MachineValues)
	}
}
