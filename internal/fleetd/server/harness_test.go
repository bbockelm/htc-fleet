package server

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/demo/idp"
	"github.com/htcondor/htc-fleet/internal/fleetd/mint"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/internal/fleetd/testhost"
	"github.com/htcondor/htc-fleet/release"
)

func ptr[T any](v T) *T { return &v }

// Where the service and the identity provider are in a test's network.
const (
	fleetAddr = "127.0.0.1:8001"
	idpAddr   = "127.0.0.1:8002"
)

// fleet is a running service with its repository and identity provider. It is
// in memory but for its files, so a test that has to wait can do so in a
// synctest bubble.
type fleet struct {
	t       *testing.T
	cfg     *config.Config
	opts    Options
	srv     *Server
	url     string
	net     *memNet
	roots   *x509.CertPool
	web     *http.Transport // a client's, at 127.0.0.1
	repo    string
	key     *mldsa.PrivateKey
	hook    func()        // the server's beforeWait, from the next start
	timeout time.Duration // the server's limits on a request, if not 0
	stop    func()
	// stopBroken is stop for a service that cannot stop without an error.
	stopBroken func()
}

func testRelease(version string) *release.Release {
	return &release.Release{
		Format: 1, Name: "r", Version: version,
		Variables: map[string]release.Variable{
			"a": {Type: "string", Default: ptr("a0")},
			"b": {Type: "int", Default: ptr("1"), Min: ptr(int64(1)), Max: ptr(int64(9))},
			"c": {Type: "bool", Default: ptr("true")},
		},
		Components: []release.Component{{
			Name: "main", Image: "example.org/x@sha256:" + strings.Repeat("a", 64), Network: "none",
			ConfigDir: "/etc/x", Files: []release.File{{Path: "x.conf", Template: "A={{a}} B={{b}} C={{c}}\n"}},
		}},
	}
}

// narrow is a release that does not take b=5 or c.
func narrow() *release.Release {
	r := testRelease("narrow")
	r.Variables = map[string]release.Variable{"a": r.Variables["a"], "b": {Type: "int", Default: ptr("1"), Max: ptr(int64(3))}}
	r.Components[0].Files[0].Template = "A={{a}} B={{b}}\n"
	return r
}

// needy is a release with a variable that has no default.
func needy() *release.Release {
	r := testRelease("needy")
	r.Variables["site"] = release.Variable{Type: "string"}
	return r
}

func (f *fleet) git(args ...string) string {
	f.t.Helper()
	cmd := exec.CommandContext(f.t.Context(), "git", append([]string{"-C", f.repo, "-c", "user.name=t", "-c", "user.email=t@example.org", //nolint:gosec // a test's own arguments
		"-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes files, nil to remove one, and returns the commit.
func (f *fleet) commit(files map[string]any) string {
	f.t.Helper()
	for name, v := range files {
		p := filepath.Join(f.repo, name)
		if v == nil {
			if err := os.Remove(p); err != nil {
				f.t.Fatal(err)
			}
			continue
		}
		var data []byte
		var err error
		switch v := v.(type) {
		case string:
			data = []byte(v)
		case *release.Release:
			var e *release.Envelope
			if e, err = release.Sign(v, f.key); err == nil {
				data, err = json.Marshal(e)
			}
		default:
			data, err = json.Marshal(v)
		}
		if err == nil {
			err = os.MkdirAll(filepath.Dir(p), 0o700)
		}
		if err == nil {
			err = os.WriteFile(p, data, 0o600)
		}
		if err != nil {
			f.t.Fatal(err)
		}
	}
	f.git("add", "-A")
	f.git("commit", "-q", "--allow-empty", "-m", "x")
	return f.git("rev-parse", "HEAD")
}

type profile = map[string]any

// newFleet starts a service whose repository has release r/1 and the profiles
// "default" and "other".
// longGroup is longer than a group's name is kept.
var longGroup = strings.Repeat("g", 300)

func newFleet(t *testing.T, change ...func(*fleet)) *fleet {
	t.Helper()
	pub, key := newKey(t)
	f := &fleet{t: t, key: key, net: &memNet{}, url: "http://" + fleetAddr, repo: t.TempDir()}
	f.git("init", "-q", "-b", "main")
	f.commit(map[string]any{
		"releases/1.json":       testRelease("1"),
		"profiles/default.json": profile{"description": "The usual.", "release": "r/1", "values": profile{"a": "a1"}, "owner_may_set": []string{"b"}},
		"profiles/other.json":   profile{"release": "r/1", "values": profile{"a": "a2"}},
		"fleet.json":            profile{"default_profile": "default"},
	})
	f.cfg = &config.Config{
		DataDir: t.TempDir(),
		OIDC: config.OIDC{ClientID: "fleet", StaffGroups: []string{"staff"}, EnrollGroups: []string{"members"},
			ClientSecretFile: filepath.Join(t.TempDir(), "secret")},
		Git:         config.Git{Repository: f.repo},
		ReleaseKeys: []string{release.FormatPublicKey(pub)},
	}
	if err := os.WriteFile(f.cfg.OIDC.ClientSecretFile, []byte("client-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// No repository of packages, whatever programs this machine has, and a
	// key that is quick to make if a test wants one.
	f.opts = Options{Logger: slog.New(slog.NewTextHandler(t.Output(), nil)), PollInterval: time.Hour, tools: &repoTools{}, repoKeyBits: 2048}
	for _, c := range change {
		c(f)
	}
	f.web = f.net.transport("127.0.0.1", f.roots)
	f.start()
	t.Cleanup(func() {
		f.stop()
		f.web.CloseIdleConnections()
	})
	return f
}

// withEnrollLimits replaces the fixed limits of enrollment.
func withEnrollLimits(l enrollmentLimits) func(*fleet) {
	return func(f *fleet) { f.opts.enrollment = &l }
}

// withHTTPS serves the service's own certificate, at port 443.
func withHTTPS(f *fleet) {
	f.url = "https://fleet.example.org"
	f.cfg.TLSCertFile, f.cfg.TLSKeyFile, f.roots = testCert(f.t, "fleet.example.org")
}

// client is an HTTP client without a session.
func (f *fleet) client() *http.Client { return &http.Client{Transport: f.web} }

// at is the fleet as seen by a client at another address.
func (f *fleet) at(address string) *fleet {
	out := *f
	out.web = f.net.transport(address, f.roots)
	f.t.Cleanup(out.web.CloseIdleConnections)
	return &out
}

func withPoolTokens(f *fleet) {
	k := filepath.Join(f.t.TempDir(), "fleet-key")
	if err := mint.CreateKey(k); err != nil {
		f.t.Fatal(err)
	}
	f.cfg.PoolTokens = config.PoolTokens{Enabled: true, SigningKeyFile: k, TrustDomain: "pool.example.org"}
}

// start serves, and waits for the first check of the repository.
func (f *fleet) start() {
	f.t.Helper()
	addr := fleetAddr
	if strings.HasPrefix(f.url, "https://") {
		addr = strings.TrimPrefix(f.url, "https://") + ":443"
	}
	ln, idpLn := f.net.listen(addr), f.net.listen(idpAddr)
	cfg := *f.cfg
	cfg.PublicURL = f.url
	cfg.OIDC.Issuer = "http://" + idpAddr
	if err := cfg.Finish(); err != nil {
		f.t.Fatal(err)
	}
	provider := idp.New(idp.Config{Issuer: cfg.OIDC.Issuer, ClientID: "fleet", ClientSecret: "client-secret", RedirectURI: f.url + "/login/callback",
		Users: []idp.User{{Sub: "olive", Name: "Olive", Groups: []string{"members", "unrelated"},
			Claims: map[string]any{"email": "olive@example.org", "eppn": "olive@example.edu"}}, {Sub: "stan", Groups: []string{"staff"},
			Claims: map[string]any{"isMemberOf": []string{"staff"}}},
			{Sub: "ida", IDTokenClaims: map[string]any{"groups": []string{"members"}}},
			// Groups in both: the ID token's do not count.
			{Sub: "uma", Groups: []string{"unrelated"}, IDTokenClaims: map[string]any{"groups": []string{"staff"}}},
			// A group too long to keep whole, twice over.
			{Sub: "lena", Groups: []string{longGroup, longGroup + "x", "members"}}}})
	idpSrv := &http.Server{Handler: provider.Handler(), ReadHeaderTimeout: time.Minute}
	go func() { _ = idpSrv.Serve(idpLn) }()
	var err error
	if f.srv, err = New(f.t.Context(), &cfg, f.opts); err != nil {
		f.t.Fatal(err)
	}
	f.srv.oidc.client.Transport = f.web
	f.srv.beforeWait = f.hook
	if f.timeout != 0 {
		f.srv.readTimeout, f.srv.writeTimeout = f.timeout, f.timeout
	}
	f.srv.Sync(f.t.Context())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.srv.Run(ctx, ln) }()
	stopped := false
	end := func(fails bool) {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if err := <-done; (err != nil) != fails {
			f.t.Errorf("Run: %v", err)
		}
		_ = idpSrv.Close()
	}
	f.stop, f.stopBroken = func() { end(false) }, func() { end(true) }
}

// browser is a person who is signed in.
type browser struct {
	f      *fleet
	cookie string
	csrf   string
	who    store.Actor
}

// signIn signs someone in without the identity provider.
func (f *fleet) signIn(name string, groups ...string) *browser {
	f.t.Helper()
	p := &browser{f: f, who: store.Actor{Principal: "https://idp.example.org," + name, Name: name}}
	id, err := f.srv.store.CreateSession(f.t.Context(), p.who, groups, store.Sent{Groups: groups, Claims: []string{"groups", "name", "sub"}})
	if err != nil {
		f.t.Fatal(err)
	}
	p.cookie = id
	var s webSessionInfo
	p.get("/session", &s)
	p.csrf = s.CSRF
	return p
}

func (f *fleet) owner() *browser { return f.signIn("olive", "members") }
func (f *fleet) staff() *browser { return f.signIn("stan", "staff") }

// request sends one request as the person and returns the status and body.
func (p *browser) request(method, path string, body any) (int, string) {
	p.f.t.Helper()
	status, out, _ := p.do(method, path, body)
	return status, out
}

// do is request that returns the headers of the response too.
func (p *browser) do(method, path string, body any) (int, string, http.Header) {
	p.f.t.Helper()
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			p.f.t.Fatal(err)
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(p.f.t.Context(), method, p.f.url+path, in)
	if err != nil {
		p.f.t.Fatal(err)
	}
	if p.cookie != "" {
		req.AddCookie(&http.Cookie{Name: p.f.srv.cookieName(sessionCookie), Value: p.cookie}) //nolint:gosec // a request's cookie
	}
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", p.f.url)
		req.Header.Set(csrfHeader, p.csrf)
	}
	resp, err := p.f.web.RoundTrip(req)
	if err != nil {
		p.f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		p.f.t.Fatal(err)
	}
	return resp.StatusCode, string(out), resp.Header
}

func (p *browser) expect(status int, method, path string, body, out any) string {
	p.f.t.Helper()
	got, text := p.request(method, webPrefix+path, body)
	if got != status {
		p.f.t.Fatalf("%s %s: %d, want %d: %s", method, path, got, status, text)
	}
	if out != nil {
		if err := json.Unmarshal([]byte(text), out); err != nil {
			p.f.t.Fatalf("%s %s: %v: %s", method, path, err, text)
		}
	}
	return text
}

func (p *browser) get(path string, out any) {
	p.f.t.Helper()
	p.expect(200, "GET", path, nil, out)
}

func (p *browser) post(path string, body any) {
	p.f.t.Helper()
	p.expect(200, "POST", path, body, nil)
}

func (p *browser) machine(id string) *webMachineInfo {
	p.f.t.Helper()
	var m webMachineInfo
	p.get("/machines/"+id, &m)
	return &m
}

func (f *fleet) newHost(name string) *testhost.Host {
	h := testhost.New(f.url, name)
	h.Client = f.client()
	return h
}

func (f *fleet) host(name string) *testhost.Host {
	f.t.Helper()
	h := f.newHost(name)
	if err := h.Enroll(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	return h
}

// joined is a host that p has authorized and that has an access token.
func (f *fleet) joined(p *browser, name string) *testhost.Host {
	f.t.Helper()
	h := f.host(name)
	p.post("/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true, "label": ""})
	if err := h.Poll(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	return h
}

func (f *fleet) desired(h *testhost.Host) *api.Desired {
	f.t.Helper()
	d, err := h.Desired(f.t.Context(), "", 0)
	if err != nil || d == nil {
		f.t.Fatalf("desired: %v %v", d, err)
	}
	return d
}

func wantCode(t *testing.T, err error, status int, code string) {
	t.Helper()
	e, ok := err.(*testhost.Error) //nolint:errorlint // the client returns it unwrapped
	if !ok || e.Status != status || e.ErrorResponse.Error != code {
		t.Errorf("got %v, want %d %s", err, status, code)
	}
}

func mustHost(f *fleet, h *testhost.Host) *store.Host {
	f.t.Helper()
	out, err := f.srv.store.Host(f.t.Context(), h.Token.HostID)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// audit returns what a filter finds, newest first.
func (f *fleet) audit(filter store.AuditFilter) []store.AuditEntry {
	f.t.Helper()
	if filter.Limit == 0 {
		filter.Limit = 10_000
	}
	log, err := f.srv.store.AuditLog(f.t.Context(), filter)
	if err != nil {
		f.t.Fatal(err)
	}
	return log
}

// httpDo sends a request without a session, following redirects.
func (f *fleet) httpDo(method, path, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(f.t.Context(), method, f.url+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return f.client().Do(req)
}

func newKey(t *testing.T) (*mldsa.PublicKey, *mldsa.PrivateKey) {
	t.Helper()
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key.PublicKey(), key
}
