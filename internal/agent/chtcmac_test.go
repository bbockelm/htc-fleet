package agent

import (
	"crypto/mldsa"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/release"
)

// toolRelease runs spark/tools/release with args and reads the release it
// writes, with the content of its "@name" files in place.
func toolRelease(t *testing.T, args ...string) *release.Release {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("tools/release needs python3")
	}
	out := filepath.Join(t.TempDir(), "release")
	cmd := exec.CommandContext(t.Context(), python, append(append([]string{"../../spark/tools/release"}, args...), out)...) //nolint:gosec // the test's own arguments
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

// macPackagePolicy is the policy of a Mac with the htc-mac package: the
// built-in settings, then the 10-mac.conf that the package's postinstall
// writes.
func macPackagePolicy(t *testing.T) *Policy {
	t.Helper()
	data, err := os.ReadFile("../../macmini/package/scripts/postinstall")
	if err != nil {
		t.Fatal(err)
	}
	script := string(data)
	dir := regexp.MustCompile(`(?m)^var=(/\S+)$`).FindStringSubmatch(script)
	body := regexp.MustCompile(`(?s)\ncat > "\$conf\.new" <<EOF\n(.*?\n)EOF\n`).FindStringSubmatch(script)
	if dir == nil || body == nil {
		t.Fatal("postinstall sets no var= or writes no 10-mac.conf in the form this test reads")
	}
	// The here-document as the shell expands it.
	conf := strings.ReplaceAll(strings.ReplaceAll(body[1], "$var", dir[1]), `\\`, `\`)
	if strings.ContainsAny(conf, "$`") {
		t.Fatalf("10-mac.conf has more for the shell to expand than this test knows:\n%s", conf)
	}
	cc := newConf()
	if err := cc.ReadSource(defaultsName, strings.NewReader(defaultsConf)); err != nil {
		t.Fatal(err)
	}
	if err := cc.ReadSource("10-mac.conf", strings.NewReader(conf)); err != nil {
		t.Fatal(err)
	}
	var c Config
	if err := c.fromConf(cc); err != nil {
		t.Fatalf("10-mac.conf: %v\n%s", err, conf)
	}
	if len(c.Allow.Programs) == 0 || len(c.Allow.ConfigDirs) == 0 || len(c.Allow.CondorSettings) == 0 {
		t.Fatalf("10-mac.conf allows no processes: %+v\n%s", c.Allow, conf)
	}
	return c.Allow
}

// TestChtcMacFitsThePackage checks the chtc-mac release against what a Mac
// with the htc-mac package allows, as makePlan does but for the ownership of
// the paths, which depends on the machine.
func TestChtcMacFitsThePackage(t *testing.T) {
	r := toolRelease(t, "--mac", "--version", "test", "--epoch", "0")
	allow := macPackagePolicy(t)
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	e, err := release.Sign(r, key)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := release.Open(e, []*mldsa.PublicKey{key.PublicKey()})
	if err != nil {
		t.Fatal(err)
	}
	if err := checkPlatform(signed, "darwin/arm64", ""); err != nil {
		t.Fatal(err)
	}
	// What the machine does reaches the service only through a report.
	for _, c := range signed.Components {
		if want := []string{"/opt/htc-mac/bin/htc-mac", "report"}; c.Name == "condor" && !slices.Equal(c.Report, want) {
			t.Errorf("the condor component's report is %q, want %q", c.Report, want)
		}
	}
	if err := checkPlatform(signed, "linux/arm64", ""); err == nil {
		t.Error("a Linux machine takes chtc-mac")
	}
	hashes := map[string]map[string]string{}
	for name, values := range map[string]map[string]string{
		"defaults":      nil,
		"another pool":  {"CONDOR_HOST": "cm.example.org"},
		"a lab's group": {"AllowedJobs": `(TARGET.AcctGroup ?: "") == "llm-course"`},
		"the tunnel":    {"USE_OUTBOUND_CCB": "true", "CCB_OUTBOUND_NEXT_HOP": "wss://ccb.example.org/ccb/tunnel"},
	} {
		l, err := release.LayersOf(values, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		rendered, err := signed.RenderLayers(l)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, err := range allow.Refusals(rendered, nil) {
			t.Errorf("%s: the package's settings refuse it: %v", name, err)
		}
		// What start-condor and reload-condor check before HTCondor reads it.
		pool := filepath.Join(t.TempDir(), "pool.d")
		if err := os.Mkdir(pool, 0o750); err != nil {
			t.Fatal(err)
		}
		var text strings.Builder
		for _, c := range rendered.Components {
			for _, f := range c.Files {
				text.WriteString(f.Template)
				if err := os.WriteFile(filepath.Join(pool, f.Path), []byte(f.Template), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, value := range values {
			if !strings.Contains(text.String(), " = "+value+"\n") {
				t.Errorf("%s: %q is not in the files: %s", name, value, text.String())
			}
		}
		check := exec.CommandContext(t.Context(), "bash", "../../macmini/package/check-pool", pool) //nolint:gosec // the test's own directory
		if msg, err := check.CombinedOutput(); err != nil {
			t.Errorf("%s: check-pool refuses it: %v\n%s", name, err, msg)
		}
		p := &plan{rel: rendered, networks: map[string]string{}, parts: map[string]*part{}, needs: map[string][]string{}}
		if err := p.hashAll(); err != nil {
			t.Fatal(err)
		}
		hashes[name] = map[string]string{}
		for c, part := range p.parts {
			hashes[name][c] = part.hash
		}
	}
	for name, h := range hashes {
		if !maps.Equal(h, hashes["defaults"]) {
			t.Errorf("%s replaces a process rather than reloading HTCondor", name)
		}
	}
}

// TestChtcMacTunnelSettings checks the settings of chtc-mac that send
// HTCondor's connections through a broker: off and empty unless set, and
// no value that check-pool would refuse.
func TestChtcMacTunnelSettings(t *testing.T) {
	r := toolRelease(t, "--mac", "--version", "test", "--epoch", "0")
	for name, want := range map[string]string{"USE_OUTBOUND_CCB": "false", "CCB_OUTBOUND_NEXT_HOP": ""} {
		if v := r.Variables[name]; v.Default == nil || *v.Default != want || !v.Reload {
			t.Errorf("%s: default %v, reload %t; want %q and a reload", name, v.Default, v.Reload, want)
		}
	}
	for name, bad := range map[string][]string{
		"USE_OUTBOUND_CCB":      {"yes", "True", ""},
		"CCB_OUTBOUND_NEXT_HOP": {"ws://ccb.example.org/ccb/tunnel", "wss://", "wss://a b", `wss://a"b`, "wss://$(X)", "wss://a, wss://b"},
	} {
		v := r.Variables[name]
		for _, value := range bad {
			if err := v.CheckAs(r.Format, name, value); err == nil {
				t.Errorf("%s = %q is allowed", name, value)
			}
		}
	}
}
