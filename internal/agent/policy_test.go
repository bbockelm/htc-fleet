package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/release"
)

func TestRepository(t *testing.T) {
	for ref, want := range map[string]string{
		"busybox@sha256:00":                  "docker.io/library/busybox",
		"busybox:1@sha256:00":                "docker.io/library/busybox",
		"htcondor/execute":                   "docker.io/htcondor/execute",
		"docker.io/busybox":                  "docker.io/library/busybox",
		"index.docker.io/htcondor/execute:1": "docker.io/htcondor/execute",
		"localhost/a":                        "localhost/a",
		"localhost:5000/a:2@sha256:00":       "localhost:5000/a",
		"ghcr.io/a/b":                        "ghcr.io/a/b",
	} {
		if got := repository(ref); got != want {
			t.Errorf("%s: got %s, want %s", ref, got, want)
		}
	}
	if got := pinned("localhost:5000/a:2@sha256:00"); got != "localhost:5000/a@sha256:00" {
		t.Errorf("got %s", got)
	}
}

func TestAllowedImages(t *testing.T) {
	p := Policy{Images: []string{"ghcr.io/org/one", "ghcr.io/team/", "htcondor/"}}
	for repo, want := range map[string]bool{
		"ghcr.io/org/one": true, "ghcr.io/org/one2": false, "ghcr.io/org/one/two": false,
		"ghcr.io/team/x": true, "ghcr.io/team/x/y": true, "ghcr.io/teammate/x": false,
		"htcondor/execute": true, "evil.io/htcondor/execute": false,
	} {
		if got := p.allowsImage(repository(repo + "@sha256:00")); got != want {
			t.Errorf("%s: %t", repo, got)
		}
	}
}

func TestPolicyOnComponents(t *testing.T) {
	p := Policy{
		Images: []string{"reg.test/"}, CustomProfiles: true, Capabilities: []string{"CAP_NET_ADMIN"},
		Devices: []string{"/dev/fuse"}, Binds: []Bind{{Path: "/usr"}, {Path: "/htc-test", Writable: true}},
	}
	for name, c := range map[string]struct {
		change func(*release.Component)
		reason string // empty if it is allowed
	}{
		"nothing":            {func(*release.Component) {}, ""},
		"capability":         {func(c *release.Component) { c.CapAdd = []string{"net_admin"} }, ""},
		"another capability": {func(c *release.Component) { c.CapAdd = []string{"SYS_ADMIN"} }, "capability SYS_ADMIN"},
		"every capability":   {func(c *release.Component) { c.CapAdd = []string{"ALL"} }, "capability ALL"},
		"device":             {func(c *release.Component) { c.Devices = []string{"/dev/fuse"} }, ""},
		"device elsewhere":   {func(c *release.Component) { c.Devices = []string{"/dev/sda:/dev/fuse"} }, "device"},
		"docker socket":      {func(c *release.Component) { c.DockerSocket = true }, "control of Docker"},
		"host network":       {func(c *release.Component) { c.Network = "host" }, "own network"},
		"gpus":               {func(c *release.Component) { c.GPUs = true }, "the GPU"},
		"cgroups":            {func(c *release.Component) { c.WritableCgroup = true }, "cgroups"},
		"seccomp":            {func(c *release.Component) { c.Seccomp = `{"defaultAction":"SCMP_ACT_ERRNO"}` }, ""},
		"no seccomp":         {func(c *release.Component) { c.Seccomp = "unconfined" }, "not a JSON object"},
		"null seccomp":       {func(c *release.Component) { c.Seccomp = "null" }, "not a JSON object"},
		"job label alone":    {func(c *release.Component) { c.JobLabel = "com.docker.compose.project" }, "job_label without"},
		"read below": {func(c *release.Component) {
			c.Mounts = []release.Mount{{Type: "bind", Source: "/usr/bin", Target: "/x", ReadOnly: true}}
		}, ""},
		"write below": {func(c *release.Component) {
			c.Mounts = []release.Mount{{Type: "bind", Source: "/usr/bin", Target: "/x"}}
		}, "writing to"},
		"write allowed": {func(c *release.Component) {
			c.Mounts = []release.Mount{{Type: "bind", Source: "/htc-test/new", Target: "/x"}}
		}, ""},
		"beside": {func(c *release.Component) {
			c.Mounts = []release.Mount{{Type: "bind", Source: "/usrlocal", Target: "/x", ReadOnly: true}}
		}, "reading /usrlocal"},
	} {
		comp := release.Component{Name: "c", Image: image("x"), Network: "bridge"}
		c.change(&comp)
		err := p.check(&release.Release{Components: []release.Component{comp}})
		if (err == nil) != (c.reason == "") || err != nil && !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for driver, ok := range map[string]bool{"bridge": true, "macvlan": false, "host": false, "htc": true} {
		n := release.Network{Name: "n", Driver: driver, After: "c"}
		if err := p.check(&release.Release{Networks: []release.Network{n}}); (err == nil) != ok {
			t.Errorf("driver %s: %v", driver, err)
		}
	}
	if err := p.check(&release.Release{Networks: []release.Network{{Name: "n", Driver: "htc"}}}); err == nil {
		t.Error("took a driver that nobody provides")
	}
}

// trustedDir makes a directory that no other user can change. The usual one for
// temporary files often does not do, since everybody can write to /tmp.
func trustedDir(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, parent := range []string{os.TempDir(), home} {
		dir, err := os.MkdirTemp(parent, "htc-zygote-test-")
		if err != nil {
			continue
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		if dir, err = filepath.EvalSymlinks(dir); err == nil && checkOwnedByRoot(dir, true) == nil {
			return dir
		}
	}
	t.Fatal("others can change the home directory and the one for temporary files; set TMPDIR to another")
	return ""
}

// Nobody but root can decide what a bind source means.
func TestBindSources(t *testing.T) {
	root := trustedDir(t)
	for _, d := range []string{"real/sub", "shared/sub"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil { //nolint:gosec // what system directories have
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(root, "shared"), 0o777); err != nil { //nolint:gosec // too open, to be refused
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	p := Policy{Binds: []Bind{{Path: root}}}
	for source, ok := range map[string]bool{
		"real": true, "real/sub": true, "real/new": true, "real/new/deeper": true,
		"shared": true, "shared/sub": false, "shared/new": false,
		"link": false, "link/sub": false,
	} {
		m := release.Mount{Type: "bind", Source: filepath.Join(root, source), ReadOnly: true}
		if err := p.checkBind(m); (err == nil) != ok {
			t.Errorf("%s: %v", source, err)
		}
	}
	if err := makeBindSource(filepath.Join(root, "real/new/deeper")); err != nil {
		t.Error(err)
	}
	for _, source := range []string{"shared/new", "link/other"} {
		if err := makeBindSource(filepath.Join(root, source)); err == nil {
			t.Errorf("made %s", source)
		}
	}
	// Another user's directory on the way.
	mine := trustedUID
	trustedUID = mine + 1
	defer func() { trustedUID = mine }()
	if mine != 0 {
		if err := checkBindSource(release.Mount{Source: filepath.Join(root, "real/sub")}); err == nil {
			t.Error("took a source below a user's directory")
		}
	}
}

func TestLoadConfig(t *testing.T) {
	dir := trustedDir(t)
	path, none := filepath.Join(dir, "config.json"), filepath.Join(dir, "nothing-installed.json")
	LoadConfig := func(path string) (*Config, error) { return loadConfig(path, none) }
	signer, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key := release.FormatPublicKey(signer.PublicKey())
	write := func(text string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	good := fmt.Sprintf(`{"service": "https://fleet.test/", "release_keys": [%q]}`, key)
	write(good, 0o644)
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Service != "https://fleet.test" || c.StateDir() != "/var/lib/htc-zygote" || c.RunDir() != "/run/htc-zygote" ||
		c.containerPrefix != "htc-" || !c.Allow.DockerSocket || !c.sendsLogs() || c.LogBufferMB != 64 || len(c.Warnings()) != 0 {
		t.Errorf("%+v", c)
	}
	write(fmt.Sprintf(`{"service": "https://fleet.test", "release_keys": [%q], "allow": {"images": []}}`, key), 0o644)
	if c, err = LoadConfig(path); err != nil || c.Allow.DockerSocket {
		t.Errorf("settings of their own do not replace the default: %v", err)
	}
	for name, c := range map[string]struct {
		text string
		mode os.FileMode
	}{
		"group can write": {good, 0o664},
		"all can write":   {good, 0o646},
		"unknown setting": {strings.Replace(good, "{", `{"alow": {}, `, 1), 0o644},
		"tiny buffer":     {strings.Replace(good, "{", `{"log_buffer_mb": 2, `, 1), 0o644},
		"plain http":      {strings.Replace(good, "https", "http", 1), 0o644},
		"no keys":         {`{"service": "https://fleet.test", "release_keys": []}`, 0o644},
		"short key":       {`{"service": "https://fleet.test", "release_keys": ["ml-dsa-87:AAAA"]}`, 0o644},
		"bare key":        {strings.Replace(good, "ml-dsa-87:", "", 1), 0o644},
	} {
		write(c.text, c.mode)
		if _, err := LoadConfig(path); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	write(good, 0o644)
	if err := os.Chmod(dir, 0o777); err != nil { //nolint:gosec // that is the test
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Error("took settings from a directory that anybody can change")
	}
}

// installedWorld is a settings file that is not there yet, and what install
// kept, with two keys.
type installedWorld struct {
	t            *testing.T
	path, kept   string
	mine, theirs string
}

func newInstalledWorld(t *testing.T) *installedWorld {
	dir := trustedDir(t)
	w := &installedWorld{t: t, path: filepath.Join(dir, "config.json"), kept: filepath.Join(dir, "state", "settings.json")}
	for _, k := range []*string{&w.mine, &w.theirs} {
		signer, err := release.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		*k = release.FormatPublicKey(signer.PublicKey())
	}
	return w
}

func (w *installedWorld) write(text string) {
	w.t.Helper()
	if err := os.WriteFile(w.path, []byte(text), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

func (w *installedWorld) load() (*Config, error) { return loadConfig(w.path, w.kept) }

// The settings file is optional: what install kept is used for what it does
// not say.
func TestSettingsFromInstall(t *testing.T) {
	w := newInstalledWorld(t)
	if _, err := w.load(); err == nil || !strings.Contains(err.Error(), "not set up") {
		t.Errorf("with nothing: %v", err)
	}
	for _, bad := range []struct {
		service string
		keys    []string
	}{{"http://fleet.test", []string{w.mine}}, {"https://fleet.test", nil}, {"https://fleet.test", []string{"ml-dsa-87:AAAA"}}} {
		if err := saveInstalled(w.path, w.kept, bad.service, bad.keys); err == nil {
			t.Errorf("kept %+v", bad)
		}
	}
	if err := saveInstalled(w.path, w.kept, "https://fleet.test/", []string{w.mine}); err != nil {
		t.Fatal(err)
	}
	c, err := w.load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Service != "https://fleet.test" || !slices.Equal(c.ReleaseKeys, []string{w.mine}) || c.File() != "" || !c.Allow.DockerSocket ||
		c.Origins()["service"] != FromState || c.Origins()["release_keys"] != FromState || c.Origins()["allow"] != FromDefault {
		t.Errorf("from install only: %+v %v", c, c.Origins())
	}
	if err := os.Chmod(w.kept, 0o666); err != nil { //nolint:gosec // that is the test
		t.Fatal(err)
	}
	if _, err := w.load(); err == nil {
		t.Error("took what install kept from a file that anybody can change")
	}
}

// Each setting that the file has wins over what install kept.
func TestSettingsFileWins(t *testing.T) {
	w := newInstalledWorld(t)
	if err := saveInstalled(w.path, w.kept, "https://fleet.test", []string{w.mine}); err != nil {
		t.Fatal(err)
	}
	w.write(`{"service": "https://other.test", "allow": {"images": []}}`)
	c, err := w.load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Service != "https://other.test" || !slices.Equal(c.ReleaseKeys, []string{w.mine}) || c.File() != w.path || c.Allow.DockerSocket ||
		c.Origins()["service"] != FromFile || c.Origins()["release_keys"] != FromState || c.Origins()["allow"] != FromFile ||
		c.Origins()["send_logs"] != FromDefault {
		t.Errorf("with a file: %+v %v", c, c.Origins())
	}
	w.write(fmt.Sprintf(`{"release_keys": [%q]}`, w.theirs))
	if c, err = w.load(); err != nil || !slices.Equal(c.ReleaseKeys, []string{w.theirs}) || c.Service != "https://fleet.test" {
		t.Errorf("keys of the file: %+v %v", c, err)
	}
	for name, text := range map[string]string{
		"empty list of keys": `{"release_keys": []}`, // the file's, so refused
		"damaged file":       `{"service": "https://other.test",}`,
		"unknown setting":    `{"servce": "https://other.test"}`,
	} {
		w.write(text)
		if _, err := w.load(); err == nil {
			t.Errorf("took a %s", name)
		}
	}
}

// A removed setting is accepted with the value that is now fixed, and
// refused with any other, before anything is touched.
func TestRemovedPathSettings(t *testing.T) {
	w := newInstalledWorld(t)
	if err := saveInstalled(filepath.Join(t.TempDir(), "x.json"), w.kept, "https://fleet.test", []string{w.mine}); err != nil {
		t.Fatal(err)
	}
	for _, setting := range []string{`"docker_socket_path": "/run/docker.sock"`, `"state_dir": "/var/lib/htc-zygote/"`,
		`"run_dir": "/run/htc-zygote"`, `"container_prefix": "htc-"`} {
		w.write("{" + setting + "}")
		c, err := w.load()
		if err != nil {
			t.Errorf("%s: %v", setting, err)
			continue
		}
		name, _, _ := strings.Cut(strings.Trim(setting, `"`), `"`)
		if ws := c.Warnings(); len(ws) != 1 || !strings.HasPrefix(ws[0], name+" in ") || !strings.Contains(ws[0], "no longer a setting") {
			t.Errorf("%s: %q", setting, ws)
		}
		if c.StateDir() != "/var/lib/htc-zygote" || c.RunDir() != "/run/htc-zygote" || c.containerPrefix != "htc-" {
			t.Errorf("%s: %+v", setting, c)
		}
	}
	for _, setting := range []string{`"docker_socket_path": "/srv/docker.sock"`, `"state_dir": "/srv/zygote"`,
		`"run_dir": "/srv/run"`, `"container_prefix": "zyg-"`, `"state_dir": 5`, `"run_dir": "run"`} {
		w.write("{" + setting + "}")
		var moved *MovedError
		if _, err := w.load(); !errors.As(err, &moved) || !strings.Contains(err.Error(), "Nothing on this machine was touched") {
			t.Errorf("%s: %v", setting, err)
		}
		if err := CheckFile(w.path); !errors.As(err, &moved) {
			t.Errorf("%s: the check took it: %v", setting, err)
		}
	}
}

// Each member of the file is named exactly as a setting is, once, and
// nothing follows.
func TestSettingsSpelling(t *testing.T) {
	w := newInstalledWorld(t)
	if err := saveInstalled(filepath.Join(t.TempDir(), "x.json"), w.kept, "https://fleet.test", []string{w.mine}); err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]string{
		`{"Service": "https://other.test"}`:                        `it is written "service"`,
		fmt.Sprintf(`{"Release_Keys": [%q]}`, w.theirs):            `it is written "release_keys"`,
		`{"service": "https://other.test", "service": null}`:       "service is given twice",
		`{"allow": {"images": []}, "allow": {"images": ["x/"]}}`:   "allow is given twice",
		`{"service": "https://other.test"} {}`:                     "something follows",
		`{"service": "https://other.test"} x`:                      "",
		`["service"]`:                                              "must be a JSON object",
		`{"send_logs": false, "STATE_DIR": "/var/lib/htc-zygote"}`: `it is written "state_dir"`,
	} {
		w.write(text)
		if _, err := w.load(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
}

// install writes a copy of its settings for older versions where there is no
// settings file, and changes only a copy that it wrote.
func TestInstallersCopy(t *testing.T) {
	w := newInstalledWorld(t)
	if err := saveInstalled(w.path, w.kept, "https://fleet.test", []string{w.mine}); err != nil {
		t.Fatal(err)
	}
	copied, err := os.ReadFile(w.path)
	if err != nil {
		t.Fatal(err)
	}
	// What an older version reads: these two settings and nothing more.
	var older struct {
		Service     string   `json:"service"`
		ReleaseKeys []string `json:"release_keys"`
	}
	dec := json.NewDecoder(bytes.NewReader(copied))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&older); err != nil || older.Service != "https://fleet.test" || !slices.Equal(older.ReleaseKeys, []string{w.mine}) {
		t.Errorf("the copy: %v %s", err, copied)
	}
	if info, err := os.Stat(w.path); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("the copy's mode: %v %v", info, err)
	}
	c, err := w.load()
	if err != nil || c.File() != "" || c.Origins()["service"] != FromState || c.Origins()["release_keys"] != FromState {
		t.Errorf("the copy counts as the file: %+v %v", c, err)
	}
	// Install again with other values: the copy follows.
	if err := saveInstalled(w.path, w.kept, "https://next.test", []string{w.theirs}); err != nil {
		t.Fatal(err)
	}
	if c, err = w.load(); err != nil || c.Service != "https://next.test" || c.File() != "" {
		t.Errorf("after a second install: %+v %v", c, err)
	}
	// If install stopped after the copy, the same install again finishes.
	kept, err := os.ReadFile(w.kept)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(w.kept, bytes.Replace(kept, []byte("next.test"), []byte("prior.test"), 1), 0o600); err != nil { //nolint:gosec // below the test's own directory
		t.Fatal(err)
	}
	if err := saveInstalled(w.path, w.kept, "https://next.test", []string{w.theirs}); err != nil {
		t.Fatal(err)
	}
	if c, err = w.load(); err != nil || c.Service != "https://next.test" || c.File() != "" {
		t.Errorf("after an install that stopped half way: %+v %v", c, err)
	}
	// A file that somebody else wrote is never changed.
	if err := os.Remove(w.path); err != nil {
		t.Fatal(err)
	}
	for name, setUp := range map[string]func(){
		"same settings, other spacing": func() { w.write(fmt.Sprintf(`{"service": "https://next.test", "release_keys": [%q]}`, w.theirs)) },
		"settings of its own":          func() { w.write(`{"service": "https://mine.test", "send_logs": false}`) },
		"a link": func() {
			if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere.json"), w.path); err != nil {
				t.Fatal(err)
			}
		},
	} {
		setUp()
		before, _ := os.Readlink(w.path)
		data, _ := os.ReadFile(w.path)
		if err := saveInstalled(w.path, w.kept, "https://third.test", []string{w.mine}); err != nil {
			t.Fatal(err)
		}
		after, _ := os.Readlink(w.path)
		now, _ := os.ReadFile(w.path)
		if !bytes.Equal(now, data) || before != after {
			t.Errorf("%s: changed to %s", name, now)
		}
		_ = os.Remove(w.path)
	}
}

// TestDefaultPolicyAllowsSparkBinds catches a host path renamed in the release
// but not in the default policy, which would refuse the release everywhere.
func TestDefaultPolicyAllowsSparkBinds(t *testing.T) {
	p, err := DefaultPolicy()
	if err != nil {
		t.Fatal(err)
	}
	files := []string{"../../spark/release/release.json"}
	// The release with the VPN is made by a script, which needs Python.
	if python, err := exec.LookPath("python3"); err == nil {
		out := filepath.Join(t.TempDir(), "vpn")
		cmd := exec.CommandContext(t.Context(), python, "../../spark/tools/release", "--vpn", "--version", "test", "--epoch", "0", //nolint:gosec // the test's own arguments
			"--image", "ghcr.io/bbockelm/htc-ep@sha256:"+strings.Repeat("0", 64), out)
		if msg, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tools/release --vpn: %v\n%s", err, msg)
		}
		files = append(files, filepath.Join(out, "release.json"))
	} else {
		t.Log("without python3, the release with the VPN is not checked")
	}
	for _, file := range files {
		data, err := os.ReadFile(file) //nolint:gosec // the test's own files
		if err != nil {
			t.Fatal(err)
		}
		var r release.Release
		if err := json.Unmarshal(data, &r); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		binds := 0
		for _, c := range r.Components {
			for _, m := range c.Mounts {
				if m.Type != "bind" {
					continue
				}
				binds++
				if !p.allowsBind(m) {
					t.Errorf("%s: %s binds %s (read-only %t), which the default policy does not allow", file, c.Name, m.Source, m.ReadOnly)
				}
			}
		}
		if binds == 0 {
			t.Errorf("%s: no binds found; has the release's format changed?", file)
		}
	}
}

func TestProfileName(t *testing.T) {
	for names, want := range map[string]string{
		"htc-ep\n": "htc-ep", "chtc-spark\n": "chtc-spark", "htc-ep\nhtc-ep//job\n": "htc-ep",
		"": "", "docker-default\n": "", "htc-ep\nfirefox\n": "", "htc-ep\nhtc-other\n": "", ":other:htc-ep": "",
	} {
		got, err := profileName(names)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q: got %q, %v", names, got, err)
		}
	}
}

// The release workflow publishes the execution point's image; a machine with
// no settings of its own must allow it.
func TestDefaultPolicyAllowsReleasedImage(t *testing.T) {
	wf, err := os.ReadFile("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*EP_IMAGE:\s*ghcr\.io/\$\{\{ github\.repository_owner \}\}/(\S+)\s*$`).FindSubmatch(wf)
	if m == nil {
		t.Fatal("release.yml sets no EP_IMAGE in the form this test reads")
	}
	p, err := DefaultPolicy()
	if err != nil {
		t.Fatal(err)
	}
	if image := "ghcr.io/bbockelm/" + string(m[1]); !p.allowsImage(image) {
		t.Errorf("the default policy does not allow %s, the image the release workflow publishes", image)
	}
}
