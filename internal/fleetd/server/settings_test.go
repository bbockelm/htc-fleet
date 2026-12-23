package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/policy"
)

// The machine's page shows where its settings come from, and what it allows.
func TestHostSettingsShown(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.joined(olive, "one")
	id := h.Token.HostID
	s, err := h.StatusFor(f.desired(h))
	if err != nil {
		t.Fatal(err)
	}
	// An older host says nothing about them.
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if m := olive.machine(id); m.HostSettings != nil {
		t.Errorf("from an older host: %+v", m.HostSettings)
	}
	allow := &policy.Policy{Images: []string{"example.org/"}, Binds: []policy.Bind{{Path: "/run/htc-ep"}}}
	s.Settings = &api.Settings{File: "/etc/htc-zygote/config.json", Allow: allow, AllowLacks: "binds: /var/lib/htc-ep (writable)",
		Origins: map[string]string{"allow": api.FromFile, "service": api.FromInstall, "send_logs": api.FromDefault}}
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	m := olive.machine(id)
	got := m.HostSettings
	if got == nil || !equalJSON(got.Allow, allow) || got.AllowLacks != "binds: /var/lib/htc-ep (writable)" {
		t.Fatalf("settings = %+v", got)
	}
	want := []webOrigin{{"allow", "from /etc/htc-zygote/config.json (replaces the built-in policy)"},
		{"send_logs", "built-in default"}, {"service", "from htc-zygote install"}}
	if !equalJSON(got.Origins, want) {
		t.Errorf("origins = %+v", got.Origins)
	}
	// A host that reads HTCondor's configuration names files and lines.
	s.Settings.Origins = map[string]string{"FLEETD_URL": "/etc/htc-zygote/config.d/00-install.conf:2", "ZYGOTE_SEND_LOGS": api.FromDefault}
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if got := olive.machine(id).HostSettings; got == nil || !equalJSON(got.Origins, []webOrigin{
		{"FLEETD_URL", "from /etc/htc-zygote/config.d/00-install.conf:2"}, {"ZYGOTE_SEND_LOGS", "built-in default"}}) {
		t.Errorf("knobs: %+v", got)
	}
	// A newer host may say more than this service knows.
	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	newer := strings.Replace(string(body), `"settings":{`, `"settings":{"later":1,`, 1)
	newer = strings.Replace(newer, `"allow":{`, `"allow":{"later":true,`, 1)
	if err := h.ReportJSON(t.Context(), []byte(newer)); err != nil {
		t.Fatal(err)
	}
	if m := olive.machine(id); m.HostSettings == nil || !equalJSON(m.HostSettings.Allow, allow) {
		t.Errorf("from a newer host: %+v", m.HostSettings)
	}
}

func equalJSON(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}

// A policy that cannot be kept as it is, is not kept.
func TestCleanSettings(t *testing.T) {
	many := make([]string, maxAllowEntries+1)
	for i := range many {
		many[i] = "example.org/x"
	}
	for name, c := range map[string]struct {
		allow *policy.Policy
		kept  bool
	}{
		"plain":          {&policy.Policy{Images: []string{"example.org/"}, Binds: []policy.Bind{{Path: "/srv"}}}, true},
		"too many":       {&policy.Policy{Images: many}, false},
		"long":           {&policy.Policy{Devices: []string{"/dev/" + strings.Repeat("x", maxField)}}, false},
		"control":        {&policy.Policy{Binds: []policy.Bind{{Path: "/srv\u202e"}}}, false},
		"too many binds": {&policy.Policy{Binds: make([]policy.Bind, maxAllowEntries+1)}, false},
	} {
		out := cleanSettings(&api.Settings{Allow: c.allow})
		if (out.Allow != nil) != c.kept {
			t.Errorf("%s: kept %t", name, out.Allow != nil)
		}
	}
	origins := map[string]string{}
	for i := range 2 * maxOrigins {
		origins[strings.Repeat("o", i+1)] = "file\n"
	}
	out := cleanSettings(&api.Settings{Origins: origins, File: "/etc/x\u0000"})
	if len(out.Origins) != maxOrigins || out.File != "/etc/x" || out.Origins["o"] != "file" {
		t.Errorf("%d origins, file %q", len(out.Origins), out.File)
	}
	if cleanSettings(nil) != nil {
		t.Error("made settings of none")
	}
}

// Without its policy, or with one that cannot be kept, the rest of a report
// is taken all the same.
func TestReportWithoutPolicy(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.joined(olive, "one")
	s, err := h.StatusFor(f.desired(h))
	if err != nil {
		t.Fatal(err)
	}
	many := make([]string, maxAllowEntries+1)
	for i := range many {
		many[i] = "example.org/x"
	}
	for name, settings := range map[string]*api.Settings{
		"left out by the machine": {File: "/etc/htc-zygote/config.json", AllowLeftOut: true, Origins: map[string]string{"allow": api.FromFile}},
		"too large to keep":       {File: "/etc/htc-zygote/config.json", Allow: &policy.Policy{Images: many}, Origins: map[string]string{"allow": api.FromFile}},
	} {
		s.Settings = settings
		s.Components[0].State = "failed"
		if err := h.Report(t.Context(), s); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		m := olive.machine(h.Token.HostID)
		if m.HostSettings == nil || m.HostSettings.Allow != nil || !m.HostSettings.AllowLeftOut || len(m.Components) != 1 || m.Components[0].State != "failed" {
			t.Errorf("%s: %+v %+v", name, m.HostSettings, m.Components)
		}
		s.Components[0].State = "running"
		if err := h.Report(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
}
