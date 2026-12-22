package server

import (
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
	"github.com/bbockelm/htc-fleet/release"
)

const macPackageBody = "the Mac package of v2"

// withMacUpdate puts a build, the Mac package and their signed update in the
// service's directory.
func withMacUpdate(f *fleet) {
	f.cfg.ZygoteDir = f.t.TempDir()
	build := []byte("build v2")
	sumOf := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	u, err := release.SignUpdateFile(&release.Update{Format: release.Format, Version: "v2", Epoch: 1,
		Builds: map[string]string{"linux/arm64": sumOf(build)}},
		map[string]string{release.MacPackage("v2"): sumOf([]byte(macPackageBody))}, f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	data, err := json.Marshal(u)
	if err != nil {
		f.t.Fatal(err)
	}
	dir := filepath.Join(f.cfg.ZygoteDir, builds.PackagesDir)
	if err := os.Mkdir(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	for name, body := range map[string][]byte{
		"htc-zygote-linux-arm64": build, "update.json": data,
		filepath.Join(builds.PackagesDir, release.MacPackage("v2")): []byte(macPackageBody),
	} {
		if err := os.WriteFile(filepath.Join(f.cfg.ZygoteDir, name), body, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
}

// aMac is a host that says it is a Mac, of version v1, and how it updates.
func (f *fleet) aMac(p *browser, name, selfUpdate string) *testhost.Host {
	f.t.Helper()
	h := f.joined(p, name)
	h.Machine.Platform = "darwin/arm64"
	f.report(h, selfUpdate, "v1", "")
	return h
}

func autoUpdateEvents(f *fleet, h *testhost.Host) []store.AuditEntry {
	f.t.Helper()
	return f.audit(store.AuditFilter{HostID: h.Token.HostID,
		Events: []string{store.MachineAutoUpdateOn.Name, store.MachineAutoUpdateOff.Name}})
}

// The owner and staff turn it on and off; nobody else can, and every change
// is in the audit log.
func TestAutoUpdateAccess(t *testing.T) {
	f := newFleet(t)
	olive, otto, stan := f.owner(), f.signIn("otto"), f.staff()
	mac := f.aMac(olive, "mac", api.SelfUpdatePackage)
	path := webPrefix + "/machines/" + mac.Token.HostID + "/auto-update"

	if m := olive.machine(mac.Token.HostID); m.AutoUpdate == nil || m.AutoUpdate.On || m.AutoUpdate.Blocked {
		t.Fatalf("before: %+v", m.AutoUpdate)
	}
	if d := f.desired(mac); d.AutoUpdate {
		t.Fatal("on before anybody turned it on")
	}

	if status, body := otto.request("POST", path, map[string]any{"on": true}); status != 404 || !strings.Contains(body, "belongs to someone else") {
		t.Errorf("another person: %d %s", status, body)
	}
	if mustHost(f, mac).AutoUpdate || len(autoUpdateEvents(f, mac)) != 0 {
		t.Fatal("another person turned it on")
	}

	olive.post("/machines/"+mac.Token.HostID+"/auto-update", map[string]any{"on": true})
	if d := f.desired(mac); !d.AutoUpdate {
		t.Error("not on for the owner")
	}
	log := autoUpdateEvents(f, mac)
	if len(log) != 1 || log[0].Event != store.MachineAutoUpdateOn.Name || log[0].Actor.Principal != principalOf(f, olive) {
		t.Errorf("audit: %+v", log)
	}

	stan.post("/machines/"+mac.Token.HostID+"/auto-update", map[string]any{"on": false})
	if d := f.desired(mac); d.AutoUpdate {
		t.Error("still on after staff turned it off")
	}
	log = autoUpdateEvents(f, mac)
	if len(log) != 2 || log[0].Event != store.MachineAutoUpdateOff.Name || log[0].Actor.Principal != principalOf(f, stan) {
		t.Errorf("audit: %+v", log)
	}
	// Turning it off again changes nothing, and records nothing.
	if status, body := stan.request("POST", path, map[string]any{"on": false}); status != 409 || !strings.Contains(body, "changed") {
		t.Errorf("off twice: %d %s", status, body)
	}
	if log := autoUpdateEvents(f, mac); len(log) != 2 {
		t.Errorf("audit after off twice: %+v", log)
	}

	// Only a machine that installs packages itself: not a Linux machine whose
	// package is of an earlier version, nor one that the installer put in
	// place.
	for _, selfUpdate := range []string{api.SelfUpdatePackage, api.SelfUpdateOn, api.SelfUpdateOff} {
		pc := f.joined(olive, "pc-"+selfUpdate)
		f.report(pc, selfUpdate, "v1", "")
		if status, body := olive.request("POST", webPrefix+"/machines/"+pc.Token.HostID+"/auto-update", map[string]any{"on": true}); status != 409 ||
			!strings.Contains(body, "no_auto_update") {
			t.Errorf("a Linux machine (%s): %d %s", selfUpdate, status, body)
		}
		if m := olive.machine(pc.Token.HostID); m.AutoUpdate != nil || m.Agent.Package {
			t.Errorf("a Linux machine's page (%s): %+v", selfUpdate, m.AutoUpdate)
		}
	}
}

// aLinuxPackage is a Linux host whose htc-zygote is a package of version v1
// that installs packages itself, and says how it updates.
func (f *fleet) aLinuxPackage(p *browser, name, selfUpdate string) *testhost.Host {
	f.t.Helper()
	h := f.joined(p, name)
	h.PackageUpdates = true
	f.report(h, selfUpdate, "v1", "")
	return h
}

// The owner and staff turn it on and off for a Linux machine whose
// htc-zygote is a package; nobody else can, and every change is in the audit
// log.
func TestAutoUpdateLinuxAccess(t *testing.T) {
	f := newFleet(t)
	olive, otto, stan := f.owner(), f.signIn("otto"), f.staff()
	pc := f.aLinuxPackage(olive, "pc", api.SelfUpdatePackage)
	path := webPrefix + "/machines/" + pc.Token.HostID + "/auto-update"
	if m := olive.machine(pc.Token.HostID); m.AutoUpdate == nil || m.AutoUpdate.On || m.AutoUpdate.Blocked || !m.Agent.Package ||
		m.Agent.Text != "Updated by the package manager." {
		t.Fatalf("before: %+v, %+v", m.AutoUpdate, m.Agent)
	}
	if status, _ := otto.request("POST", path, map[string]any{"on": true}); status != 404 {
		t.Errorf("another person: %d", status)
	}
	olive.post("/machines/"+pc.Token.HostID+"/auto-update", map[string]any{"on": true})
	if d := f.desired(pc); !d.AutoUpdate {
		t.Error("not on for the owner")
	}
	stan.post("/machines/"+pc.Token.HostID+"/auto-update", map[string]any{"on": false})
	if d := f.desired(pc); d.AutoUpdate {
		t.Error("still on after staff turned it off")
	}
	log := autoUpdateEvents(f, pc)
	if len(log) != 2 || log[0].Event != store.MachineAutoUpdateOff.Name || log[0].Actor.Principal != principalOf(f, stan) ||
		log[1].Event != store.MachineAutoUpdateOn.Name || log[1].Actor.Principal != principalOf(f, olive) {
		t.Errorf("audit: %+v", log)
	}

	// Its own settings forbid it.
	olive.post("/machines/"+pc.Token.HostID+"/auto-update", map[string]any{"on": true})
	f.report(pc, api.SelfUpdateOff, "v1", "")
	if m := olive.machine(pc.Token.HostID); m.AutoUpdate == nil || !m.AutoUpdate.Blocked || !strings.Contains(m.Agent.Text, "own settings") {
		t.Errorf("blocked: %+v, %q", m.AutoUpdate, m.Agent.Text)
	}
	f.report(pc, api.SelfUpdatePackageLocal, "v1", "")
	if m := olive.machine(pc.Token.HostID); m.AutoUpdate == nil || !m.AutoUpdate.Local {
		t.Errorf("on by its own settings: %+v", m.AutoUpdate)
	}
}

// A Linux machine whose package was offered the update, without acting on
// it, waits for its turn once its owner turns updates on, is then offered it
// with the package list, and counts toward stopping the update.
func TestAutoUpdateLinuxRollout(t *testing.T) {
	f := newFleet(t, withMacUpdate)
	olive := f.owner()
	pc := f.aLinuxPackage(olive, "pc", api.SelfUpdatePackage)
	if err := f.srv.advanceUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := f.desired(pc); d.Update == nil || d.Packages != nil || d.AutoUpdate {
		t.Fatalf("before: %+v", d)
	}
	st := f.srv.update.Load()
	hosts := func() []*store.Host {
		h, err := f.srv.store.Hosts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	all := func(string) bool { return true }
	if free, queue, total := f.srv.updateQueue(hosts(), st.update.Digest, all); len(free) != 0 || len(queue) != 0 || total != 0 {
		t.Errorf("before: %q %q %d", free, queue, total)
	}

	olive.post("/machines/"+pc.Token.HostID+"/auto-update", map[string]any{"on": true})
	if d := f.desired(pc); d.Update != nil || !d.AutoUpdate {
		t.Errorf("still offered out of turn: %+v", d)
	}
	if m := olive.machine(pc.Token.HostID); !strings.Contains(m.Agent.Text, "does not update itself yet") {
		t.Errorf("before the machine took it up: %q", m.Agent.Text)
	}
	if free, queue, total := f.srv.updateQueue(hosts(), st.update.Digest, all); len(free) != 0 || len(queue) != 1 || queue[0] != pc.Token.HostID || total != 1 {
		t.Errorf("not in the queue: %q %q %d", free, queue, total)
	}
	f.report(pc, api.SelfUpdatePackageOn, "v1", "")
	if err := f.srv.advanceUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := f.desired(pc); d.Update == nil || d.Packages == nil || !d.AutoUpdate {
		t.Fatalf("not offered in its turn: %+v", d)
	}
	f.report(pc, api.SelfUpdatePackageOn, "v1", "update v2 did not work: the package manager failed: E: Version '2-1' for 'htc-zygote' was not found")
	if !updateFailed(mustHost(f, pc), st.update) {
		t.Error("the failure does not count")
	}

	// Turning it off and on again, while it acts on the offer, leaves the
	// offer alone.
	olive.post("/machines/"+pc.Token.HostID+"/auto-update", map[string]any{"on": false})
	olive.post("/machines/"+pc.Token.HostID+"/auto-update", map[string]any{"on": true})
	if d := f.desired(pc); d.Update == nil {
		t.Error("the offer was taken back")
	}
}

// principalOf is who a browser is signed in as.
func principalOf(f *fleet, p *browser) string {
	f.t.Helper()
	var me struct {
		Principal string `json:"principal"`
	}
	p.get("/me", &me)
	return me.Principal
}

// The machine's own settings win over the choice here, and the page says so.
func TestAutoUpdateBlockedOnTheMac(t *testing.T) {
	f := newFleet(t, withMacUpdate)
	olive := f.owner()
	mac := f.aMac(olive, "mac", api.SelfUpdateOff)
	olive.post("/machines/"+mac.Token.HostID+"/auto-update", map[string]any{"on": true})
	f.report(mac, api.SelfUpdateOff, "v1", "")
	m := olive.machine(mac.Token.HostID)
	if m.AutoUpdate == nil || !m.AutoUpdate.On || !m.AutoUpdate.Blocked || !strings.Contains(m.Agent.Text, "own settings") {
		t.Errorf("got %+v, %q", m.AutoUpdate, m.Agent.Text)
	}
	f.report(mac, api.SelfUpdatePackageOn, "v1", "")
	if m := olive.machine(mac.Token.HostID); m.AutoUpdate.Blocked || m.Agent.Text == "" || strings.Contains(m.Agent.Text, "own settings") {
		t.Errorf("got %+v, %q", m.AutoUpdate, m.Agent.Text)
	}
}

// A Mac whose own settings turn updates on is told so on its page, counts as
// updating itself, and gets the package list with the switch off.
func TestAutoUpdateOnTheMac(t *testing.T) {
	f := newFleet(t, withMacUpdate)
	olive := f.owner()
	mac := f.aMac(olive, "studio", api.SelfUpdatePackageLocal)
	if err := f.srv.advanceUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.report(mac, api.SelfUpdatePackageLocal, "v1", "")
	m := olive.machine(mac.Token.HostID)
	if m.AutoUpdate == nil || m.AutoUpdate.On || !m.AutoUpdate.Local || m.AutoUpdate.Blocked || m.Agent.Text == "" || strings.Contains(m.Agent.Text, "own settings") {
		t.Errorf("got %+v, %q", m.AutoUpdate, m.Agent.Text)
	}
	if d := f.desired(mac); d.Update == nil || d.Packages == nil || d.AutoUpdate {
		t.Errorf("no package list: %+v", d)
	}
	f.report(mac, api.SelfUpdatePackage, "v1", "")
	if m := olive.machine(mac.Token.HostID); m.AutoUpdate.Local {
		t.Errorf("got %+v", m.AutoUpdate)
	}
	if d := f.desired(mac); d.Packages != nil {
		t.Errorf("the list without the owner's leave: %+v", d)
	}
}

// A Mac whose owner lets it is offered the update with its package list, and
// can download the package; others get no list.
func TestAutoUpdateOffer(t *testing.T) {
	f := newFleet(t, withMacUpdate)
	olive := f.owner()
	mac := f.aMac(olive, "mac", api.SelfUpdatePackage)
	if err := f.srv.advanceUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := f.desired(mac); d.Packages != nil || d.AutoUpdate {
		t.Errorf("the list without the owner's leave: %+v", d)
	}
	if m := olive.machine(mac.Token.HostID); m.Agent.Text != "Updated by installing a newer package." {
		t.Errorf("text %q", m.Agent.Text)
	}

	olive.post("/machines/"+mac.Token.HostID+"/auto-update", map[string]any{"on": true})
	if m := olive.machine(mac.Token.HostID); !strings.Contains(m.Agent.Text, "does not update itself yet") {
		t.Errorf("before the Mac took it up: %q", m.Agent.Text)
	}
	f.report(mac, api.SelfUpdatePackageOn, "v1", "")
	if err := f.srv.advanceUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	d := f.desired(mac)
	if !d.AutoUpdate || d.Update == nil || d.Packages == nil {
		t.Fatalf("got %+v", d)
	}
	l, err := release.OpenPackages(&release.UpdateFile{Envelope: *d.Update, Packages: d.Packages}, []*mldsa.PublicKey{f.key.PublicKey()})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(macPackageBody))
	if l.Packages[release.MacPackage("v2")] != hex.EncodeToString(sum[:]) {
		t.Errorf("list %+v", l.Packages)
	}
	resp, body := fetch(t, f, "GET", api.PackagesPath+release.MacPackage("v2"), "")
	if resp.StatusCode != 200 || body != macPackageBody {
		t.Errorf("download: %d %q", resp.StatusCode, body)
	}
	if resp, _ := fetch(t, f, "GET", api.PackagesPath+release.MacPackage("v1"), ""); resp.StatusCode != 404 {
		t.Errorf("another version: %d", resp.StatusCode)
	}

	// A Mac that fails counts toward stopping the update.
	f.report(mac, api.SelfUpdatePackageOn, "v1", "update v2 did not work: the installer failed")
	h := mustHost(f, mac)
	if st := f.srv.update.Load(); !updateFailed(h, st.update) {
		t.Error("the failure does not count")
	}
	f.report(mac, api.SelfUpdatePackage, "v1", "update v2 did not work: the installer failed")
	if st := f.srv.update.Load(); updateFailed(mustHost(f, mac), st.update) {
		t.Error("a Mac that does not update itself counts")
	}
}

// A Mac package that is not the one the update lists is not served.
func TestMacPackageNotListed(t *testing.T) {
	f := newFleet(t, withMacUpdate)
	if err := os.WriteFile(filepath.Join(f.cfg.ZygoteDir, builds.PackagesDir, release.MacPackage("v2")), []byte("another"), 0o600); err != nil {
		t.Fatal(err)
	}
	if resp, _ := fetch(t, f, "GET", api.PackagesPath+release.MacPackage("v2"), ""); resp.StatusCode != 404 {
		t.Errorf("served: %d", resp.StatusCode)
	}
}
