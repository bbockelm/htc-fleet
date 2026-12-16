package installer

import (
	"encoding/base64"
	"os/exec"
	"strings"
	"testing"
)

func good() Params {
	return Params{
		ServiceURL:  "https://fleet.example.org",
		ReleaseKeys: []string{base64.StdEncoding.EncodeToString(make([]byte, 32))},
		Builds: map[string]Build{
			"amd64": {URL: "https://fleet.example.org/download/htc-zygote-linux-amd64", SHA256: strings.Repeat("a", 64)},
			"arm64": {URL: "https://fleet.example.org/download/htc-zygote-linux-arm64", SHA256: strings.Repeat("b", 64)},
		},
	}
}

func TestRender(t *testing.T) {
	out, err := Render(good())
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
		cmd := exec.CommandContext(t.Context(), path, args...)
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
		"short key":       func(p *Params) { p.ReleaseKeys = []string{"AAAA"} },
		"key with code":   func(p *Params) { p.ReleaseKeys = []string{"'; id; '"} },
		"no builds":       func(p *Params) { p.Builds = nil },
		"architecture":    func(p *Params) { p.Builds["x) id;;"] = p.Builds["arm64"] },
		"sum":             build(Build{"https://x.example/a", "'; id; '"}),
		"sum line":        build(Build{"https://x.example/a", sum + "\n"}),
		"build URL":       build(Build{"https://x.example/a';id;'", sum}),
		"build not https": build(Build{"file:///etc/passwd", sum}),
	} {
		p := good()
		change(&p)
		if out, err := Render(p); err == nil {
			t.Errorf("%s: accepted:\n%s", name, out)
		}
	}
	// The decoder skips line breaks in a key, so they must not get through.
	p := good()
	p.ReleaseKeys[0] = p.ReleaseKeys[0][:10] + "\n" + p.ReleaseKeys[0][10:]
	if out, err := Render(p); err == nil && strings.Contains(string(out), p.ReleaseKeys[0]) {
		t.Error("a line break came through in a key")
	}
}
