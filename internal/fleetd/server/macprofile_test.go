package server

import (
	"crypto/mldsa"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/testhost"
	"github.com/htcondor/htc-fleet/release"
)

func macRelease() *release.Release {
	return &release.Release{
		Format: release.Format, Name: "r", Version: "mac", Platform: "darwin/arm64",
		Variables: map[string]release.Variable{"a": {Type: "string", Default: ptr("a0")}},
		Components: []release.Component{{
			Name: "main", Kind: release.KindProcess, Program: "/opt/x/bin/x",
			ConfigDir: "/private/var/x", Files: []release.File{{Path: "x.conf", Template: "A={{a}}\n"}},
		}},
	}
}

// withMacs gives the fleet a release and profiles for Macs; macDefault is the
// profile of new Macs, if not "".
func (f *fleet) withMacs(macDefault string) {
	f.t.Helper()
	conf := "FLEET_DEFAULT_PROFILE = default\n"
	if macDefault != "" {
		conf += "FLEET_DEFAULT_PROFILE_MAC = " + macDefault + "\n"
	}
	f.commit(map[string]any{
		"releases/mac.json":   macRelease(),
		"profiles/mac.json":   profile{"release": "r/mac"},
		"profiles/mac-b.json": profile{"release": "r/mac", "values": profile{"a": "b"}},
		"fleet.json":          nil,
		"fleet.conf":          conf,
	})
	f.srv.Sync(f.t.Context())
}

// mac is a Mac that p has authorized.
func (f *fleet) mac(p *browser) *testhost.Host {
	f.t.Helper()
	h := f.newHost("mac")
	h.Machine.Platform, h.Machine.OS = "darwin/arm64", "macOS 27.2"
	if err := h.Enroll(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	f.accept(p, h)
	return h
}

// A Mac gets releases for its platform, and other machines do not get those.
func TestMacReleases(t *testing.T) {
	f := newFleet(t)
	f.withMacs("mac")
	owner, staff := f.owner(), f.staff()
	mac := f.mac(owner)
	linux := f.joined(owner, "linux")
	if p := mustHost(f, mac).Profile; p != "mac" {
		t.Errorf("a new Mac has the profile %q", p)
	}
	if p := mustHost(f, linux).Profile; p != "default" {
		t.Errorf("a new machine has the profile %q", p)
	}
	ran := func(h *testhost.Host) string {
		r, err := release.Open(f.desired(h).Release, []*mldsa.PublicKey{f.key.PublicKey()})
		if err != nil {
			t.Fatal(err)
		}
		return r.Version
	}
	if a, b := ran(mac), ran(linux); a != "mac" || b != "1" {
		t.Errorf("the Mac runs %s, and the other %s", a, b)
	}

	if got := staff.machine(mac.Token.HostID).Profiles; !slices.Equal(got, []string{"mac", "mac-b"}) {
		t.Errorf("offered for the Mac: %q", got)
	}
	// Its page shows the program that a process runs.
	if r := staff.machine(mac.Token.HostID).Rendered; len(r) != 1 || r[0].Program != "/opt/x/bin/x" || r[0].Image != "" {
		t.Errorf("rendered for the Mac: %+v", r)
	}
	if got := staff.machine(linux.Token.HostID).Profiles; !slices.Equal(got, []string{"default", "other"}) {
		t.Errorf("offered for the other: %q", got)
	}
	for h, p := range map[*testhost.Host]string{mac: "other", linux: "mac"} {
		text := staff.expect(http.StatusUnprocessableEntity, "POST", "/machines/"+h.Token.HostID+"/profile", map[string]any{"profile": p}, nil)
		if !strings.Contains(text, "other_kind") {
			t.Errorf("%s: %s", p, text)
		}
	}
	staff.post("/machines/"+mac.Token.HostID+"/profile", map[string]any{"profile": "mac-b"})

	// If the profile's release comes to be for Linux, the Mac keeps its own,
	// and its page says why.
	f.commit(map[string]any{"profiles/mac-b.json": profile{"release": "r/1"}})
	f.srv.Sync(t.Context())
	if v := ran(mac); v != "mac" {
		t.Errorf("the Mac was sent %s", v)
	}
	m := staff.machine(mac.Token.HostID)
	if m.State.Key != "attention" || !strings.Contains(m.State.Text, "r 1 is for Linux, and this machine is darwin/arm64") {
		t.Errorf("state %+v", m.State)
	}

	var c struct {
		Profiles []webProfile `json:"profiles"`
	}
	staff.get("/configuration", &c)
	for _, p := range c.Profiles {
		if p.DefaultMac != (p.Name == "mac") || p.Default != (p.Name == "default") || p.DefaultWSL {
			t.Errorf("profile %+v", p)
		}
	}
}

// Without a profile for Macs, a new one has none: the default is for Linux.
func TestMacWithoutDefault(t *testing.T) {
	f := newFleet(t)
	f.withMacs("")
	mac := f.mac(f.owner())
	if p := mustHost(f, mac).Profile; p != "" {
		t.Errorf("it has the profile %q", p)
	}
}

func TestOtherKind(t *testing.T) {
	linux, mac, wsl := testRelease("1"), macRelease(), wslRelease()
	intel := &release.Release{Platform: "darwin/amd64"}
	for _, c := range []struct {
		r    *release.Release
		m    func(m *api.Machine)
		want string
	}{
		{linux, func(*api.Machine) {}, ""},
		{linux, func(m *api.Machine) { m.Platform = "linux/amd64" }, ""},
		{linux, func(m *api.Machine) { m.Platform = "darwin/arm64" }, "is for Linux, and this machine is darwin/arm64"},
		{mac, func(m *api.Machine) { m.Platform = "darwin/arm64" }, ""},
		{mac, func(*api.Machine) {}, "is for darwin/arm64, and this machine is linux/arm64"},
		{intel, func(m *api.Machine) { m.Platform = "darwin/arm64" }, "is for darwin/amd64, and this machine is darwin/arm64"},
		{wsl, func(*api.Machine) {}, "is for Windows PCs, and this machine is none"},
		{wsl, func(m *api.Machine) { m.Host = release.HostWSL }, ""},
		{linux, func(m *api.Machine) { m.Host = release.HostWSL }, "is not for Windows PCs, and this machine is one"},
		{mac, func(m *api.Machine) { m.Host = release.HostWSL }, "is not for Windows PCs, and this machine is one"},
	} {
		m := testhost.New("http://x", "h").Machine
		c.m(&m)
		if got := otherKind(c.r, &m); got != c.want {
			t.Errorf("%s on %+v: %q, want %q", c.r.Platform, m, got, c.want)
		}
	}
	if got := otherKind(mac, &api.Machine{}); got != "" {
		t.Errorf("a machine that has not said what it is: %q", got)
	}
}
