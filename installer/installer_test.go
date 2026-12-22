package installer

import (
	"os"
	"os/exec"
	"path/filepath"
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

// install.ps1 says what it does before each slow step, says while it waits
// what the service does, and stops with a message rather than a trace.
func TestWindowsScriptReports(t *testing.T) {
	p := good(t)
	out, err := RenderWindows(WindowsParams{ServiceURL: p.ServiceURL, ReleaseKeys: p.ReleaseKeys,
		MSI: Build{URL: "https://fleet.example.org/download/htc-fleet-wsl-1.2.3-x64.msi", SHA256: strings.Repeat("c", 64)}})
	if err != nil {
		t.Fatal(err)
	}
	script := string(out)
	for _, want := range []string{
		`Say "Checking Windows and WSL."`,
		// What "htc-wsl status" says while the distribution does not run.
		`Get-Field $status 'Step'`, `Get-Field $status 'What to do'`, `Get-Field $status 'Problem'`,
		// What to send for help.
		"Get-Content -Tail 20", "foreach ($arg in '--version', '--status')", "the people who run $service",
		// Virtualization, and WSL for every account.
		"VirtualizationFirmwareEnabled", "https://aka.ms/enablevirtualization", "Enable-WindowsOptionalFeature -Online -FeatureName VirtualMachinePlatform",
		"Get-AppxPackage -AllUsers", "Install-WslForAll",
		"$global:LASTEXITCODE = [int]$failed",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("install.ps1 does not have %q", want)
		}
	}
	// exit would close the window of irm | iex.
	if m := regexp.MustCompile(`(?m)^[^#\n]*\bexit\b\s*[0-9$(]`).FindString(script); m != "" {
		t.Errorf("install.ps1 exits: %q", m)
	}
	// What throws is in a function, and the one function that the script
	// calls at its top is called in a try whose catch prints the message.
	if !regexp.MustCompile(`(?s)\n    try \{\n        Install-HtcFleet\n    \} catch \{\n.*Write-Host \$text -ForegroundColor Red`).MatchString(script) {
		t.Error("install.ps1 does not call Install-HtcFleet in a try that prints what failed")
	}
	lines := strings.Split(script, "\n")
	indent := func(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }
	for i, l := range lines {
		if !regexp.MustCompile(`\bthrow\b`).MatchString(l) || strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}
		inside := false
		for j := i; j >= 0 && !inside; j-- {
			inside = strings.HasPrefix(strings.TrimSpace(lines[j]), "function ") && (j == i || indent(lines[j]) < indent(l))
		}
		if !inside {
			t.Errorf("line %d throws outside a function: %s", i+1, l)
		}
	}
	var top []string
	for _, l := range lines {
		if m := regexp.MustCompile(`^        (Install-HtcFleet)$`).FindStringSubmatch(l); m != nil {
			top = append(top, m[1])
		}
	}
	if len(top) != 1 {
		t.Errorf("Install-HtcFleet is called %d times at the top", len(top))
	}
}

// The setup program runs the same checks and steps as install.ps1, and says
// with its exit code whether Windows must restart.
func TestPrepareScript(t *testing.T) {
	script := PrepareScript()
	if regexp.MustCompile(`@[A-Z_0-9]+@`).MatchString(script) {
		t.Error("something was not filled in")
	}
	for _, want := range []string{"function Initialize-Wsl", "$restart = Initialize-Wsl", "exit 3010", "exit 1", "Install-WslForAll",
		"VirtualizationFirmwareEnabled", "Get-AppxPackage -AllUsers"} {
		if !strings.Contains(script, want) {
			t.Errorf("the script does not have %q", want)
		}
	}
	p := good(t)
	out, err := RenderWindows(WindowsParams{ServiceURL: p.ServiceURL, ReleaseKeys: p.ReleaseKeys,
		MSI: Build{URL: "https://fleet.example.org/download/htc-fleet-wsl-1.2.3-x64.msi", SHA256: strings.Repeat("c", 64)}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), wslScript) || !strings.Contains(string(out), "$restart = Initialize-Wsl") {
		t.Error("install.ps1 does not run the same checks")
	}
	// PowerShell reads it from standard input, in the console's code page.
	for i, r := range script {
		if r > 0x7e || r < 0x20 && r != '\n' && r != '\t' {
			t.Fatalf("a character that is not plain ASCII at %d: %q", i, r)
		}
	}
	// Where there is PowerShell, both parse.
	ps, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Skip("no PowerShell here")
	}
	for name, text := range map[string]string{"prepare.ps1": script, "install.ps1": string(out)} {
		file := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), ps, "-NoProfile", "-NonInteractive", "-Command", //nolint:gosec // PowerShell, on a file of the test's
			"$e = $null; [void][System.Management.Automation.Language.Parser]::ParseFile($env:SCRIPT, [ref]$null, [ref]$e); if ($e) { $e; exit 1 }")
		cmd.Env = append(os.Environ(), "SCRIPT="+file)
		if msg, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s does not parse: %v\n%s", name, err, msg)
		}
	}
}
