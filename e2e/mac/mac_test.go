//go:build e2e && darwin

// Package mac installs the htc-mac package on this Mac, connects it to a
// fleet service, and runs the chtc-mac release on it, as a lab's Mac does.
// Without System Integrity Protection, as on GitHub's runners, it requires
// instead that the guard refuses to start and that the service hears why,
// unless the package's htc-mac is the build for tests (htc_mac_ci_sip_off).
// It changes the Mac for good: run it only on a machine made for the test,
// such as a CI runner.
//
//	E2E_MAC_PKG=dist/htc-mac.pkg go test -tags e2e -count=1 -v ./e2e/mac
package mac

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/demo"
)

const (
	zygote        = "/usr/local/bin/htc-zygote"
	zygoteConfDir = "/private/etc/htc-zygote/config.d"
	zygoteCA      = "/private/etc/htc-zygote/e2e-ca.pem"
	condorConf    = "/opt/htc-mac/etc/condor_config"
	condorLog     = "/private/var/htc-mac/log"
	// The output of a process component.
	componentLogs = "/private/var/run/htc-zygote/logs/edu.wisc.chtc.htc-fleet."
	// What HTCondor needs to run here, and how long condor_master must stay up.
	condorUp = 30 * time.Second
)

func TestMacPackage(t *testing.T) {
	pkg := os.Getenv("E2E_MAC_PKG")
	if pkg == "" {
		t.Skip("E2E_MAC_PKG is not set. The test installs that package on this Mac, for good.")
	}
	protected := sipOn(t)
	dir := t.TempDir()
	releaseDir, components := chtcMac(t, dir)

	// The service, with https from a certificate authority of the test.
	ca, certFile, keyFile := certificates(t, dir)
	state := filepath.Join(dir, "demo")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	repository(t, state, releaseDir)
	ready := filepath.Join(dir, "ready.json")
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- demo.Run(ctx, demo.Options{Dir: state, Listen: "127.0.0.1:0", IDPListen: "127.0.0.1:0", ReadyFile: ready,
			TLSCertFile: certFile, TLSKeyFile: keyFile, Out: io.Discard})
	}()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("the service: %v", err)
		}
	})
	var r demo.Ready
	eventually(t, "the service", time.Minute, func() (bool, string) {
		select {
		case err := <-done:
			done <- err
			t.Fatalf("the service ended: %v", err)
		default:
		}
		b, err := os.ReadFile(ready) //nolint:gosec // the test's own file
		return err == nil && json.Unmarshal(b, &r) == nil, fmt.Sprint(err)
	})
	f := &fleet{t: t, url: r.URL, roots: x509.NewCertPool()}
	f.roots.AddCert(ca)
	olive, stan := f.signIn("olive"), f.signIn("stan")

	// The package, and the agent connected to the service.
	sudo(t, 10*time.Minute, "installer", "-pkg", pkg, "-target", "/")
	trust(t, ca)
	sudo(t, 2*time.Minute, zygote, "install", "-service", r.URL, "-release-keys", r.ReleaseKey)
	id := enroll(t, olive)
	machine := "/machines/" + id
	t.Cleanup(func() {
		if t.Failed() {
			diagnose(t, stan, machine)
		}
	})

	var m machineInfo
	if !protected && !testBuild(t) {
		refusesWithoutSIP(t, stan, machine)
		return
	}

	// Every component runs, as the service hears it.
	eventually(t, "every component of chtc-mac running", 10*time.Minute, func() (bool, string) {
		stan.get(machine, &m)
		return m.running(components), m.describe()
	})

	// HTCondor runs its daemons, and keeps running.
	var master int
	eventually(t, "condor_master starting condor_startd", 5*time.Minute, func() (bool, string) {
		log, _ := sudoTry(t, time.Minute, "cat", condorLog+"/MasterLog")
		master = pid(t, "condor_master")
		started := regexp.MustCompile(`Started DaemonCore process "[^"]*/condor_startd"`).MatchString(log)
		return started && master != 0 && pid(t, "condor_startd") != 0, f.components(stan, machine) + "\n" + lastLines(log, 10)
	})
	eventually(t, fmt.Sprintf("condor_master %d up for %s", master, condorUp), 2*condorUp+time.Minute, func() (bool, string) {
		now := pid(t, "condor_master")
		if now != master {
			t.Fatalf("condor_master %d is gone; now %d. %s", master, now, f.components(stan, machine))
		}
		up := uptime(t, master)
		return up >= condorUp, fmt.Sprintf("up %s", up)
	})
	if who, err := sudoTry(t, time.Minute, "env", "CONDOR_CONFIG="+condorConf, "/opt/htc-mac/condor/bin/condor_who", "-daemons"); err == nil {
		t.Logf("condor_who -daemons:\n%s", who)
	} else {
		t.Errorf("condor_who: %v\n%s", err, who)
	}
	stan.get(machine, &m)
	if !m.running(components) {
		t.Errorf("after HTCondor started, the service hears: %s", m.describe())
	}
	// The startd takes the jobs' directory: else it has a slot of nothing.
	if log, err := sudoTry(t, time.Minute, "cat", condorLog+"/StartLog"); err != nil {
		t.Errorf("StartLog: %v", err)
	} else if bad := regexp.MustCompile(`(?m)^.*(Execute path \(|stat\(\) failed on execute path).*$`).FindString(log); bad != "" {
		t.Errorf("the startd refuses the jobs' directory: %s", bad)
	}
}

// testBuild says whether the installed htc-mac is the build for tests, which
// runs jobs without System Integrity Protection.
func testBuild(t *testing.T) bool {
	t.Helper()
	out := run(t, time.Minute, "go", "version", "-m", "/opt/htc-mac/bin/htc-mac")
	yes := strings.Contains(out, "htc_mac_ci_sip_off")
	t.Logf("htc-mac is the build for tests: %v", yes)
	return yes
}

// chtcMac makes the chtc-mac release as a release does, and returns its
// directory and the names of its components.
func chtcMac(t *testing.T, dir string) (string, []string) {
	t.Helper()
	out := filepath.Join(dir, "chtc-mac")
	run(t, 2*time.Minute, "go", "build", "-o", filepath.Join(dir, "htc-release"), "../../cmd/htc-release")
	run(t, time.Minute, "python3", "../../spark/tools/release", "--mac", "--version", "e2e", "--epoch", "1", out)
	var r struct {
		Components []struct {
			Name string `json:"name"`
		} `json:"components"`
	}
	b, err := os.ReadFile(filepath.Join(out, "release.json")) //nolint:gosec // the test's own file
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err != nil || len(r.Components) == 0 {
		t.Fatalf("the release: %v %s", err, b)
	}
	var names []string
	for _, c := range r.Components {
		names = append(names, c.Name)
	}
	return out, names
}

// repository makes the service's key, and its configuration repository with
// the release signed by that key, before the service starts.
func repository(t *testing.T, state, release string) {
	t.Helper()
	key := filepath.Join(state, "release-signing-key.pem")
	tool := filepath.Join(filepath.Dir(state), "htc-release")
	run(t, time.Minute, tool, "keygen", key)
	repo := filepath.Join(state, "configuration")
	if err := os.MkdirAll(filepath.Join(repo, "releases"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "profiles"), 0o700); err != nil {
		t.Fatal(err)
	}
	signed := run(t, time.Minute, tool, "sign", "-key", key, release)
	files := map[string]string{
		"releases/chtc-mac-e2e.json": signed,
		"fleet.conf":                 "FLEET_DEFAULT_PROFILE_MAC = mac\n",
		// No central manager is there; the startd runs without one.
		"profiles/mac.conf": "FLEET_DESCRIPTION = chtc-mac, for the test\nFLEET_RELEASE = chtc-mac/e2e\nCONDOR_HOST = 127.0.0.1\n",
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"},
		{"-c", "user.name=test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "chtc-mac"}} {
		run(t, time.Minute, "git", append([]string{"-C", repo}, args...)...)
	}
}

// certificates makes a CA and the service's certificate for localhost.
func certificates(t *testing.T, dir string) (ca *x509.Certificate, certFile, keyFile string) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(err)
	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "htc-fleet e2e " + strconv.FormatInt(now.UnixNano(), 36)},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	must(err)
	ca, err = x509.ParseCertificate(caDER)
	must(err)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(err)
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	must(err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	must(err)
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	must(os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	must(os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))
	return ca, certFile, keyFile
}

// trust names the CA in AUTH_SSL_CLIENT_CAFILE, for htc-zygote.
func trust(t *testing.T, ca *x509.Certificate) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		zygoteCA:                       string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})),
		zygoteConfDir + "/50-e2e.conf": "AUTH_SSL_CLIENT_CAFILE = " + zygoteCA + "\n",
	}
	for to, text := range files {
		from := filepath.Join(dir, filepath.Base(to))
		if err := os.WriteFile(from, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		sudo(t, time.Minute, "install", "-m", "644", "-o", "root", "-g", "wheel", from, to)
	}
}

// enroll connects the agent to the service, as the owner would, and returns
// the machine's id.
func enroll(t *testing.T, owner *person) string {
	t.Helper()
	eventually(t, "the agent", 2*time.Minute, func() (bool, string) {
		out, err := sudoTry(t, time.Minute, zygote, "status")
		return err == nil, out
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sudo", "-n", zygote, "enroll") //nolint:gosec // the test's own command
	cmd.WaitDelay = 10 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// The goroutine writes said until scanned is closed; enroll's errors go
	// to stderr.
	var said, stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	codes, scanned := make(chan string, 1), make(chan struct{})
	go func() {
		defer close(scanned)
		defer close(codes)
		lines, asked := bufio.NewScanner(stdout), false
		for lines.Scan() {
			line := strings.TrimSpace(lines.Text())
			fmt.Fprintln(&said, line)
			switch {
			case strings.Contains(line, "shows this code"):
				asked = true
			case asked && line != "":
				codes <- line
				asked = false
			}
		}
	}()
	code, ok := <-codes
	if !ok {
		<-scanned
		err := cmd.Wait()
		t.Fatalf("htc-zygote enroll showed no code: %v\n%s%s", err, said.String(), stderr.String())
	}
	var answer struct {
		State     string `json:"state"`
		MachineID string `json:"machine_id"`
	}
	owner.post("/enrollments/"+url.PathEscape(code), map[string]any{"accept": true, "label": "CI Mac"}, &answer)
	<-scanned // all of stdout is read before Wait closes it
	if err := cmd.Wait(); err != nil || !strings.Contains(said.String(), "This machine is enrolled.") || answer.MachineID == "" {
		t.Fatalf("htc-zygote enroll: %v, %+v\n%s%s", err, answer, said.String(), stderr.String())
	}
	return answer.MachineID
}

// fleet is the service as people reach it.
type fleet struct {
	t     *testing.T
	url   string
	roots *x509.CertPool
}

// person is someone signed in to the service.
type person struct {
	f      *fleet
	client *http.Client
	csrf   string
}

// signIn signs in at the demo's identity provider, as its page does.
func (f *fleet) signIn(who string) *person {
	f.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		f.t.Fatal(err)
	}
	p := &person{f: f, client: &http.Client{Jar: jar, Timeout: time.Minute,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: f.roots, MinVersion: tls.VersionTLS12}}}}
	page := p.visit("GET", f.url+"/login", nil, "")
	if page.Path != "/authorize" {
		f.t.Fatalf("signing in led to %s", page)
	}
	form := url.Values{"user": {who}}
	for _, k := range []string{"client_id", "redirect_uri", "state", "code_challenge", "scope"} {
		form.Set(k, page.Query().Get(k))
	}
	p.visit("POST", page.Scheme+"://"+page.Host+"/authorize", strings.NewReader(form.Encode()), "application/x-www-form-urlencoded")
	var s struct {
		SignedIn bool   `json:"signed_in"`
		CSRF     string `json:"csrf"`
	}
	p.get("/session", &s)
	if !s.SignedIn {
		f.t.Fatalf("%s is not signed in", who)
	}
	p.csrf = s.CSRF
	return p
}

// visit sends a request as a browser does, and returns where it led.
func (p *person) visit(method, address string, body io.Reader, contentType string) *url.URL {
	p.f.t.Helper()
	req, err := http.NewRequestWithContext(p.f.t.Context(), method, address, body)
	if err != nil {
		p.f.t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if method != "GET" && strings.HasPrefix(address, p.f.url) {
		req.Header.Set("Origin", p.f.url)
		req.Header.Set("X-CSRF-Token", p.csrf)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		p.f.t.Fatalf("%s %s: %v", method, address, err)
	}
	_ = resp.Body.Close()
	return resp.Request.URL
}

// api sends a request to the web interface's API and reads the answer into out.
func (p *person) api(method, path string, body, out any) error {
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(p.f.t.Context(), method, p.f.url+"/web/v1"+path, in)
	if err != nil {
		return err
	}
	if method != "GET" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", p.f.url)
		req.Header.Set("X-CSRF-Token", p.csrf)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, b)
	}
	return json.Unmarshal(b, out)
}

func (p *person) get(path string, out any) {
	p.f.t.Helper()
	if err := p.api("GET", path, nil, out); err != nil {
		p.f.t.Fatal(err)
	}
}

func (p *person) post(path string, body, out any) {
	p.f.t.Helper()
	if err := p.api("POST", path, body, out); err != nil {
		p.f.t.Fatal(err)
	}
}

// sipOn says whether System Integrity Protection is on, as csrutil says. On
// GitHub's runners it is off, and cannot be turned on.
func sipOn(t *testing.T) bool {
	out, err := exec.CommandContext(t.Context(), "csrutil", "status").CombinedOutput()
	text := strings.TrimSpace(string(out))
	t.Log(text)
	switch {
	case err == nil && strings.Contains(text, "status: enabled."):
		return true
	case err == nil && strings.Contains(text, "status: disabled."):
		return false
	}
	t.Fatalf("csrutil status: %v: %s", err, text)
	return false
}

// refusesWithoutSIP checks a Mac without System Integrity Protection: the
// machine has chtc-mac and a pool token, the guard refuses to start and the
// service hears why, and HTCondor does not start.
func refusesWithoutSIP(t *testing.T, stan *person, machine string) {
	t.Helper()
	const why = "this Mac takes no jobs while System Integrity Protection is off"
	var m machineInfo
	eventually(t, "the guard's refusal, as the service hears it", 5*time.Minute, func() (bool, string) {
		stan.get(machine, &m)
		return m.failed("guard", why), m.describe()
	})
	if !strings.HasPrefix(m.Release, "chtc-mac ") || len(m.PoolTokens) == 0 {
		t.Errorf("the machine has %q and %d pool tokens: %s", m.Release, len(m.PoolTokens), m.describe())
	}
	for _, program := range []string{"condor_master", "condor_startd"} {
		if p := pid(t, program); p != 0 {
			t.Errorf("%s runs (%d) without the guard", program, p)
		}
	}
}

// machineInfo is what the service says of the machine.
type machineInfo struct {
	State struct {
		Key  string `json:"key"`
		Text string `json:"text"`
	} `json:"state"`
	Release    string `json:"release"`
	Components []struct {
		Name    string `json:"name"`
		Program string `json:"program"`
		State   string `json:"state"`
		Error   string `json:"error"`
	} `json:"components"`
	PoolTokens []struct {
		ID string `json:"id"`
	} `json:"pool_tokens"`
}

// failed says whether the component failed with an error that has why in it.
func (m *machineInfo) failed(name, why string) bool {
	for _, c := range m.Components {
		if c.Name == name {
			return c.State == "failed" && strings.Contains(c.Error, why)
		}
	}
	return false
}

// running says whether the machine runs the components, each of them.
func (m *machineInfo) running(names []string) bool {
	states := map[string]string{}
	for _, c := range m.Components {
		states[c.Name] = c.State
	}
	for _, n := range names {
		if states[n] != "running" {
			return false
		}
	}
	return true
}

func (m *machineInfo) describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s, %s: %s", m.Release, m.State.Key, m.State.Text)
	for _, c := range m.Components {
		fmt.Fprintf(&b, "\n  %s (%s): %s", c.Name, c.Program, c.State)
		if c.Error != "" {
			fmt.Fprintf(&b, ": %s", c.Error)
		}
	}
	return b.String()
}

// components says what the service hears of the machine's components.
func (f *fleet) components(p *person, machine string) string {
	var m machineInfo
	if err := p.api("GET", machine, nil, &m); err != nil {
		return err.Error()
	}
	return "The service hears: " + m.describe()
}

// diagnose shows what the service and the Mac say, for a test that failed.
func diagnose(t *testing.T, stan *person, machine string) {
	t.Log(stan.f.components(stan, machine))
	for _, c := range []struct {
		title string
		cmd   []string
	}{
		{"System Integrity Protection", []string{"csrutil", "status"}},
		{"htc-zygote status", []string{zygote, "status"}},
		{"the agent's log", []string{"tail", "-n", "60", "/private/var/log/htc-zygote.log"}},
		{"the guard's output", []string{"tail", "-n", "30", componentLogs + "guard.log"}},
		{"start-condor's output", []string{"tail", "-n", "30", componentLogs + "condor.log"}},
		{"MasterLog", []string{"tail", "-n", "40", condorLog + "/MasterLog"}},
		{"StartLog", []string{"tail", "-n", "40", condorLog + "/StartLog"}},
	} {
		out, err := sudoTry(t, time.Minute, c.cmd...)
		if err != nil {
			out += "\n[" + err.Error() + "]"
		}
		t.Logf("--- %s:\n%s", c.title, out)
	}
}

// run runs a command and returns its output, or fails the test.
func run(t *testing.T, limit time.Duration, name string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // the test's own command
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s%s", name, strings.Join(args, " "), err, out, stderr.String())
	}
	return string(out)
}

func sudo(t *testing.T, limit time.Duration, args ...string) {
	t.Helper()
	if out, err := sudoTry(t, limit, args...); err != nil {
		t.Fatalf("sudo %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// sudoTry runs a command as root, without asking for a password.
func sudoTry(t *testing.T, limit time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), limit)
	defer cancel()
	out, err := exec.CommandContext(ctx, "sudo", append([]string{"-n"}, args...)...).CombinedOutput() //nolint:gosec // the test's own command
	return strings.TrimSpace(string(out)), err
}

// pid is the process of a program, or 0.
func pid(t *testing.T, program string) int {
	out, err := exec.CommandContext(t.Context(), "pgrep", "-x", program).Output() //nolint:gosec // the test's own command
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.Fields(string(out))[0])
	return n
}

// uptime is how long a process has run, from ps's etime, [[dd-]hh:]mm:ss.
func uptime(t *testing.T, pid int) time.Duration {
	out, err := exec.CommandContext(t.Context(), "ps", "-o", "etime=", "-p", strconv.Itoa(pid)).Output() //nolint:gosec // the test's own command
	if err != nil {
		return 0
	}
	text := strings.TrimSpace(string(out))
	var d time.Duration
	if days, rest, ok := strings.Cut(text, "-"); ok {
		n, _ := strconv.Atoi(days)
		d, text = time.Duration(n)*24*time.Hour, rest
	}
	parts := strings.Split(text, ":")
	for i, unit := range []time.Duration{time.Second, time.Minute, time.Hour} {
		if i < len(parts) {
			n, _ := strconv.Atoi(parts[len(parts)-1-i])
			d += time.Duration(n) * unit
		}
	}
	return d
}

// eventually waits until done says yes, and fails with what it said last if
// that takes longer than limit.
func eventually(t *testing.T, what string, limit time.Duration, done func() (bool, string)) {
	t.Helper()
	began := time.Now()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	report := time.NewTicker(time.Minute)
	defer report.Stop()
	for {
		ok, last := done()
		if ok {
			t.Logf("%s after %s", what, time.Since(began).Round(time.Second/10))
			return
		}
		if time.Since(began) > limit {
			t.Fatalf("no %s after %s. Last:\n%s", what, limit, last)
		}
		select {
		case <-t.Context().Done():
			t.Fatalf("the test ended while waiting for %s", what)
		case <-report.C:
			t.Logf("still waiting for %s: %s", what, last)
		case <-tick.C:
		}
	}
}

func lastLines(text string, n int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}
