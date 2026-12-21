//go:build e2e && windows

// Package wsl installs the htc-fleet-wsl package on this Windows machine,
// connects it to a fleet service, and runs the published chtc-wsl release on
// it, as a lab's PC does. htc-fleetd does not run on Windows: the service
// runs in a WSL distribution of the test's own, and the test passes the
// connections of the package's distribution on to it. It changes the machine
// for good: run it only on a machine made for the test, such as a CI runner.
//
//	set E2E_WSL_MSI=...\htc-fleet-wsl-0.0.1-x64-unsigned.msi
//	set E2E_WSL_SERVICE=...\e2e-service.tar.gz
//	set E2E_WSL_RELEASE=...\chtc-wsl-v1.2.3.json
//	go test -tags e2e -count=1 -v ./e2e/wsl
//
// E2E_WSL_SERVICE is a root file system with htc-fleetd for Linux
// (Dockerfile.service); E2E_WSL_RELEASE a signed chtc-wsl release, as each
// release of htc-fleet attaches it.
package wsl

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/bbockelm/htc-fleet/e2e/fleettest"
)

const (
	// The test's own distribution, where htc-fleetd runs.
	serviceDistro = "htc-fleet-e2e-service"
	// htc-fleetd's port and its identity provider's, in that distribution;
	// WSL passes them on to Windows' localhost.
	fleetdPort = 8380
	idpPort    = 8381
	// The name of the firewall's rule that lets the package's distribution
	// reach the test.
	firewallRule = "htc-fleet-e2e"
)

var (
	htcWSL   = filepath.Join(os.Getenv("ProgramFiles"), "htc-fleet", "htc-wsl.exe")
	data     = filepath.Join(os.Getenv("ProgramData"), "htc-fleet")
	caFile   = filepath.Join(data, "e2e-ca.pem")
	confFile = filepath.Join(data, "config.d", "50-e2e.conf")
)

func TestWSLPackage(t *testing.T) {
	msi, rootfs, releaseFile := os.Getenv("E2E_WSL_MSI"), os.Getenv("E2E_WSL_SERVICE"), os.Getenv("E2E_WSL_RELEASE")
	if msi == "" || rootfs == "" || releaseFile == "" {
		t.Skip("E2E_WSL_MSI, E2E_WSL_SERVICE and E2E_WSL_RELEASE are not all set. The test installs that package on this PC, for good.")
	}
	if _, err := os.Stat(htcWSL); err == nil {
		t.Fatalf("%s is there already; the test needs a PC without the package", htcWSL)
	}
	requireWSL2(t)
	rel := readRelease(t, releaseFile)
	dir := workDir(t)

	// The service, in a distribution of the test's own, with https from a
	// certificate authority of the test.
	s := startService(t, dir, rootfs, releaseFile, rel)
	olive, stan := s.fleet.SignIn("olive"), s.fleet.SignIn("stan")
	machine := "" // until it is enrolled
	t.Cleanup(func() {
		if t.Failed() {
			diagnose(t, s, stan, machine)
		}
	})

	// The package, its settings, and the agent connected to the service.
	install(t, dir, msi, s.fleet.URL)
	trust(t, s)
	refusesOpenCA(t)
	machine = "/machines/" + fleettest.Enroll(t, olive, "CI Windows", htcWSL, "enroll")

	// What the machine's page shows: the release running, every component of
	// it, and the PC as Windows describes it.
	var m fleettest.Machine
	fleettest.Eventually(t, "every component of "+rel.Name+" running", 25*time.Minute, func() (bool, string) {
		stan.Get(machine, &m)
		return m.Running(rel.Components) && m.State.Key == "running", m.Describe()
	})
	if want := rel.Name + " " + rel.Version; m.Release != want {
		t.Errorf("the machine runs %q, not %q", m.Release, want)
	}
	if m.Machine.Host != "wsl" || !regexp.MustCompile(`^\d+\.\d+$`).MatchString(m.Machine.WindowsBuild) {
		t.Errorf("the machine is a %q with Windows build %q", m.Machine.Host, m.Machine.WindowsBuild)
	}
	if name, _ := os.Hostname(); !strings.EqualFold(firstLabel(m.Hostname), firstLabel(name)) {
		t.Errorf("the machine is %q; Windows calls itself %q", m.Hostname, name)
	}
	if len(m.PoolTokens) == 0 {
		t.Error("the machine has no pool token")
	}
	t.Logf("The service hears: %s\nWindows build %s, %s, %s", m.Describe(), m.Machine.WindowsBuild, m.Machine.Product, m.Machine.OS)
	likeGolden(t, stan, machine)
}

// release is what the test needs of the signed release.
type release struct {
	Name, Version string
	Components    []string
}

// readRelease reads the name, version and components of a signed release,
// without checking it: the service does.
func readRelease(t *testing.T, path string) *release {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Payload string `json:"payload"`
	}
	var r struct {
		Name       string `json:"name"`
		Version    string `json:"version"`
		Host       string `json:"host"`
		Components []struct {
			Name string `json:"name"`
		} `json:"components"`
	}
	if err := json.Unmarshal(b, &envelope); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	payload, err := base64.StdEncoding.DecodeString(envelope.Payload)
	if err == nil {
		err = json.Unmarshal(payload, &r)
	}
	if err != nil || r.Name == "" || r.Version == "" || r.Host != "wsl" || len(r.Components) == 0 {
		t.Fatalf("%s is not a release for WSL: %v, %+v", path, err, r)
	}
	out := &release{Name: r.Name, Version: r.Version}
	for _, c := range r.Components {
		out.Components = append(out.Components, c.Name)
	}
	t.Logf("the release: %s %s, with %s", out.Name, out.Version, strings.Join(out.Components, ", "))
	return out
}

// requireWSL2 skips the test where WSL does not answer.
func requireWSL2(t *testing.T) {
	t.Helper()
	out, err := wslTry(t, time.Minute, "--version")
	if err != nil {
		t.Skipf("WSL does not answer here (%v: %s). The test needs a Windows machine with WSL 2 and virtualization, "+
			"such as GitHub's windows-2025 runners; it installs nothing without them.", err, out)
	}
	t.Logf("wsl --version:\n%s", out)
}

// workDir is a directory on the system drive, which the test's distribution
// reaches under /mnt.
func workDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(os.Getenv("SystemDrive")+`\`, "htc-fleet-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !t.Failed() {
			_ = os.RemoveAll(dir) //nolint:gosec // the test's own directory
		}
	})
	return dir
}

// mnt is where a distribution finds a Windows path.
func mnt(t *testing.T, path string) string {
	t.Helper()
	vol := filepath.VolumeName(path)
	if len(vol) != 2 || vol[1] != ':' {
		t.Fatalf("%s is not on a drive", path)
	}
	return "/mnt/" + strings.ToLower(vol[:1]) + filepath.ToSlash(path[2:])
}

// service is the test's fleet service.
type service struct {
	fleet   *fleettest.Fleet
	ca      *x509.Certificate
	gateway netip.Addr // Windows, as WSL's distributions reach it
	log     string     // htc-fleetd's output
	fwd     *forwarder
}

// startService imports the service's distribution, starts htc-fleetd in it
// with a configuration repository that holds the release, and passes on
// connections to it from Windows' address in WSL's network.
func startService(t *testing.T, dir, rootfs, releaseFile string, rel *release) *service {
	t.Helper()
	wslRun(t, 10*time.Minute, "--import", serviceDistro, filepath.Join(dir, "service-disk"), rootfs, "--version", "2")
	t.Cleanup(func() {
		_, _ = wslTry(t, 2*time.Minute, "--terminate", serviceDistro)
		_, _ = wslTry(t, 2*time.Minute, "--unregister", serviceDistro)
	})
	routes := wslRun(t, 5*time.Minute, "-d", serviceDistro, "-u", "root", "--exec", "cat", "/proc/net/route")
	gw, err := gatewayFrom(routes)
	if err != nil {
		t.Fatalf("WSL's gateway: %v\n%s", err, routes)
	}
	s := &service{gateway: gw, log: filepath.Join(dir, "service.log")}
	t.Logf("WSL's distributions reach Windows at %s; Windows' networks of WSL: %s", gw, wslInterfaces())
	if !windowsHas(gw) {
		t.Fatalf("%s, the gateway of WSL's distributions, is not an address of Windows: %s", gw, wslInterfaces())
	}

	// Where the package's distribution connects to. The service's address
	// names the gateway; the test listens on all of Windows' addresses, and
	// the firewall lets in Windows' own networks, WSL's among them.
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port //nolint:forcetypeassert // a TCP listener
	address := fmt.Sprintf("https://%s:%d", gw, port)
	s.fwd = &forwarder{ln: ln, to: net.JoinHostPort("127.0.0.1", strconv.Itoa(fleetdPort))}
	go s.fwd.serve()
	t.Cleanup(s.fwd.close)
	run(t, "netsh", "advfirewall", "firewall", "add", "rule", "name="+firewallRule, "dir=in", "action=allow",
		"protocol=TCP", "localport="+strconv.Itoa(port), "remoteip=localsubnet")
	t.Cleanup(func() {
		_, _ = try(t, time.Minute, "netsh", "advfirewall", "firewall", "delete", "rule", "name="+firewallRule)
	})

	// What htc-fleetd starts with.
	in := filepath.Join(dir, "in")
	if err := os.MkdirAll(filepath.Join(in, "demo"), 0o700); err != nil {
		t.Fatal(err)
	}
	ca, _, _ := fleettest.Certificates(t, in, net.IP(gw.AsSlice()))
	repository(t, filepath.Join(in, "demo", "configuration"), releaseFile, rel)
	copyFile(t, filepath.Join("..", "..", "keys", "ci.pub"), filepath.Join(in, "ci.pub"))
	start := filepath.Join(in, "start.sh")
	writeFile(t, start, `set -e
rm -rf /var/lib/e2e
cp -a "$1" /var/lib/e2e
chmod -R go-rwx /var/lib/e2e
cd /var/lib/e2e
exec /usr/sbin/htc-fleetd demo -dir /var/lib/e2e/demo -machines 0 -log-level info \
	-listen 0.0.0.0:`+strconv.Itoa(fleetdPort)+` -idp-listen 0.0.0.0:`+strconv.Itoa(idpPort)+` -public-url "$2" \
	-tls-cert /var/lib/e2e/cert.pem -tls-key /var/lib/e2e/key.pem -release-key /var/lib/e2e/ci.pub -ready-file "$3"
`)
	ready := filepath.Join(dir, "ready.json")
	out, err := os.Create(s.log)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "wsl.exe", "-d", serviceDistro, "-u", "root", "--exec", //nolint:gosec // the test's own command
		"/bin/sh", mnt(t, start), mnt(t, in), address, mnt(t, ready))
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		if err := <-ended; err != nil {
			t.Logf("htc-fleetd's wsl.exe: %v", err)
		}
		_ = out.Close()
	})
	fleettest.Eventually(t, "the service", 5*time.Minute, func() (bool, string) {
		select {
		case err := <-ended:
			ended <- err
			t.Fatalf("htc-fleetd ended: %v\n%s", err, tail(s.log, 40))
		default:
		}
		var r struct {
			URL string `json:"url"`
		}
		b, err := os.ReadFile(ready) //nolint:gosec // the test's own file
		if err == nil {
			err = json.Unmarshal(b, &r)
		}
		return err == nil && r.URL == address, fmt.Sprint(err)
	})
	s.fleet, s.ca = fleettest.NewFleet(t, address, ca), ca
	return s
}

// gatewayFrom finds the default route's gateway in Linux's /proc/net/route.
func gatewayFrom(routes string) (netip.Addr, error) {
	for line := range strings.SplitSeq(routes, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[1] != "00000000" {
			continue
		}
		b, err := hex.DecodeString(f[2])
		if err != nil || len(b) != 4 {
			return netip.Addr{}, fmt.Errorf("the gateway %q", f[2])
		}
		var a [4]byte
		binary.BigEndian.PutUint32(a[:], binary.LittleEndian.Uint32(b))
		return netip.AddrFrom4(a), nil
	}
	return netip.Addr{}, errors.New("there is no default route")
}

// windowsHas says whether an address is one of Windows'.
func windowsHas(a netip.Addr) bool {
	addrs, _ := net.InterfaceAddrs()
	for _, x := range addrs {
		if p, err := netip.ParsePrefix(x.String()); err == nil && p.Addr().Unmap() == a {
			return true
		}
	}
	return false
}

// wslInterfaces lists Windows' interfaces of WSL, with their addresses.
func wslInterfaces() string {
	ifs, _ := net.Interfaces()
	var out []string
	for _, i := range ifs {
		if !strings.Contains(i.Name, "WSL") {
			continue
		}
		addrs, _ := i.Addrs()
		var list []string
		for _, a := range addrs {
			list = append(list, a.String())
		}
		out = append(out, fmt.Sprintf("%s (%s)", i.Name, strings.Join(list, ", ")))
	}
	if len(out) == 0 {
		return "none"
	}
	return strings.Join(out, "; ")
}

// forwarder passes connections from WSL's network on to htc-fleetd, which
// WSL makes reachable at Windows' localhost.
type forwarder struct {
	ln net.Listener
	to string

	mu    sync.Mutex
	from  map[string]int // connections, by the address they came from
	fails []string       // why connections could not be passed on
}

func (f *forwarder) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.pass(c)
	}
}

func (f *forwarder) pass(c net.Conn) {
	defer func() { _ = c.Close() }()
	host, _, _ := net.SplitHostPort(c.RemoteAddr().String())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	up, err := (&net.Dialer{}).DialContext(ctx, "tcp", f.to)
	cancel()
	f.mu.Lock()
	if f.from == nil {
		f.from = map[string]int{}
	}
	f.from[host]++
	if err != nil && len(f.fails) < 20 {
		f.fails = append(f.fails, err.Error())
	}
	f.mu.Unlock()
	if err != nil {
		return
	}
	defer func() { _ = up.Close() }()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(up, c)
		if tc, ok := up.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		close(done)
	}()
	_, _ = io.Copy(c, up)
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
	<-done
}

func (f *forwarder) close() { _ = f.ln.Close() }

// String says where connections came from.
func (f *forwarder) String() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var from []string
	for host, n := range f.from {
		from = append(from, fmt.Sprintf("%s: %d", host, n))
	}
	slices.Sort(from)
	text := "connections passed on to htc-fleetd, by where they came from: " + strings.Join(from, ", ")
	if len(f.fails) > 0 {
		text += "; failures: " + strings.Join(f.fails, "; ")
	}
	return text
}

// repository makes the service's configuration repository: the release, and
// a profile for Windows PCs that runs it without a pool.
func repository(t *testing.T, repo, releaseFile string, rel *release) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(repo, "releases"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "profiles"), 0o700); err != nil {
		t.Fatal(err)
	}
	copyFile(t, releaseFile, filepath.Join(repo, "releases", rel.Name+"-"+rel.Version+".json"))
	writeFile(t, filepath.Join(repo, "fleet.conf"), "FLEET_DEFAULT_PROFILE_WSL = wsl\n")
	// No central manager is there; the startd runs without one.
	writeFile(t, filepath.Join(repo, "profiles", "wsl.conf"), fmt.Sprintf(
		"FLEET_DESCRIPTION = %s, for the test\nFLEET_RELEASE = %s/%s\nCONDOR_HOST = 127.0.0.1\n", rel.Name, rel.Name, rel.Version))
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"},
		{"-c", "user.name=test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", "commit", "-q", "-m", rel.Name}} {
		run(t, "git", append([]string{"-c", "core.autocrlf=false", "-C", repo}, args...)...)
	}
}

// install installs the package, as IT does, with the service's address and
// the release keys of htc-fleet.
func install(t *testing.T, dir, msi, address string) {
	t.Helper()
	var keys []string
	for _, f := range []string{"ci.pub", "offline.pub"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "keys", f)) //nolint:gosec // the repository's keys
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, strings.Fields(string(b))...)
	}
	log := filepath.Join(dir, "install.log")
	out, err := try(t, 15*time.Minute, "msiexec.exe", "/i", msi, "/qn", "/l*v", log,
		"FLEETD_URL="+address, "FLEET_RELEASE_KEYS="+strings.Join(keys, ","))
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 3010) { // 3010: done, and Windows wants a restart
		t.Fatalf("msiexec /i: %v %s\n%s", err, out, grep(readText(log), regexp.MustCompile(`(?i)return value 3|error|failed`), 40))
	}
	t.Logf("installed; the service %s", strings.TrimSpace(run(t, "sc.exe", "query", "htc-wsl")))
}

// trust names the test's certificate authority in AUTH_SSL_CLIENT_CAFILE, as
// IT would in a file of config.d, and waits until htc-zygote in the
// distribution reads it.
func trust(t *testing.T, s *service) {
	t.Helper()
	// The certificates first, then the setting that names them; a file whose
	// name starts with a dot is not read.
	writeFile(t, caFile, string(fleettest.PEM(s.ca)))
	hidden := filepath.Join(filepath.Dir(confFile), "."+filepath.Base(confFile))
	writeFile(t, hidden, "AUTH_SSL_CLIENT_CAFILE = "+caFile+"\n")
	if err := os.Rename(hidden, confFile); err != nil {
		t.Fatal(err)
	}
	ready := "To connect this machine to " + s.fleet.URL + ": htc-wsl enroll"
	zygoteCA := regexp.MustCompile(`(?m)^AUTH_SSL_CLIENT_CAFILE\s+\S*/20-windows-90-ca\.conf`)
	windowsCA := "AUTH_SSL_CLIENT_CAFILE = " + caFile
	fleettest.Eventually(t, "htc-zygote in the distribution, with the certificate authority", 20*time.Minute, func() (bool, string) {
		text, _ := htcWSLTry(t, "status")
		var missing []string
		if !strings.Contains(text, "Distribution: running") {
			missing = append(missing, "the distribution does not run")
		}
		if regexp.MustCompile(`(?m)^Restart: `).MatchString(text) {
			missing = append(missing, "it has yet to start again for its settings")
		}
		if regexp.MustCompile(`(?m)^Problem: `).MatchString(text) {
			missing = append(missing, "there is a problem")
		}
		if !strings.Contains(text, windowsCA) {
			missing = append(missing, "htc-wsl does not have "+windowsCA)
		}
		if !strings.Contains(text, ready) {
			missing = append(missing, "htc-zygote is not ready to enroll with "+s.fleet.URL)
		}
		if !zygoteCA.MatchString(text) {
			missing = append(missing, "htc-zygote does not have AUTH_SSL_CLIENT_CAFILE from 20-windows-90-ca.conf")
		}
		return len(missing) == 0, strings.Join(missing, "; ") + "\n" + text
	})
}

// refusesOpenCA checks that htc-wsl refuses certificate authorities that
// anybody may change, and keeps its settings until they are fixed.
func refusesOpenCA(t *testing.T) {
	t.Helper()
	const users = "*S-1-5-32-545"
	log := filepath.Join(data, "log", "htc-wsl.log")
	before := len(readText(log))
	run(t, "icacls", caFile, "/grant", users+":(W)")
	fleettest.Eventually(t, "htc-wsl refusing certificate authorities that Users may change", 3*time.Minute, func() (bool, string) {
		text := readText(log)
		if len(text) < before {
			before = 0 // it started again
		}
		news := text[before:]
		return strings.Contains(news, "keeping the settings in use") && strings.Contains(news, "refusing the certificates in "+caFile),
			fleettest.LastLines(news, 10)
	})
	run(t, "icacls", caFile, "/remove:g", users)
	if text, err := htcWSLTry(t, "status"); err != nil || !strings.Contains(text, "Distribution: running") {
		t.Errorf("after the refusal: %v\n%s", err, text)
	}
}

// likeGolden checks that the service says of the PC each thing that the
// machine page's test, web/src/testdata/machines/wsl.json, says of a pretend
// one.
func likeGolden(t *testing.T, stan *fleettest.Person, machine string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "testdata", "machines", "wsl.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]map[string]any
	if err := json.Unmarshal(b, &golden); err != nil {
		t.Fatal(err)
	}
	var live map[string]any
	stan.Get(machine, &live)
	pretend, _ := golden["/machines/wsl"]["machine"].(map[string]any)
	got, _ := live["machine"].(map[string]any)
	if len(pretend) == 0 {
		t.Fatal("wsl.json has no machine")
	}
	for k, v := range pretend {
		if empty(v) {
			continue
		}
		if empty(got[k]) {
			t.Errorf("the service has no %s of the PC; the machine page's test has %v", k, v)
		}
	}
}

func empty(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case float64:
		return v == 0
	case bool:
		return !v
	}
	return false
}

// diagnose shows what the service, htc-wsl and the distributions say, for a
// test that failed.
func diagnose(t *testing.T, s *service, stan *fleettest.Person, machine string) {
	if machine != "" {
		machineLogs(t, s, stan, machine)
	}
	for _, c := range []string{"status", "logs"} {
		out, err := htcWSLTry(t, c)
		if err != nil {
			out += "\n[" + err.Error() + "]"
		}
		t.Logf("--- htc-wsl %s:\n%s", c, fleettest.LastLines(out, 120))
	}
	t.Logf("--- htc-fleetd's output:\n%s", tail(s.log, 80))
	t.Logf("--- %s; Windows' networks of WSL: %s", s.fwd, wslInterfaces())
}

// machineLogs shows what the service says of the machine, and the agent's
// logs that it has.
func machineLogs(t *testing.T, s *service, stan *fleettest.Person, machine string) {
	t.Log(s.fleet.Components(stan, machine))
	var logs struct {
		Lines []struct {
			Time string `json:"time"`
			Text string `json:"text"`
		} `json:"lines"`
	}
	if err := stan.API("GET", machine+"/logs", nil, &logs); err != nil {
		t.Logf("--- the agent's logs, as the service has them: %v", err)
	} else {
		var b strings.Builder
		for _, l := range logs.Lines[max(0, len(logs.Lines)-60):] {
			fmt.Fprintf(&b, "%s %s\n", l.Time, l.Text)
		}
		t.Logf("--- the agent's logs, as the service has them:\n%s", b.String())
	}
}

// htcWSLTry runs htc-wsl.
func htcWSLTry(t *testing.T, args ...string) (string, error) {
	return try(t, 2*time.Minute, htcWSL, args...)
}

// wslRun runs wsl.exe, or fails the test.
func wslRun(t *testing.T, limit time.Duration, args ...string) string {
	t.Helper()
	out, err := wslTry(t, limit, args...)
	if err != nil {
		t.Fatalf("wsl %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// wslTry runs wsl.exe, which says what it says in UTF-8.
func wslTry(t *testing.T, limit time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "wsl.exe", args...) //nolint:gosec // the test's own command
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// run runs a command for at most a minute and returns its output, or fails
// the test.
func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := try(t, time.Minute, name, args...)
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return out
}

// try runs a command and returns what it printed.
func try(t *testing.T, limit time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), limit)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput() //nolint:gosec // the test's own command
	return strings.TrimSpace(string(out)), err
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil { //nolint:gosec // the test's own files
		t.Fatal(err)
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, to, string(b))
}

// readText reads a file in UTF-8, or in UTF-16 with its byte order mark, as
// Windows Installer writes its log. It is empty if the file cannot be read.
func readText(path string) string {
	b, err := os.ReadFile(path) //nolint:gosec // the test's own file, or htc-wsl's log
	if err != nil {
		return ""
	}
	if len(b) >= 2 && b[0] == 0xff && b[1] == 0xfe {
		u := make([]uint16, (len(b)-2)/2)
		for i := range u {
			u[i] = binary.LittleEndian.Uint16(b[2+2*i:])
		}
		return string(utf16.Decode(u))
	}
	return string(b)
}

func tail(path string, n int) string {
	return fleettest.LastLines(readText(path), n)
}

// grep is the last n lines of text that re matches.
func grep(text string, re *regexp.Regexp, n int) string {
	var out []string
	for line := range strings.SplitSeq(text, "\n") {
		if re.MatchString(line) {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return strings.Join(out[max(0, len(out)-n):], "\n")
}

func firstLabel(name string) string {
	label, _, _ := strings.Cut(name, ".")
	return label
}
