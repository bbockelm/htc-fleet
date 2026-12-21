//go:build e2e

// Package fleettest is what the tests that install a package on a real
// machine share: a certificate authority for the test's fleet service,
// people signed in to the service, enrolling the machine as its owner would,
// and what the service says of the machine.
package fleettest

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
	"strconv"
	"strings"
	"testing"
	"time"
)

// Certificates makes a certificate authority, and the service's certificate
// and key, in PEM files in dir, for localhost, 127.0.0.1 and ips.
func Certificates(t *testing.T, dir string, ips ...net.IP) (ca *x509.Certificate, certFile, keyFile string) {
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
		DNSNames: []string{"localhost"}, IPAddresses: append([]net.IP{net.IPv4(127, 0, 0, 1)}, ips...),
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

// PEM is a certificate in PEM.
func PEM(c *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
}

// Fleet is the service as people reach it.
type Fleet struct {
	T     *testing.T
	URL   string
	Roots *x509.CertPool
}

// NewFleet is the service at address, whose certificate ca signed.
func NewFleet(t *testing.T, address string, ca *x509.Certificate) *Fleet {
	f := &Fleet{T: t, URL: address, Roots: x509.NewCertPool()}
	f.Roots.AddCert(ca)
	return f
}

// Person is someone signed in to the service.
type Person struct {
	f      *Fleet
	client *http.Client
	csrf   string
}

// SignIn signs in at the demo's identity provider, as its page does.
func (f *Fleet) SignIn(who string) *Person {
	f.T.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		f.T.Fatal(err)
	}
	p := &Person{f: f, client: &http.Client{Jar: jar, Timeout: time.Minute,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: f.Roots, MinVersion: tls.VersionTLS12}}}}
	page := p.visit("GET", f.URL+"/login", nil, "")
	if page.Path != "/authorize" {
		f.T.Fatalf("signing in led to %s", page)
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
	p.Get("/session", &s)
	if !s.SignedIn {
		f.T.Fatalf("%s is not signed in", who)
	}
	p.csrf = s.CSRF
	return p
}

// visit sends a request as a browser does, and returns where it led.
func (p *Person) visit(method, address string, body io.Reader, contentType string) *url.URL {
	p.f.T.Helper()
	req, err := http.NewRequestWithContext(p.f.T.Context(), method, address, body)
	if err != nil {
		p.f.T.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if method != "GET" && strings.HasPrefix(address, p.f.URL) {
		req.Header.Set("Origin", p.f.URL)
		req.Header.Set("X-CSRF-Token", p.csrf)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		p.f.T.Fatalf("%s %s: %v", method, address, err)
	}
	_ = resp.Body.Close()
	return resp.Request.URL
}

// API sends a request to the web interface's API and reads the answer into
// out.
func (p *Person) API(method, path string, body, out any) error {
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(p.f.T.Context(), method, p.f.URL+"/web/v1"+path, in)
	if err != nil {
		return err
	}
	if method != "GET" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", p.f.URL)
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

// Get reads path of the API into out, or fails the test.
func (p *Person) Get(path string, out any) {
	p.f.T.Helper()
	if err := p.API("GET", path, nil, out); err != nil {
		p.f.T.Fatal(err)
	}
}

// Post sends body to path of the API and reads the answer into out, or
// fails the test.
func (p *Person) Post(path string, body, out any) {
	p.f.T.Helper()
	if err := p.API("POST", path, body, out); err != nil {
		p.f.T.Fatal(err)
	}
}

// Components says what the service hears of the machine's components.
func (f *Fleet) Components(p *Person, machine string) string {
	var m Machine
	if err := p.API("GET", machine, nil, &m); err != nil {
		return err.Error()
	}
	return "The service hears: " + m.Describe()
}

// Enroll runs the enroll command of the agent, name and args, accepts the
// code that it shows as owner, and returns the machine's id.
func Enroll(t *testing.T, owner *Person, label, name string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // the test's own command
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
		t.Fatalf("%s enroll showed no code: %v\n%s%s", name, err, said.String(), stderr.String())
	}
	var answer struct {
		State     string `json:"state"`
		MachineID string `json:"machine_id"`
	}
	owner.Post("/enrollments/"+url.PathEscape(code), map[string]any{"accept": true, "label": label}, &answer)
	<-scanned // all of stdout is read before Wait closes it
	if err := cmd.Wait(); err != nil || !strings.Contains(said.String(), "This machine is enrolled.") || answer.MachineID == "" {
		t.Fatalf("%s enroll: %v, %+v\n%s%s", name, err, answer, said.String(), stderr.String())
	}
	t.Logf("%s enroll:\n%s", name, said.String())
	return answer.MachineID
}

// Machine is what the service says of a machine, as its page shows it.
type Machine struct {
	State struct {
		Key  string `json:"key"`
		Text string `json:"text"`
	} `json:"state"`
	Hostname string `json:"hostname"`
	Release  string `json:"release"`
	Machine  struct {
		Host         string `json:"host"`
		WindowsBuild string `json:"windows_build"`
		Product      string `json:"product"`
		OS           string `json:"os"`
	} `json:"machine"`
	Components []struct {
		Name    string `json:"name"`
		Program string `json:"program"`
		Image   string `json:"image"`
		State   string `json:"state"`
		Error   string `json:"error"`
	} `json:"components"`
	PoolTokens []struct {
		ID string `json:"id"`
	} `json:"pool_tokens"`
}

// Failed says whether the component failed with an error that has why in it.
func (m *Machine) Failed(name, why string) bool {
	for _, c := range m.Components {
		if c.Name == name {
			return c.State == "failed" && strings.Contains(c.Error, why)
		}
	}
	return false
}

// Running says whether the machine runs the components, each of them.
func (m *Machine) Running(names []string) bool {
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

// Describe is the machine's state, release and components, for a log.
func (m *Machine) Describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s, %s: %s", m.Release, m.State.Key, m.State.Text)
	for _, c := range m.Components {
		what := c.Program
		if what == "" {
			what = c.Image
		}
		fmt.Fprintf(&b, "\n  %s (%s): %s", c.Name, what, c.State)
		if c.Error != "" {
			fmt.Fprintf(&b, ": %s", c.Error)
		}
	}
	return b.String()
}

// Eventually waits until done says yes, and fails with what it said last if
// that takes longer than limit.
func Eventually(t *testing.T, what string, limit time.Duration, done func() (bool, string)) {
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

// LastLines are the last n lines of text.
func LastLines(text string, n int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}
