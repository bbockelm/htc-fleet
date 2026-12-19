package server

import (
	"crypto/mldsa"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
	"github.com/bbockelm/htc-fleet/release"
)

func wslRelease() *release.Release {
	r := testRelease("wsl")
	r.Host = release.HostWSL
	return r
}

// withWindows gives the fleet a release and a profile for Windows PCs.
func (f *fleet) withWindows() {
	f.t.Helper()
	f.commit(map[string]any{
		"releases/wsl.json":   wslRelease(),
		"profiles/wsl.json":   profile{"release": "r/wsl"},
		"profiles/wsl-b.json": profile{"release": "r/wsl", "values": profile{"b": "2"}},
		"fleet.json":          nil,
		"fleet.conf":          "FLEET_DEFAULT_PROFILE = default\nFLEET_DEFAULT_PROFILE_WSL = wsl\n",
	})
	f.srv.Sync(f.t.Context())
}

// windowsPC is a PC that asked to join, and the key that its Windows side
// signs reports with.
func (f *fleet) windowsPC(name string) (*testhost.Host, *mldsa.PrivateKey) {
	f.t.Helper()
	_, key := newKey(f.t)
	h := f.newHost(name)
	h.Machine.Host, h.Machine.WindowsBuild, h.Machine.ReportingKey = release.HostWSL, "26100.1", release.FormatPublicKey(key.PublicKey())
	if err := h.Enroll(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	return h, key
}

func (f *fleet) accept(p *browser, h *testhost.Host) {
	f.t.Helper()
	p.post("/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true, "label": ""})
	if err := h.Poll(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
}

// follows reports that h does as it is told.
func (f *fleet) follows(h *testhost.Host) error {
	s, err := h.StatusFor(f.desired(h))
	if err != nil {
		return err
	}
	return h.Report(f.t.Context(), s)
}

// A Windows PC gets releases for Windows PCs, and nothing else does.
func TestWindowsReleases(t *testing.T) {
	f := newFleet(t)
	f.withWindows()
	owner, staff := f.owner(), f.staff()
	pc, _ := f.windowsPC("pc")
	f.accept(owner, pc)
	linux := f.joined(owner, "linux")
	if p := mustHost(f, pc).Profile; p != "wsl" {
		t.Errorf("a new Windows PC has the profile %q", p)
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
	if a, b := ran(pc), ran(linux); a != "wsl" || b != "1" {
		t.Errorf("the PC runs %s, and the other %s", a, b)
	}

	// Staff see only what fits, and cannot set the rest.
	if got := staff.machine(pc.Token.HostID).Profiles; !slices.Equal(got, []string{"wsl", "wsl-b"}) {
		t.Errorf("offered for the PC: %q", got)
	}
	if got := staff.machine(linux.Token.HostID).Profiles; !slices.Equal(got, []string{"default", "other"}) {
		t.Errorf("offered for the other: %q", got)
	}
	for h, p := range map[*testhost.Host]string{pc: "other", linux: "wsl"} {
		text := staff.expect(http.StatusUnprocessableEntity, "POST", "/machines/"+h.Token.HostID+"/profile", map[string]any{"profile": p}, nil)
		if !strings.Contains(text, "other_kind") {
			t.Errorf("%s: %s", p, text)
		}
	}
	staff.post("/machines/"+pc.Token.HostID+"/profile", map[string]any{"profile": "wsl-b"})

	// If the profile's release comes to be for others, the PC keeps its own.
	f.commit(map[string]any{"profiles/wsl-b.json": profile{"release": "r/1"}})
	f.srv.Sync(t.Context())
	if v := ran(pc); v != "wsl" {
		t.Errorf("the PC was sent %s", v)
	}
	m := staff.machine(pc.Token.HostID)
	if m.State.Key != "attention" || !strings.Contains(m.State.Text, "r 1 is not for Windows PCs") {
		t.Errorf("state %+v", m.State)
	}
	if !slices.Contains(m.Profiles, "wsl-b") {
		t.Errorf("its own profile is not offered: %q", m.Profiles)
	}

	var c struct {
		Profiles []webProfile `json:"profiles"`
		Held     []webImpact  `json:"held"`
	}
	staff.get("/configuration", &c)
	for _, p := range c.Profiles {
		if p.DefaultWSL != (p.Name == "wsl") || p.Default != (p.Name == "default") || (p.Host == release.HostWSL) != (p.Name == "wsl") {
			t.Errorf("profile %+v", p)
		}
	}
	if len(c.Held) != 1 || c.Held[0].ID != pc.Token.HostID {
		t.Errorf("held: %+v", c.Held)
	}
}

// Without a profile for Windows PCs, a new one has none: the default is for
// other machines.
func TestWindowsWithoutDefault(t *testing.T) {
	f := newFleet(t)
	pc, _ := f.windowsPC("pc")
	f.accept(f.owner(), pc)
	if p := mustHost(f, pc).Profile; p != "" {
		t.Errorf("it has the profile %q", p)
	}
	if d := f.desired(pc); d.Release != nil {
		t.Error("it was told to run a release")
	}
}
