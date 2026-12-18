package server

import (
	"maps"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
	"github.com/bbockelm/htc-fleet/release"
)

// knobRelease is release k 1, whose variables are knobs and whose values the
// host writes in layers.
func knobRelease() *release.Release {
	return &release.Release{
		Format: release.FormatConf, Name: "k", Version: "1",
		Variables: map[string]release.Variable{
			"START":         {Type: release.TypeExpr, Default: ptr("$(START)")},
			"StartIdleTime": {Type: "int", Default: ptr("900"), Min: ptr(int64(60))},
		},
		Components: []release.Component{{
			Name: "main", Image: "example.org/x@sha256:" + strings.Repeat("a", 64), Network: "none", ConfigDir: "/etc/x",
			Files: []release.File{
				{Path: "30-defaults.conf", Layer: release.LayerDefaults},
				{Path: "40-profile.conf", Layer: release.LayerProfile},
				{Path: "50-machine.conf", Layer: release.LayerMachine},
			},
		}},
	}
}

// reportFormats reports that h runs d and reads the release formats.
func reportFormats(t *testing.T, h *testhost.Host, d *api.Desired, formats []int) {
	t.Helper()
	h.Formats = formats
	s, err := h.StatusFor(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
}

// A release of the second format goes only to machines that report that they
// read it; the others keep their previous configuration.
func TestFormatConfGoesToHostsThatReadIt(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	old, knows, silent := f.joined(stan, "old"), f.joined(stan, "knows"), f.joined(stan, "silent")
	before := f.desired(old)
	reportFormats(t, old, before, nil) // as htc-zygote did before the second format
	reportFormats(t, knows, f.desired(knows), release.Formats)
	reportFormats(t, silent, f.desired(silent), []int{release.Format, 3})

	f.commit(map[string]any{
		"releases/k1.json":      knobRelease(),
		"profiles/default.json": nil,
		"profiles/default.conf": "FLEET_RELEASE = k/1\nSTART = $(START) && (TARGET.WantDemo =?= true)\nstartidletime = 2 * $(MINUTE)\nSETTABLE_ATTRS_OWNER = StartIdleTime\n",
	})
	f.srv.Sync(t.Context())

	for _, h := range []*testhost.Host{old, silent} {
		if d := f.desired(h); d.Release.Digest() != before.Release.Digest() {
			t.Errorf("%s was sent a release that it cannot read", h.Machine.Hostname)
		}
	}
	const why = "its htc-zygote reads release format 1 only, and it is format 2"
	if m := stan.machine(old.Token.HostID); m.Held != "k 1 because "+why || len(m.Rendered) != 0 ||
		m.State.Text != "It keeps its previous configuration: its htc-zygote reads release format 1 only, and k 1 is format 2." {
		t.Errorf("machine = %+v, held %q", m.State, m.Held)
	}
	if m := stan.machine(silent.Token.HostID); m.Held != "k 1 because its htc-zygote reads release format 1 and 3 only, and it is format 2" {
		t.Errorf("held %q", m.Held)
	}

	d := f.desired(knows)
	if want := map[string]string{"START": "$(START) && (TARGET.WantDemo =?= true)", "StartIdleTime": "120"}; d.Release.Digest() == before.Release.Digest() ||
		!maps.Equal(d.Values, want) || !maps.Equal(d.ProfileValues, want) || d.MachineValues != nil {
		t.Fatalf("desired = %v, %v, %v", d.Values, d.ProfileValues, d.MachineValues)
	}

	// A value is taken as HTCondor would take it, in the machine's layer.
	id := knows.Token.HostID
	stan.set(200, id, map[string]any{"startIDLEtime": "5 * $(MINUTE)"})
	d = f.desired(knows)
	if d.Values["StartIdleTime"] != "300" || d.ProfileValues["StartIdleTime"] != "120" ||
		!maps.Equal(d.MachineValues, map[string]string{"StartIdleTime": "300"}) {
		t.Fatalf("desired = %v, %v, %v", d.Values, d.ProfileValues, d.MachineValues)
	}
	reportFormats(t, knows, d, release.Formats)
	m := stan.machine(id)
	var layers []string
	for _, c := range m.Rendered {
		for _, file := range c.Files {
			layers = append(layers, file.Text)
		}
	}
	if len(layers) != 3 || !strings.HasSuffix(layers[1], "START = ($(START)) && (TARGET.WantDemo =?= true)\nStartIdleTime = 120\n") ||
		!strings.HasSuffix(layers[2], "\nStartIdleTime = 300\n") {
		t.Errorf("layers: %q", layers)
	}
	for name, change := range map[string]map[string]any{
		"another macro":      {"START": "$(START) && $(OTHER)"},
		"not an expression":  {"START": "(("},
		"not an integer":     {"StartIdleTime": "soon"},
		"in two cases":       {"StartIdleTime": "120", "startidletime": "180"},
		"a continued line":   {"START": `$(START) \`},
		"an unknown setting": {"OTHER": "1"},
	} {
		stan.set(422, id, change)
		if d := f.desired(knows); d.Values["StartIdleTime"] != "300" || d.Values["START"] != "$(START) && (TARGET.WantDemo =?= true)" {
			t.Errorf("%s: %v", name, d.Values)
		}
	}

	// Once it reports that it reads the format, it is sent the release.
	reportFormats(t, old, before, release.Formats)
	if d := f.desired(old); d.Release.Digest() == before.Release.Digest() || d.Values["StartIdleTime"] != "120" {
		t.Errorf("still held: %v", d.Values)
	}
}
