package wsl

import (
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/release"
)

type confWorld struct {
	t *testing.T
	p Places
}

func newConfWorld(t *testing.T) *confWorld {
	dir := t.TempDir()
	return &confWorld{t: t, p: Places{Conf: filepath.Join(dir, "htc-fleet.conf"), Dir: filepath.Join(dir, "config.d")}}
}

func (w *confWorld) write(name, text string) string {
	w.t.Helper()
	path := w.p.Conf
	if name != "" {
		if err := os.MkdirAll(w.p.Dir, 0o700); err != nil {
			w.t.Fatal(err)
		}
		path = filepath.Join(w.p.Dir, name)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		w.t.Fatal(err)
	}
	return path
}

func TestSettingsDefaults(t *testing.T) {
	w := newConfWorld(t)
	s, err := Load(w.p)
	if err != nil {
		t.Fatal(err)
	}
	if !s.WhileLoggedIn || s.OnBattery || !s.KeepAwake || !s.UsersMayPause || s.SelfUpdate || s.MemoryMB != 0 ||
		s.Processors != 0 || s.SwapMB != 0 || s.DiskGB != 64 || s.MemoryReclaim != "dropCache" ||
		s.VMIdleTimeout != 60000 || s.InstanceIdleTimeout != -1 {
		t.Errorf("%+v", s)
	}
	if !strings.Contains(s.Text(), "# from the default\nZYGOTE_WSL_DISK_GB = 64\n") {
		t.Error(s.Text())
	}
}

func TestSettingsChain(t *testing.T) {
	w := newConfWorld(t)
	w.write("", "FLEETD_URL = https://fleet.example.org\nZYGOTE_WSL_MEMORY_MB = 4096\n")
	w.write("00-install.conf", "FLEETD_URL = https://other.example.org\n")
	site := w.write("50-site.conf", "MB = 8192\nzygote_wsl_memory_mb = $(MB)\nZYGOTE_WSL_WHILE_LOGGED_IN = false\n"+
		"ZYGOTE_WSL_MEMORY_RECLAIM = GRADUAL\nZYGOTE_WSL_PROCESSORS =\nZYGOTE_ALLOWED_IMAGES = ghcr.io/x/\n")
	w.write("50-site.conf~", "ZYGOTE_WSL_MEMORY_MB = nonsense\n")
	s, err := Load(w.p)
	if err != nil {
		t.Fatal(err)
	}
	if s.URL != "https://other.example.org" || s.MemoryMB != 8192 || s.WhileLoggedIn || s.MemoryReclaim != "gradual" ||
		s.Processors != 0 || len(s.Files) != 3 {
		t.Errorf("%+v", s)
	}
	if s.Origins[KnobMemoryMB] != site+":2" {
		t.Errorf("%q", s.Origins)
	}
}

func TestSettingsRefusals(t *testing.T) {
	for name, text := range map[string]string{
		"unknown":    "ZYGOTE_WSL_MEMORY = 1\n",
		"subsystem":  "ZYGOTE.ZYGOTE_WSL_MEMOR_MB = 1\n",
		"boolean":    "ZYGOTE_WSL_ON_BATTERY = yes\n",
		"small":      "ZYGOTE_WSL_MEMORY_MB = 12\n",
		"word":       "ZYGOTE_WSL_DISK_GB = lots\n",
		"reclaim":    "ZYGOTE_WSL_MEMORY_RECLAIM = sometimes\n",
		"http":       "FLEETD_URL = http://fleet.example.org\n",
		"env":        "ZYGOTE_WSL_DISK_GB = $ENV(DISK)\n",
		"include":    "include : C:\\other.conf\n",
		"command":    "include command : whoami\n",
		"timeout":    "ZYGOTE_WSL_VM_IDLE_TIMEOUT = -2\n",
		"processors": "ZYGOTE_WSL_PROCESSORS = 0\n",
	} {
		w := newConfWorld(t)
		w.write("50-site.conf", text)
		if _, err := Load(w.p); err == nil {
			t.Errorf("%s: accepted %q", name, text)
		}
	}
}

func TestSettingsCheck(t *testing.T) {
	w := newConfWorld(t)
	w.write("", "ZYGOTE_WSL_DISK_GB = 10\n")
	w.write("50-site.conf", "ZYGOTE_WSL_DISK_GB = 20\n")
	var checked []string
	w.p.Check = func(path string, _ bool) error {
		checked = append(checked, filepath.Base(path))
		if filepath.Base(path) == "50-site.conf" {
			return errors.New("Users may write to it")
		}
		return nil
	}
	if _, err := Load(w.p); err == nil || !strings.Contains(err.Error(), "Users may write") {
		t.Error(err)
	}
	if strings.Join(checked, " ") != "config.d htc-fleet.conf 50-site.conf" {
		t.Error(checked)
	}
}

func TestWSLConfig(t *testing.T) {
	s, err := Load(newConfWorld(t).p)
	if err != nil {
		t.Fatal(err)
	}
	text := VMConfig(s, 16384)
	for _, want := range []string{"[wsl2]\nmemory=8192MB\nswap=0MB\ndefaultVhdSize=64GB\nvmIdleTimeout=60000\nnetworkingMode=nat\n",
		"[general]\ninstanceIdleTimeout=-1\n", "[experimental]\nautoMemoryReclaim=dropCache\n", "Do not edit"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	if strings.Contains(text, "processors=") {
		t.Error(text)
	}
	s.Processors, s.MemoryMB = 4, 2048
	if text := VMConfig(s, 16384); !strings.Contains(text, "memory=2048MB\nprocessors=4\n") {
		t.Error(text)
	}
	for _, want := range []string{"systemd=true", "[automount]\nenabled=false", "[interop]\nenabled=false", "default=root"} {
		if !strings.Contains(DistroConf(), want) {
			t.Error(want)
		}
	}
}

func TestZygoteFiles(t *testing.T) {
	w := newConfWorld(t)
	w.write("", "FLEETD_URL = https://fleet.example.org\r\n")
	w.write("50 site.conf", "ZYGOTE_ALLOWED_IMAGES = ghcr.io/x/\n")
	files, err := w.p.ConfigFiles()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ZygoteFiles(w.p, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0][0] != "20-windows-00-htc-fleet.conf" || got[1][0] != "20-windows-10-50_site.conf" ||
		!strings.HasSuffix(got[0][1], "\nFLEETD_URL = https://fleet.example.org\n") {
		t.Fatalf("%q", got)
	}
	r := FilesReport(DistroConf(), got, nil)
	var b strings.Builder
	if err := r.Encode(&b); err != nil {
		t.Fatal(err)
	}
	back, err := NewDecoder(strings.NewReader(b.String())).Decode()
	if err != nil {
		t.Fatal(err)
	}
	conf, files2, ca, err := ParseFiles(back)
	if err != nil || conf != DistroConf() || len(files2) != 2 || files2[1] != got[1] || ca != nil {
		t.Errorf("%v %q", err, files2)
	}
	bad := NewReport(KindFiles).Set("WslConf", "").Set("Zygote0Name", "../../passwd").Set("Zygote0Text", "")
	if _, _, _, err := ParseFiles(bad); err == nil {
		t.Error("accepted a name outside config.d")
	}
}

func TestReports(t *testing.T) {
	var b strings.Builder
	for _, r := range []*Report{
		NewReport(KindState).Set("JobsRunning", "1").Set("Text", "a\nb"),
		NewReport(KindLog).Set("Line", ""),
	} {
		if err := r.Encode(&b); err != nil {
			t.Fatal(err)
		}
	}
	d := NewDecoder(strings.NewReader(b.String()))
	r, err := d.Decode()
	if err != nil || r.Kind != KindState || r.Text() != "JobsRunning = 1\nText = a b\n" {
		t.Fatalf("%v %q", err, r)
	}
	if r, err = d.Decode(); err != nil || r.Kind != KindLog {
		t.Fatalf("%v %v", err, r)
	}
	if _, err = d.Decode(); !errors.Is(err, io.EOF) {
		t.Error(err)
	}
	for _, text := range []string{"X = 1\n-\n", "Kind = state\nbad line\n-\n", "Kind = state\nX = 1\n", "-\n",
		"Kind = state\nX = a\x01b\n-\n", "Kind = bad kind\n-\n"} {
		if _, err := NewDecoder(strings.NewReader(text)).Decode(); !errors.Is(err, ErrMalformed) {
			t.Errorf("%q: %v", text, err)
		}
	}
	if err := NewReport(KindState).Set("bad name", "x").Encode(io.Discard); err == nil {
		t.Error("encoded a bad name")
	}
	big := NewReport(KindState).Set("X", strings.Repeat("x", MaxReport))
	if err := big.Encode(io.Discard); err == nil {
		t.Error("encoded too much")
	}
}

func TestDecide(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	s := &Settings{WhileLoggedIn: true}
	boot := now.Add(-time.Hour)

	if o := Decide(Inputs{Now: now, Boot: boot}, s); o.IdleSeconds != 3600 || o.Reason != "" {
		t.Errorf("nobody: %+v", o)
	}
	active := Session{ID: 2, User: "alice", Input: now.Add(-20 * time.Second), Reported: now.Add(-time.Second)}
	if o := Decide(Inputs{Now: now, Boot: boot, Sessions: []Session{active}}, s); o.IdleSeconds != 20 || o.Reason == "" {
		t.Errorf("active: %+v", o)
	}
	idle := Session{ID: 3, User: "bob", Input: now.Add(-30 * time.Minute), Reported: now}
	if o := Decide(Inputs{Now: now, Boot: boot, Sessions: []Session{idle}}, s); o.IdleSeconds != 1800 || o.Reason != "" {
		t.Errorf("idle: %+v", o)
	}
	silent := Session{ID: 4, User: "carol", Input: now.Add(-30 * time.Minute), Reported: now.Add(-time.Minute)}
	if o := Decide(Inputs{Now: now, Boot: boot, Sessions: []Session{idle, silent}}, s); o.IdleSeconds != 0 ||
		!strings.Contains(o.Reason, "carol") {
		t.Errorf("silent: %+v", o)
	}
	locked := silent
	locked.Locked = true
	if o := Decide(Inputs{Now: now, Boot: boot, Sessions: []Session{locked}}, s); o.IdleSeconds != 1800 {
		t.Errorf("locked: %+v", o)
	}
	unlocked := idle
	unlocked.Arrived = now.Add(-5 * time.Second)
	if o := Decide(Inputs{Now: now, Boot: boot, Sessions: []Session{unlocked}}, s); o.IdleSeconds != 5 {
		t.Errorf("unlocked: %+v", o)
	}
	lab := &Settings{WhileLoggedIn: false}
	if o := Decide(Inputs{Now: now, Boot: boot, Sessions: []Session{idle}}, lab); o.IdleSeconds != 0 || !strings.Contains(o.Reason, "bob") {
		t.Errorf("lab: %+v", o)
	}
	if o := Decide(Inputs{Now: now, Boot: boot, Battery: true, Leaving: true}, s); !o.OnBattery || o.IdleSeconds != 0 {
		t.Errorf("battery: %+v", o)
	}
	if o := Decide(Inputs{Now: now, Boot: boot, Battery: true}, &Settings{WhileLoggedIn: true, OnBattery: true}); o.OnBattery {
		t.Errorf("battery allowed: %+v", o)
	}
	// A metered network keeps jobs waiting, and is no sign of the owner.
	if o := Decide(Inputs{Now: now, Boot: boot, Metered: true}, s); !o.Metered || o.IdleSeconds != 3600 || o.Reason != "" {
		t.Errorf("metered: %+v", o)
	}
	r := Owner{IdleSeconds: -1, Load: -1, Sessions: 2}.Report()
	if r.Text() != "OwnerIdleSeconds = undefined\nOwnerLoad = undefined\nOwnerOnBattery = False\nNetworkMetered = False\nSessions = 2\n" {
		t.Error(r.Text())
	}
	if r := (Owner{Metered: true}).Report(); !strings.Contains(r.Text(), "\nNetworkMetered = True\n") {
		t.Error(r.Text())
	}
}

func TestConnectionCost(t *testing.T) {
	for _, c := range []struct {
		kind                uint32
		roaming, over, near bool
		want                uint32
		metered             bool
	}{
		{CostTypeUnknown, false, false, false, 0, false},
		{CostTypeUnrestricted, false, false, false, CostUnrestricted, false},
		{CostTypeFixed, false, false, false, CostFixed, true},
		{CostTypeVariable, false, false, false, CostVariable, true},
		{CostTypeUnrestricted, true, false, false, CostUnrestricted | CostRoaming, true},
		{CostTypeUnrestricted, false, true, false, CostUnrestricted | CostOverDataLimit, true},
		{CostTypeUnrestricted, false, false, true, CostUnrestricted | CostApproachingDataLimit, true},
		{7, false, false, false, 0, false},
	} {
		got := ConnectionCost(c.kind, c.roaming, c.over, c.near)
		if got != c.want || MeteredCost(got) != c.metered {
			t.Errorf("%+v: %#x", c, got)
		}
	}
}

func TestMeteredCost(t *testing.T) {
	for _, c := range []struct {
		cost uint32
		want bool
	}{
		{0, false}, // unknown
		{CostUnrestricted, false},
		{CostUnrestricted | CostCongested, false},
		{CostFixed, true},
		{CostVariable, true},
		{CostUnrestricted | CostOverDataLimit, true},
		{CostUnrestricted | CostRoaming, true},
		{CostUnrestricted | CostApproachingDataLimit, true},
	} {
		if got := MeteredCost(c.cost); got != c.want {
			t.Errorf("%#x: %v", c.cost, got)
		}
	}
}

func TestHostFrom(t *testing.T) {
	p := netip.MustParsePrefix
	a := netip.MustParseAddr
	routes := []Route{
		{Prefix: p("0.0.0.0/0"), NextHop: a("128.104.10.1"), Metric: 25, Hardware: true, Up: true},
		{Prefix: p("128.104.10.0/24"), Hardware: true, Up: true},
		{Prefix: p("128.104.10.5/32"), Hardware: true, Up: true},
		{Prefix: p("172.28.0.0/20"), Up: true},
		{Prefix: p("127.0.0.0/8"), Up: true},
		{Prefix: p("224.0.0.0/4"), Up: true},
		{Prefix: p("192.168.5.0/24"), Hardware: true, Up: false},
		{Prefix: p("10.1.0.0/16"), NextHop: a("10.255.0.1"), Up: true},
	}
	h := HostFrom(routes, []netip.Addr{a("128.104.10.5"), a("127.0.0.1"), a("172.28.0.1"), a("fe80::1")}, "nat")
	r := h.Report().Text()
	want := "HostAddresses = 128.104.10.5, 172.28.0.1\nHostNets = 10.1.0.0/16, 128.104.10.0/24, 128.104.10.5/32, 172.28.0.0/20\n" +
		"DefaultRouteOK = True\nNetworkingMode = nat\n"
	if r != want {
		t.Errorf("got\n%swant\n%s", r, want)
	}
	// A VPN that takes all traffic, with a better metric.
	vpn := append(slices.Clone(routes), Route{Prefix: p("0.0.0.0/0"), NextHop: a("10.255.0.1"), Metric: 5, Up: true})
	if HostFrom(vpn, nil, "nat").DefaultRouteOK {
		t.Error("a VPN's default route is OK")
	}
	// A default route on the link itself.
	onLink := []Route{{Prefix: p("0.0.0.0/0"), NextHop: a("0.0.0.0"), Hardware: true, Up: true}}
	if HostFrom(onLink, nil, "nat").DefaultRouteOK || HostFrom(nil, nil, "nat").DefaultRouteOK {
		t.Error("no gateway is OK")
	}
}

func TestParseSMBIOS(t *testing.T) {
	// A BIOS structure (type 0) with one string, then system information.
	bios := append([]byte{0, 5, 0, 0, 1}, "Vendor\x00\x00"...)
	system := append([]byte{1, 8, 1, 0, 1, 2, 0, 3}, "Dell Inc.\x00OptiPlex 7090\x00ABC123\x00\x00"...)
	end := []byte{127, 4, 2, 0, 0, 0}
	table := append(append(bios, system...), end...)
	raw := append([]byte{0, 3, 4, 0, byte(len(table)), 0, 0, 0}, table...)
	m, model, serial, err := ParseSMBIOS(raw)
	if err != nil || m != "Dell Inc." || model != "OptiPlex 7090" || serial != "ABC123" {
		t.Errorf("%q %q %q %v", m, model, serial, err)
	}
	if _, _, _, err := ParseSMBIOS(raw[:12]); err == nil {
		t.Error("parsed a cut table")
	}
}

func TestInstallConf(t *testing.T) {
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	k := release.FormatPublicKey(key.PublicKey())
	text, err := InstallConf("https://fleet.example.org", k+","+k)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "\nFLEETD_URL = https://fleet.example.org\nFLEET_RELEASE_KEYS = "+k+", "+k+"\n") {
		t.Error(text)
	}
	if typed, err := InstallConf(" https://fleet.example.org/ ", k+","+k); err != nil || typed != text {
		t.Errorf("as typed: %v\n%s", err, typed)
	}
	for _, bad := range [][2]string{{"http://fleet.example.org", ""}, {"https://x\nZYGOTE_WSL_MEMORY_MB = 1", ""},
		{"https://$(HOME)", ""}, {"", "ml-dsa-87:nonsense"}, {"", k + "\nFLEETD_URL = https://evil"}} {
		if _, err := InstallConf(bad[0], bad[1]); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	// What it writes loads.
	w := newConfWorld(t)
	w.write("00-install.conf", text)
	s, err := Load(w.p)
	if err != nil || s.URL != "https://fleet.example.org" {
		t.Fatalf("%+v %v", s, err)
	}
}
