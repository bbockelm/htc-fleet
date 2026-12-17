package agent

import (
	"fmt"
	"os"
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
	// Settings that were removed are accepted, with a warning, and change
	// nothing.
	for _, name := range []string{"docker_socket_path", "state_dir", "run_dir", "container_prefix"} {
		write(strings.Replace(good, "{", fmt.Sprintf(`{%q: "/elsewhere", `, name), 1), 0o644)
		c, err := LoadConfig(path)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if w := c.Warnings(); len(w) != 1 || !strings.HasPrefix(w[0], name+" in ") || !strings.Contains(w[0], "no longer a setting") {
			t.Errorf("%s: %q", name, w)
		}
		if c.StateDir() != "/var/lib/htc-zygote" || c.RunDir() != "/run/htc-zygote" || c.containerPrefix != "htc-" {
			t.Errorf("%s: %+v", name, c)
		}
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
		if err := saveInstalled(w.kept, bad.service, bad.keys); err == nil {
			t.Errorf("kept %+v", bad)
		}
	}
	if err := saveInstalled(w.kept, "https://fleet.test/", []string{w.mine}); err != nil {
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
	if err := saveInstalled(w.kept, "https://fleet.test", []string{w.mine}); err != nil {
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
