package server

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
)

var update = flag.Bool("update", false, "rewrite the machine pages in web/src/testdata")

// machinePages is where the web interface's tests read what the service
// answers for each kind of machine.
const machinePages = "../../../web/src/testdata/machines"

// chtcRelease runs spark/tools/release with args and reads the release it
// writes, with the content of its "@name" files in place.
func chtcRelease(t *testing.T, args ...string) *release.Release {
	t.Helper()
	out := filepath.Join(t.TempDir(), "release")
	cmd := exec.CommandContext(t.Context(), "python3", append(append([]string{"../../../spark/tools/release"}, args...), out)...) //nolint:gosec // the test's own arguments
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tools/release %s: %v\n%s", strings.Join(args, " "), err, msg)
	}
	data, err := os.ReadFile(filepath.Join(out, "release.json")) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	var r release.Release
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	inline := func(text *string) {
		if name, ok := strings.CutPrefix(*text, "@"); ok {
			b, err := os.ReadFile(filepath.Join(out, name)) //nolint:gosec // the test's own files
			if err != nil {
				t.Fatal(err)
			}
			*text = string(b)
		}
	}
	for i := range r.Components {
		c := &r.Components[i]
		inline(&c.AppArmor)
		inline(&c.Seccomp)
		if c.DockerJobs != nil {
			inline(&c.DockerJobs.Seccomp)
		}
		for j := range c.Files {
			inline(&c.Files[j].Template)
		}
	}
	return &r
}

// A machine of each kind, with CHTC's release for it, as staff see it.
type pageMachine struct {
	name    string // of the file
	release *release.Release
	profile string
	machine func(m *api.Machine)
	status  func(s *api.Status) // what it reports, changed
	// distress, if not empty, is what its Windows side reports, as when the
	// distribution does not start.
	distress string
}

// TestMachinePages writes what the service answers for the machine page of
// each kind of machine, for the web interface's tests to render. It fails if
// the files are not current; go test -run TestMachinePages -args -update rewrites them.
func TestMachinePages(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("tools/release needs python3")
	}
	image := "ghcr.io/bbockelm/htc-ep@sha256:" + strings.Repeat("0", 64)
	machines := []pageMachine{
		{name: "linux", release: chtcRelease(t, "--image", image, "--version", "test", "--epoch", "0"), profile: "spark",
			machine: func(m *api.Machine) {
				m.Platform, m.Arch, m.Product, m.OS, m.GPU, m.GPUs = "linux/arm64", "arm64", "NVIDIA DGX Spark", "Ubuntu 24.04.3 LTS", "NVIDIA GB10", 1
			}},
		{name: "mac", release: chtcRelease(t, "--mac", "--version", "test", "--epoch", "0"), profile: "mac",
			machine: func(m *api.Machine) {
				m.Platform, m.Arch, m.Product, m.OS, m.Serial, m.GPU = "darwin/arm64", "arm64", "Mac mini", "macOS 26.2", "C02TEST0001", "Apple M4"
			},
			// HTCondor does not start.
			status: func(s *api.Status) {
				for i := range s.Components {
					if c := &s.Components[i]; c.Name == "condor" {
						c.State, c.Error = "failed", "exited with status 127 five times: exec: condor_master: not found"
					}
				}
			}},
		{name: "wsl", release: chtcRelease(t, "--wsl", "--image", image, "--version", "test", "--epoch", "0"), profile: "wsl",
			machine: func(m *api.Machine) {
				m.Platform, m.Arch, m.Product, m.OS, m.GPU = "linux/amd64", "amd64", "OptiPlex 7010", "Ubuntu 24.04.3 LTS", ""
				m.Host, m.WindowsBuild = release.HostWSL, "26100.2033"
			},
			distress: "the distribution did not start: WSL_E_VM_MODE_INVALID_STATE"},
	}
	synctest.Test(t, func(t *testing.T) { testMachinePages(t, machines) })
}

func testMachinePages(t *testing.T, machines []pageMachine) {
	f := newFleet(t, withPoolTokens)
	files := map[string]any{
		"fleet.json": nil,
		"fleet.conf": "FLEET_DEFAULT_PROFILE = spark\nFLEET_DEFAULT_PROFILE_MAC = mac\nFLEET_DEFAULT_PROFILE_WSL = wsl\n",
	}
	for _, m := range machines {
		files["releases/"+m.name+".json"] = m.release
		files["profiles/"+m.profile+".json"] = profile{"description": "CHTC's release for this kind of machine.", "release": m.release.Name + "/" + m.release.Version}
	}
	f.commit(files)
	f.srv.Sync(t.Context())
	owner, staff := f.owner(), f.staff()
	for _, m := range machines {
		h := f.newHost(m.name + ".example.org")
		m.machine(&h.Machine)
		_, reporting := newKey(t)
		if m.distress != "" {
			h.Machine.ReportingKey = release.FormatPublicKey(reporting.PublicKey())
		}
		if err := h.Enroll(t.Context()); err != nil {
			t.Fatal(err)
		}
		f.accept(owner, h)
		time.Sleep(time.Hour)
		if err := h.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		// What it reads comes with its first report.
		if err := f.follows(h); err != nil {
			t.Fatal(err)
		}
		s, err := h.StatusFor(f.desired(h))
		if err != nil {
			t.Fatal(err)
		}
		if len(s.Components) == 0 {
			t.Fatalf("%s runs nothing: %+v", m.name, staff.machine(h.Token.HostID).State)
		}
		if m.status != nil {
			m.status(s)
		}
		if err := h.Report(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		if _, err := h.PoolToken(t.Context()); err != nil {
			t.Fatal(err)
		}
		lines := []api.LogLine{}
		for _, c := range s.Components {
			lines = append(lines, api.LogLine{Time: time.Now(), Text: c.Name + " started"})
		}
		if _, err := h.SendLogs(t.Context(), api.LogBatch{StreamID: "s", Source: s.Components[0].Name, First: 1, Lines: lines}); err != nil {
			t.Fatal(err)
		}
		if m.distress != "" {
			if status, text := f.distress(reporting, time.Now(), m.distress); status != http.StatusNoContent {
				t.Fatalf("%s: a report from Windows: %d %s", m.name, status, text)
			}
		}
		pageFile(t, staff, m.name, h.Token.HostID)
	}
}

var timestamp = regexp.MustCompile(`"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)"`)

// pageFile writes, or compares with the file, what the machine page asks
// the service for, by path. Values that differ from run to run are replaced.
func pageFile(t *testing.T, p *browser, name, id string) {
	t.Helper()
	m := p.machine(id)
	answers := map[string]json.RawMessage{}
	for _, path := range []string{"", "/activity?period=24h", "/team", "/audit?sort=at&order=desc", "/logs?source=" + m.Logs[0].Name} {
		answers["/machines/"+name+strings.SplitN(path, "?", 2)[0]] = json.RawMessage(p.expect(200, "GET", "/machines/"+id+path, nil, nil))
	}
	session := p.expect(200, "GET", "/session", nil, nil)
	answers["/session"] = json.RawMessage(session)
	var keys struct {
		ReleaseKeys []string `json:"release_keys"`
	}
	if err := json.Unmarshal([]byte(session), &keys); err != nil {
		t.Fatal(err)
	}
	data, err := json.MarshalIndent(answers, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	volatile := []struct{ value, as string }{
		{id, name}, {m.Fingerprint, "fingerprint-of-" + name}, {m.Key, "key-of-" + name}, {m.Principal, "principal-of-" + name},
		{m.Machine.ReportingKey, "reporting-key-of-" + name}, {p.csrf, "csrf"},
	}
	for i, k := range keys.ReleaseKeys {
		volatile = append(volatile, struct{ value, as string }{k, fmt.Sprintf("release-key-%d", i+1)})
	}
	for i, tok := range m.PoolTokens {
		volatile = append(volatile, struct{ value, as string }{tok.ID, fmt.Sprintf("pool-token-%d-of-%s", i+1, name)})
	}
	for _, s := range volatile {
		if s.value != "" {
			data = bytes.ReplaceAll(data, []byte(s.value), []byte(s.as))
		}
	}
	// Times as UTC, whatever this machine's zone.
	data = timestamp.ReplaceAllFunc(data, func(b []byte) []byte {
		at, err := time.Parse(time.RFC3339Nano, string(b[1:len(b)-1]))
		if err != nil {
			t.Fatal(err)
		}
		return []byte(`"` + at.UTC().Format(time.RFC3339Nano) + `"`)
	})
	data = append(data, '\n')
	path := filepath.Join(machinePages, name+".json")
	if *update {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, want) {
		t.Errorf("%s is not what the service answers now (go test -run TestMachinePages -args -update rewrites it):\n%s", path, data)
	}
}
