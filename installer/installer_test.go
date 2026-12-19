package installer

import (
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/release"
)

func good(t *testing.T) Params {
	t.Helper()
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	pub := release.FormatPublicKey(key.PublicKey())
	return Params{
		ServiceURL:  "https://fleet.example.org",
		ReleaseKeys: []string{pub, pub},
		Builds: map[string]Build{
			"amd64": {URL: "https://fleet.example.org/download/htc-zygote-linux-amd64", SHA256: strings.Repeat("a", 64)},
			"arm64": {URL: "https://fleet.example.org/download/htc-zygote-linux-arm64", SHA256: strings.Repeat("b", 64)},
		},
	}
}

func TestRender(t *testing.T) {
	out, err := Render(good(t))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "@") {
		t.Error("something was not filled in")
	}
	for _, shell := range []string{"sh", "dash", "shellcheck"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		args := []string{"-n"}
		if shell == "shellcheck" {
			args = []string{"--severity=info", "-e", "SC2086", "-"}
		}
		cmd := exec.CommandContext(t.Context(), path, args...) //nolint:gosec // one of the shells above
		cmd.Stdin = strings.NewReader(string(out))
		if msg, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", shell, err, msg)
		}
	}
}

func TestRenderRefuses(t *testing.T) {
	build := func(b Build) func(*Params) { return func(p *Params) { p.Builds["arm64"] = b } }
	sum := strings.Repeat("a", 64)
	for name, change := range map[string]func(*Params){
		"plain http":      func(p *Params) { p.ServiceURL = "http://fleet.example.org" },
		"trailing slash":  func(p *Params) { p.ServiceURL += "/" },
		"quote":           func(p *Params) { p.ServiceURL += "/'; id; '" },
		"substitution":    func(p *Params) { p.ServiceURL += "/$(id)" },
		"backquote":       func(p *Params) { p.ServiceURL += "/`id`" },
		"line break":      func(p *Params) { p.ServiceURL += "\nid" },
		"password":        func(p *Params) { p.ServiceURL = "https://a:b@fleet.example.org" },
		"no keys":         func(p *Params) { p.ReleaseKeys = nil },
		"short key":       func(p *Params) { p.ReleaseKeys = []string{"ml-dsa-87:AAAA"} },
		"key with code":   func(p *Params) { p.ReleaseKeys = []string{p.ReleaseKeys[0] + "\nKEYS\nid"} },
		"no builds":       func(p *Params) { p.Builds = nil },
		"architecture":    func(p *Params) { p.Builds["x) id;;"] = p.Builds["arm64"] },
		"sum":             build(Build{"https://x.example/a", "'; id; '"}),
		"sum line":        build(Build{"https://x.example/a", sum + "\n"}),
		"build URL":       build(Build{"https://x.example/a';id;'", sum}),
		"build not https": build(Build{"file:///etc/passwd", sum}),
	} {
		p := good(t)
		change(&p)
		if out, err := Render(p); err == nil {
			t.Errorf("%s: accepted:\n%s", name, out)
		}
	}
	// The decoder skips line breaks in a key, so they must not get through.
	p := good(t)
	p.ReleaseKeys[0] = p.ReleaseKeys[0][:30] + "\n" + p.ReleaseKeys[0][30:]
	if out, err := Render(p); err == nil && strings.Contains(string(out), p.ReleaseKeys[0]) {
		t.Error("a line break came through in a key")
	}
}

func TestRenderWindows(t *testing.T) {
	p := good(t)
	w := WindowsParams{ServiceURL: p.ServiceURL, ReleaseKeys: p.ReleaseKeys,
		MSI: Build{URL: "https://fleet.example.org/download/htc-fleet-wsl-1.2.3-x64.msi", SHA256: strings.Repeat("c", 64)}}
	out, err := RenderWindows(w)
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`@[A-Z_0-9]+@`).Match(out) {
		t.Error("something was not filled in")
	}
	if !strings.Contains(string(out), "$keys = '"+p.ReleaseKeys[0]+","+p.ReleaseKeys[1]+"'") {
		t.Error("the keys")
	}
	loopback := w
	loopback.MSI.URL = "http://127.0.0.1:8000/htc-fleet-wsl.msi"
	if _, err := RenderWindows(loopback); err == nil {
		t.Error("a loopback MSI without LoopbackMSI")
	}
	loopback.LoopbackMSI = true
	if _, err := RenderWindows(loopback); err != nil {
		t.Errorf("a loopback MSI: %v", err)
	}
	for _, bad := range []func(*WindowsParams){
		func(w *WindowsParams) { w.ServiceURL = "https://fleet.example.org/'; Remove-Item C:\\" },
		func(w *WindowsParams) { w.ServiceURL = "http://fleet.example.org" },
		func(w *WindowsParams) { w.MSI.URL = "http://fleet.example.org/x.msi" },
		func(w *WindowsParams) { w.MSI.URL = "http://127.0.0.1:8000/x'.msi"; w.LoopbackMSI = true },
		func(w *WindowsParams) { w.MSI.URL = "http://fleet.example.org/x.msi"; w.LoopbackMSI = true },
		func(w *WindowsParams) { w.MSI.SHA256 = "x" },
		func(w *WindowsParams) { w.ReleaseKeys = nil },
	} {
		c := w
		bad(&c)
		if _, err := RenderWindows(c); err == nil {
			t.Errorf("accepted %+v", c)
		}
	}
}
