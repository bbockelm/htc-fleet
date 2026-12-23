package agent

import (
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/htcondor/htc-fleet/policy"
)

// The defaults in HTCondor's language allow what the JSON default allows.
func TestDefaultPolicyEquivalence(t *testing.T) {
	fromJSON, err := policy.Default()
	if err != nil {
		t.Fatal(err)
	}
	fromConf, err := defaultPolicy()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fromConf, fromJSON) {
		t.Fatalf("defaults.conf:\n%+v\ndefault.json:\n%+v", fromConf, fromJSON)
	}
}

// A policy written as knobs reads back the same.
func TestPolicyConfRoundTrip(t *testing.T) {
	def, err := defaultPolicy()
	if err != nil {
		t.Fatal(err)
	}
	custom := &Policy{Images: []string{"ghcr.io/example/", "docker.io/library/busybox"}, GPUs: true, Capabilities: []string{"SETUID"},
		Binds: []Bind{{Path: "/a"}, {Path: "/b", Writable: true}}, NetworkDrivers: []string{"macvlan"},
		Isolation: IsolationPolicy{Required: true, OpenNets: []string{"10.1.2.0/24"}},
		Programs:  []string{"/opt/x/bin/x", "/opt/x/libexec/y"}, ConfigDirs: []string{"/private/var/x/pool.d"},
		Environment: []string{"HTC_MAC_DEBUG", "LANG"}, Users: []string{"_htcondor", "_www"},
		CondorSettings: []string{"COLLECTOR_HOST"}, CondorExpressions: []string{"AllowedJobs"}}
	for _, p := range []*Policy{def, custom, {Images: []string{}}} {
		kv := map[string]string{}
		for _, x := range policyConf(p) {
			kv[x[0]] = x[1]
		}
		got, err := policyFrom(func(name string) string { return kv[name] })
		if err != nil || !reflect.DeepEqual(got, p) {
			t.Errorf("%+v: got %+v %v", p, got, err)
		}
	}
}

// confWorld is a machine with the configuration in HTCondor's language.
type confWorld struct {
	*installedWorld
}

func newConfWorld(t *testing.T) *confWorld {
	w := &confWorld{newInstalledWorld(t)}
	if err := writeInstallConf(w.p, "https://fleet.test/", []string{w.mine}); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *confWorld) site(text string) string {
	w.t.Helper()
	path := filepath.Join(w.p.dir, "50-site.conf")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		w.t.Fatal(err)
	}
	return path
}

func TestConfChain(t *testing.T) {
	w := newConfWorld(t)
	site := w.site("# ours\nZYGOTE_ALLOWED_IMAGES = $(ZYGOTE_ALLOWED_IMAGES) ghcr.io/example/\nzygote_allow_host_pid = false\n" +
		"ZYGOTE_ALLOWED_OPEN_NETWORKS = 10.1.2.0/24, fd00:1::/64\nZYGOTE_LOG_BUFFER_MB = 2 * 64\nZYGOTE.ZYGOTE_SEND_LOGS = False\n")
	for _, name := range []string{"60-x.conf.rpmnew", ".hidden", "70-x.conf~"} {
		if err := os.WriteFile(filepath.Join(w.p.dir, name), []byte("ZYGOTE_ALLOW_GPUS = False\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c, err := w.load()
	if err != nil {
		t.Fatal(err)
	}
	def, _ := defaultPolicy()
	want := *def
	want.Images = append(slices.Clone(def.Images), "ghcr.io/example/")
	want.HostPID = false
	want.Isolation.OpenNets = []string{"10.1.2.0/24", "fd00:1::/64"}
	if !reflect.DeepEqual(c.Allow, &want) {
		t.Errorf("policy\n got %+v\nwant %+v", c.Allow, &want)
	}
	install := filepath.Join(w.p.dir, "00-install.conf")
	o := c.Origins()
	if c.Service != "https://fleet.test" || !slices.Equal(c.ReleaseKeys, []string{w.mine}) || c.LogBufferMB != 128 || c.sendsLogs() ||
		o[knobURL] != install+":2" || o[knobReleaseKeys] != install+":3" || o[knobImages] != site+":2" || o[knobHostPID] != site+":3" ||
		o[knobGPUs] != FromDefault || c.File() != w.p.conf || !slices.Equal(c.Files(), []string{w.p.conf, install, site}) {
		t.Errorf("%+v\n%v\n%v", c, o, c.Files())
	}
	if lacks := c.AllowLacks(); !strings.Contains(lacks, "ZYGOTE_ALLOW settings lack") || !strings.Contains(lacks, "host_pid") {
		t.Errorf("lacks: %q", lacks)
	}
	if len(c.Warnings()) != 0 {
		t.Errorf("warnings: %q", c.Warnings())
	}
	text := c.PolicyText()
	if !strings.Contains(text, "# from "+site+":3\nZYGOTE_ALLOW_HOST_PID = False\n") ||
		!strings.Contains(text, "# from the default\nZYGOTE_ALLOW_GPUS = True\n") {
		t.Errorf("policy text:\n%s", text)
	}
	// What install kept in JSON is not read once there is a configuration.
	if err := saveInstalled(filepath.Join(t.TempDir(), "x.json"), w.kept, "https://other.test", []string{w.theirs}); err != nil {
		t.Fatal(err)
	}
	if c, err := w.load(); err != nil || c.Service != "https://fleet.test" {
		t.Errorf("settings.json was read: %+v %v", c, err)
	}
}

func TestConfRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		text  string
		setUp func(w *confWorld)
		want  string
	}{
		"group can write": {"ZYGOTE_ALLOW_GPUS = False\n", func(w *confWorld) {
			if err := os.Chmod(filepath.Join(w.p.dir, "50-site.conf"), 0o664); err != nil { //nolint:gosec // that is the test
				t.Fatal(err)
			}
		}, "can be changed by users other than root"},
		"directory anybody can write": {"", func(w *confWorld) {
			if err := os.Chmod(w.p.dir, 0o777); err != nil { //nolint:gosec // that is the test
				t.Fatal(err)
			}
		}, "can be changed by users other than root"},
		"a link in the directory": {"", func(w *confWorld) {
			other := filepath.Join(trustedDir(t), "x.conf")
			if err := os.WriteFile(other, []byte("ZYGOTE_ALLOW_GPUS = False\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, filepath.Join(w.p.dir, "60-link.conf")); err != nil {
				t.Fatal(err)
			}
		}, "symbolic link"},
		"a linked directory": {"", func(w *confWorld) {
			if err := os.WriteFile(w.p.conf, []byte("LOCAL_CONFIG_DIR = "+filepath.Join(filepath.Dir(w.p.conf), "linked")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(w.p.dir, filepath.Join(filepath.Dir(w.p.conf), "linked")); err != nil {
				t.Fatal(err)
			}
		}, "symbolic link"},
		"a key file others can write": {"", func(w *confWorld) {
			entries, _ := os.ReadDir(w.p.keys)
			if err := os.Chmod(filepath.Join(w.p.keys, entries[0].Name()), 0o666); err != nil { //nolint:gosec // that is the test
				t.Fatal(err)
			}
		}, "refusing the keys"},
		"include":            {"include : /etc/passwd\n", nil, "include"},
		"include command":    {"include command : /bin/echo X = 1\n", nil, "include"},
		"environment":        {"ZYGOTE_ALLOWED_IMAGES = $ENV(HOME)\n", nil, "$ENV()"},
		"environment, later": {"X = $ENV(HOME)\nZYGOTE_ALLOWED_IMAGES = $(X)\n", nil, "$ENV()"},
		"a command":          {"LOCAL_CONFIG_FILE = /bin/echo |\n", nil, "does not run"},
		"a relative dir":     {"LOCAL_CONFIG_DIR = $(LOCAL_CONFIG_DIR), etc\n", nil, "not a clean absolute path"},
		"a lenient boolean":  {"ZYGOTE_ALLOW_GPUS = yes\n", nil, "want True or False"},
		"an expression":      {"ZYGOTE_ALLOW_GPUS = 1 == 1\n", nil, "want True or False"},
		"a bad buffer":       {"ZYGOTE_LOG_BUFFER_MB = lots\n", nil, "not an integer"},
		"no buffer":          {"ZYGOTE_LOG_BUFFER_MB = 0\n", nil, "at least 4"},
		"a FIFO in the directory": {"", func(w *confWorld) {
			if err := syscall.Mkfifo(filepath.Join(w.p.dir, "60-fifo.conf"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "not a regular file"},
		"a FIFO of keys": {"", func(w *confWorld) {
			fifo := filepath.Join(w.p.keys, "fifo.pub")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}
			w.site("FLEET_RELEASE_KEYS = " + fifo + "\n")
		}, "not a regular file"},
		"a CA file others can write": {"", func(w *confWorld) {
			w.site("AUTH_SSL_CLIENT_CAFILE = " + w.caFile(t, testCA(), 0o666) + "\n")
		}, "refusing the certificates"},
		"a CA file of no certificate": {"", func(w *confWorld) {
			w.site("AUTH_SSL_CLIENT_CAFILE = " + w.caFile(t, []byte("no certificate\n"), 0o644) + "\n")
		}, "has no certificate"},
		"a relative CA file": {"AUTH_SSL_CLIENT_CAFILE = ca.pem\n", nil, "not the absolute path"},
		"a bad network":      {"ZYGOTE_ALLOWED_OPEN_NETWORKS = 10.1.2.3/24\n", nil, "not an IPv4 or IPv6 network"},
		"a relative bind":    {"ZYGOTE_ALLOWED_BINDS = srv\n", nil, "not a clean absolute path"},
		"a relative key":     {"FLEET_RELEASE_KEYS = keys/a.pub\n", nil, "neither a key nor"},
		"no keys":            {"FLEET_RELEASE_KEYS =\n", nil, "no release keys"},
		"plain http":         {"FLEETD_URL = http://fleet.test\n", nil, "not an https address"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newConfWorld(t)
			w.site(tc.text)
			if tc.setUp != nil {
				tc.setUp(w)
			}
			if _, err := w.load(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one with %q", err, tc.want)
			}
		})
	}
}

// testCA is a certificate authority in PEM.
func testCA() []byte {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	srv.Close()
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
}

// caFile writes certificates beside the configuration.
func (w *confWorld) caFile(t *testing.T, data []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(filepath.Dir(w.p.conf), "ca.pem")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// The service is reached with the certificate authorities of
// AUTH_SSL_CLIENT_CAFILE as well as the system's.
func TestConfCAFile(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer srv.Close()
	get := func(rt http.RoundTripper) error {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
		if err != nil {
			return err
		}
		resp, err := (&http.Client{Transport: rt}).Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			return fmt.Errorf("status %d", resp.StatusCode)
		}
		return nil
	}
	w := newConfWorld(t)
	c, err := w.load()
	if err != nil {
		t.Fatal(err)
	}
	if c.transport() != nil || c.Origins()[knobCAFile] != FromDefault {
		t.Errorf("without a CA file: %v, %s", c.transport(), c.Origins()[knobCAFile])
	}
	if err := get(&http.Transport{}); err == nil {
		t.Fatal("the system trusts the test's server")
	}
	ca := w.caFile(t, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644)
	site := w.site("AUTH_SSL_CLIENT_CAFILE = " + ca + "\n")
	if c, err = w.load(); err != nil {
		t.Fatal(err)
	}
	if o := c.Origins()[knobCAFile]; o != site+":1" {
		t.Errorf("origin %s", o)
	}
	if err := get(c.transport()); err != nil {
		t.Errorf("with %s: %v", ca, err)
	}
}

// An empty value of a setting that is True or False, or a number, is its
// default, as in HTCondor; an empty list is a list of nothing.
func TestConfEmptyIsDefault(t *testing.T) {
	w := newConfWorld(t)
	w.site("ZYGOTE_ALLOW_GPUS =\nZYGOTE_LOG_BUFFER_MB =\nZYGOTE_SEND_LOGS = \nZYGOTE_ALLOWED_DEVICES =\n")
	c, err := w.load()
	if err != nil {
		t.Fatal(err)
	}
	o := c.Origins()
	if !c.Allow.GPUs || c.LogBufferMB != 64 || !c.sendsLogs() || len(c.Allow.Devices) != 0 ||
		o[knobGPUs] != FromDefault || o[knobLogBuffer] != FromDefault || o[knobDevices] == FromDefault {
		t.Errorf("%+v %v", c.Allow, o)
	}
}

// LOCAL_CONFIG_DIR and LOCAL_CONFIG_FILE are read as HTCondor reads them: a
// file of LOCAL_CONFIG_FILE that changes the list goes on with the files of
// the new list that are not yet read, and one that changes LOCAL_CONFIG_DIR
// has the whole new list read afterwards.
func TestConfLocalRescan(t *testing.T) {
	w := newConfWorld(t)
	top := filepath.Dir(w.p.conf)
	second := filepath.Join(top, "second.d")
	if err := os.Mkdir(second, 0o755); err != nil { //nolint:gosec // configuration, readable by all
		t.Fatal(err)
	}
	write := func(path, text string) {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	one, two, three := filepath.Join(top, "one.conf"), filepath.Join(top, "two.conf"), filepath.Join(top, "three.conf")
	write(w.p.conf, "LOCAL_CONFIG_DIR = "+w.p.dir+"\nLOCAL_CONFIG_FILE = "+one+", "+two+"\n")
	w.site("ZYGOTE_SEND_LOGS = False\n")
	write(one, "ZYGOTE_SEND_LOGS = True\nLOCAL_CONFIG_FILE = "+one+", "+three+"\nLOCAL_CONFIG_DIR = "+w.p.dir+", "+second+"\n")
	write(two, "ZYGOTE_ALLOW_GPUS = False\n")
	write(three, "ZYGOTE_ALLOW_HOST_PID = False\n")
	write(filepath.Join(second, "x.conf"), "ZYGOTE_LOG_BUFFER_MB = 32\n")
	c, err := w.load()
	if err != nil {
		t.Fatal(err)
	}
	install, site := filepath.Join(w.p.dir, "00-install.conf"), filepath.Join(w.p.dir, "50-site.conf")
	want := []string{w.p.conf, install, site, one, three, install, site, filepath.Join(second, "x.conf")}
	if !slices.Equal(c.Files(), want) {
		t.Errorf("files\n got %q\nwant %q", c.Files(), want)
	}
	if c.sendsLogs() || !c.Allow.GPUs || c.Allow.HostPID || c.LogBufferMB != 32 {
		t.Errorf("%+v %+v", c, c.Allow)
	}
}

// A name that looks like a setting of the fleet but is not one is named in a
// warning; one that looks like htc-zygote's own is refused.
func TestConfUnknownKnob(t *testing.T) {
	w := newConfWorld(t)
	w.site("STARTD.FLEET_THING = 1\nFLEETD_X = 2\nOTHER = 1\n")
	c, err := w.load()
	if err != nil {
		t.Fatal(err)
	}
	if ws := c.Warnings(); len(ws) != 2 || !strings.Contains(ws[0], "FLEETD_X") || !strings.Contains(ws[1], "FLEET_THING") {
		t.Errorf("%q", ws)
	}
	for _, line := range []string{"ZYGOTE_ALLOW_GPU = False", "zygote_allow_gpu = False", "ZYGOTE.ZYGOTE_ALLOW_GPU = False"} {
		w.site(line + "\n")
		if _, err := w.load(); err == nil || !strings.Contains(err.Error(), strings.Fields(line)[0]) || !strings.Contains(err.Error(), ":1") {
			t.Errorf("%s: %v", line, err)
		}
	}
	// htc-wsl's settings come along in the files it copies from Windows.
	w.site("ZYGOTE_WSL_MEMORY_MB = 4096\nzygote_wsl_anything = 1\n")
	if c, err := w.load(); err != nil {
		t.Errorf("ZYGOTE_WSL_: %v", err)
	} else if len(c.Warnings()) != 0 {
		t.Errorf("ZYGOTE_WSL_: %q", c.Warnings())
	}
}

// An administrator's JSON file is read in the bridge, and its allow
// replaces the whole policy, as it did.
func TestConfWithJSONFile(t *testing.T) {
	w := newConfWorld(t)
	w.site("ZYGOTE_ALLOW_GPUS = False\n")
	w.write(`{"allow": {"images": ["ghcr.io/example/"], "gpus": true}, "send_logs": false}`)
	c, err := w.load()
	if err != nil {
		t.Fatal(err)
	}
	want := &Policy{Images: []string{"ghcr.io/example/"}, GPUs: true}
	if !reflect.DeepEqual(c.Allow, want) || c.sendsLogs() || c.Origins()[knobGPUs] != w.path || c.Origins()[knobBinds] != w.path ||
		c.Origins()[knobSendLogs] != w.path || c.JSONFile() != w.path || c.File() != w.p.conf {
		t.Errorf("%+v %v", c.Allow, c.Origins())
	}
	if ws := c.Warnings(); len(ws) != 1 || !strings.Contains(ws[0], "read in this release only, and its settings win") {
		t.Errorf("%q", ws)
	}
	// What status prints lists every knob of the policy.
	text := c.JSONAsConf()
	for _, line := range []string{"ZYGOTE_ALLOWED_IMAGES = ghcr.io/example/\n", "ZYGOTE_ALLOW_GPUS = True\n", "ZYGOTE_ALLOW_DOCKER_SOCKET = False\n",
		"ZYGOTE_ALLOWED_WRITABLE_BINDS = \n", "ZYGOTE_SEND_LOGS = False\n"} {
		if !strings.Contains(text, line) {
			t.Errorf("no %q in\n%s", line, text)
		}
	}
	if strings.Contains(text, knobURL) {
		t.Errorf("the service is in:\n%s", text)
	}
	// It reads back as the same settings.
	w.write("{}")
	w.site(text)
	back, err := w.load()
	if err != nil || !reflect.DeepEqual(back.Allow, want) || back.sendsLogs() {
		t.Errorf("read back: %+v %v", back, err)
	}
	// The copy install wrote is not the administrator's.
	if err := os.Remove(w.path); err != nil {
		t.Fatal(err)
	}
	if err := saveInstalled(w.path, w.kept, "https://fleet.test", []string{w.mine}); err != nil {
		t.Fatal(err)
	}
	if c, err := w.load(); err != nil || c.JSONFile() != "" || len(c.Warnings()) != 0 {
		t.Errorf("the installer's copy: %+v %v", c, err)
	}
}

// What an earlier install kept becomes the configuration once, with the
// same settings, and the JSON stays.
func TestConvertInstalled(t *testing.T) {
	w := newInstalledWorld(t)
	if done, err := convertInstalled(w.p); done != "" || err != nil {
		t.Fatalf("with nothing: %v %v", done, err)
	}
	if err := saveInstalled(filepath.Join(t.TempDir(), "x.json"), w.kept, "https://fleet.test", []string{w.mine, w.theirs}); err != nil {
		t.Fatal(err)
	}
	before, err := w.load()
	if err != nil {
		t.Fatal(err)
	}
	if done, err := convertInstalled(w.p); done == "" || err != nil {
		t.Fatalf("%v %v", done, err)
	}
	after, err := w.load()
	if err != nil {
		t.Fatal(err)
	}
	if after.Service != before.Service || !slices.Equal(after.ReleaseKeys, before.ReleaseKeys) || !reflect.DeepEqual(after.Allow, before.Allow) ||
		after.File() != w.p.conf || !strings.HasSuffix(after.Origins()[knobURL], "00-install.conf:2") {
		t.Errorf("before %+v\nafter %+v %v", before, after, after.Origins())
	}
	for _, p := range []string{w.p.conf, filepath.Join(w.p.dir, "00-install.conf"), w.kept} {
		info, err := os.Stat(p)
		if err != nil || p != w.kept && info.Mode().Perm() != 0o644 {
			t.Errorf("%s: %v %v", p, info, err)
		}
	}
	if keys, _ := os.ReadDir(w.p.keys); len(keys) != 2 {
		t.Errorf("keys: %v", keys)
	}
	if done, err := convertInstalled(w.p); done != "" || err != nil {
		t.Errorf("again: %v %v", done, err)
	}
	// Install again with one key: the other's file goes, and a root file
	// that the administrator changed stays.
	if err := os.WriteFile(w.p.conf, []byte("LOCAL_CONFIG_DIR = "+w.p.dir+"\nZYGOTE_ALLOW_GPUS = False\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(w.p.keys, "README")
	if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeInstallConf(w.p, "https://fleet.test", []string{w.theirs}); err != nil {
		t.Fatal(err)
	}
	c, err := w.load()
	if err != nil || !slices.Equal(c.ReleaseKeys, []string{w.theirs}) || c.Allow.GPUs {
		t.Errorf("%+v %v", c, err)
	}
	if keys, _ := os.ReadDir(w.p.keys); len(keys) != 2 {
		t.Errorf("keys: %v", keys)
	}
}

// An earlier version's install, after an update is taken back, changes
// settings.json; the next start writes InstallConf from it again.
func TestConvertAfterRollback(t *testing.T) {
	w := newInstalledWorld(t)
	other := filepath.Join(t.TempDir(), "x.json")
	if err := saveInstalled(other, w.kept, "https://fleet.test", []string{w.mine}); err != nil {
		t.Fatal(err)
	}
	if done, err := convertInstalled(w.p); done == "" || err != nil {
		t.Fatalf("%q %v", done, err)
	}
	if err := saveInstalled(other, w.kept, "https://other.test", []string{w.theirs}); err != nil {
		t.Fatal(err)
	}
	done, err := convertInstalled(w.p)
	if err != nil || !strings.Contains(done, "again") || !strings.Contains(done, w.kept) {
		t.Fatalf("%q %v", done, err)
	}
	c, err := w.load()
	if err != nil || c.Service != "https://other.test" || !slices.Equal(c.ReleaseKeys, []string{w.theirs}) {
		t.Fatalf("%+v %v", c, err)
	}
	if done, err := convertInstalled(w.p); done != "" || err != nil {
		t.Errorf("again: %q %v", done, err)
	}

	// An InstallConf that does not say what it was written from is left
	// alone.
	install := filepath.Join(w.p.dir, "00-install.conf")
	if err := os.WriteFile(install, []byte("FLEETD_URL = https://mine.test\nFLEET_RELEASE_KEYS = "+w.mine+"\n"), 0o644); err != nil { //nolint:gosec // configuration, readable by all
		t.Fatal(err)
	}
	if err := saveInstalled(other, w.kept, "https://third.test", []string{w.mine}); err != nil {
		t.Fatal(err)
	}
	if done, err := convertInstalled(w.p); done != "" || err != nil {
		t.Errorf("an administrator's file: %q %v", done, err)
	}
	if c, err := w.load(); err != nil || c.Service != "https://mine.test" {
		t.Errorf("%+v %v", c, err)
	}
}

// The audit trail names the settings that changed by their knobs.
func TestAuditNamesKnobs(t *testing.T) {
	p, err := defaultPolicy()
	if err != nil {
		t.Fatal(err)
	}
	on := true
	c := &Config{Service: "https://fleet.example.org", Allow: p, SelfUpdate: &on, SendLogs: &on, LogBufferMB: 64, caFile: "/etc/ca.pem"}
	before := c.digests()
	if got := slices.Sorted(maps.Keys(before)); !slices.Equal(got, slices.Sorted(slices.Values(Knobs))) {
		t.Errorf("names %v", got)
	}
	changed := *p
	changed.HostPID = !changed.HostPID
	changed.Images = append(slices.Clone(changed.Images), "example.org/x")
	c.Allow, c.LogBufferMB = &changed, 32
	if got := slices.Sorted(slices.Values(changedNames(before, c.digests()))); !slices.Equal(got,
		[]string{knobImages, knobHostPID, knobLogBuffer}) {
		t.Errorf("changed %v", got)
	}
}

// ZYGOTE_SELF_UPDATE is True, False or Auto; Auto, the default, is no choice
// here.
func TestConfSelfUpdate(t *testing.T) {
	for text, want := range map[string]string{
		"":                           "auto",
		"ZYGOTE_SELF_UPDATE = Auto":  "auto",
		"ZYGOTE_SELF_UPDATE = AUTO":  "auto",
		"ZYGOTE_SELF_UPDATE = True":  "true",
		"ZYGOTE_SELF_UPDATE = false": "false",
		"ZYGOTE_SELF_UPDATE = yes":   "error",
	} {
		w := newConfWorld(t)
		w.site(text + "\n")
		c, err := w.load()
		got := "error"
		switch {
		case err != nil:
		case c.SelfUpdate == nil:
			got = "auto"
		default:
			got = strconv.FormatBool(*c.SelfUpdate)
		}
		if got != want {
			t.Errorf("%q: got %s (%v), want %s", text, got, err, want)
		}
	}
}
