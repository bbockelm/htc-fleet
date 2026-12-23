//go:build e2e

// Package e2e runs the real program against a real Docker, and as a service
// under a real systemd.
package e2e

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/htcondor/htc-fleet/installer"
	"github.com/htcondor/htc-fleet/internal/fleettest"
	"github.com/htcondor/htc-fleet/release"
)

// goarch is also what Docker runs, here as on a Mac.
const goarch = runtime.GOARCH

// run is a test's own name for everything it makes in Docker.
var run = "zyg-" + randomHex(4)

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// docker runs the docker command and fails the test if that fails.
func docker(t *testing.T, args ...string) string {
	t.Helper()
	return dockerWithin(t, commandLimit, args...)
}

func dockerWithin(t *testing.T, limit time.Duration, args ...string) string {
	t.Helper()
	out, err := runDocker(t, limit, "", args...)
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func tryDocker(t *testing.T, args ...string) (string, error) {
	return runDocker(t, commandLimit, "", args...)
}

// How long one command may take. Nothing that the tests run is without a limit.
const (
	commandLimit = 5 * time.Minute
	buildLimit   = 20 * time.Minute // go build, and docker build of a machine
	lookLimit    = 30 * time.Second // what is shown after a failure
)

// runDocker runs docker with this input.
func runDocker(t *testing.T, limit time.Duration, stdin string, args ...string) (string, error) {
	cmd := newLimited(t, limit, "docker", args...)
	cmd.Stdin = strings.NewReader(stdin)
	return cmd.output()
}

// limited is a command that is killed when its time is up, also during the
// cleanup of a test. output or wait ends it.
type limited struct {
	*exec.Cmd
	ctx    context.Context
	cancel context.CancelFunc
	limit  time.Duration
}

func newLimited(t *testing.T, limit time.Duration, name string, args ...string) *limited {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), limit)
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // the tests choose the command
	cmd.WaitDelay = 10 * time.Second               // for whatever it started that holds its output
	return &limited{cmd, ctx, cancel, limit}
}

// explain says so if the command ran out of time.
func (c *limited) explain(err error) error {
	if err != nil && errors.Is(c.ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("killed after %s, its limit: %w", c.limit, err)
	}
	return err
}

func (c *limited) output() (string, error) {
	defer c.cancel()
	out, err := c.CombinedOutput()
	return strings.TrimSpace(string(out)), c.explain(err)
}

func (c *limited) wait() error {
	defer c.cancel()
	return c.explain(c.Wait())
}

// lastLines returns the end of a text.
func lastLines(text string, n int) string {
	lines := strings.Split(text, "\n")
	if len(lines) <= n {
		return text
	}
	return fmt.Sprintf("[%d lines before]\n%s", len(lines)-n, strings.Join(lines[len(lines)-n:], "\n"))
}

// waitLimit is how long eventually waits. A busy machine may be slow, so it
// is generous, and the wait says every minute what it is for.
const waitLimit = 10 * time.Minute

// eventually waits for something, but not past the time for all tests.
func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	began := time.Now()
	limit := waitLimit
	if end, ok := t.Deadline(); ok {
		limit = min(limit, time.Until(end)-2*time.Minute)
	}
	report := time.NewTicker(time.Minute)
	defer report.Stop()
	for !f() {
		if time.Since(began) > limit {
			t.Fatalf("no %s after %s", what, time.Since(began).Round(time.Second))
		}
		select {
		case <-t.Context().Done():
			t.Fatalf("the test ended while waiting for %s", what)
		case <-report.C:
			t.Logf("still waiting for %s after %s", what, time.Since(began).Round(time.Second))
		case <-time.After(500 * time.Millisecond):
		}
	}
	t.Logf("%s after %s", what, time.Since(began).Round(time.Second/10))
}

// service is a fleet service with TLS that containers can reach.
type service struct {
	*fleettest.Server
	key *mldsa.PrivateKey
	pub string
	ca  []byte // PEM

	mu     sync.Mutex
	down   bool
	script []byte
}

func (s *service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	down, script := s.down, s.script
	s.mu.Unlock()
	switch {
	case down:
		http.Error(w, "down", http.StatusBadGateway)
	case r.URL.Path == "/install.sh":
		_, _ = w.Write(script)
	default:
		s.Server.ServeHTTP(w, r)
	}
}

func (s *service) setDown(yes bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = yes
}

// events returns the audit trail as the service has it, each event as
// "name subject actor: text".
func (s *service) events(t *testing.T) (out []string) {
	t.Helper()
	for _, line := range s.Received().Audit {
		ad, err := audit.ParseLine([]byte(line))
		if err != nil {
			t.Fatal(err)
		}
		text := func(name string) string { v, _ := ad.EvaluateAttrString(name); return v }
		if name, ok := strings.CutPrefix(text(audit.AttrType), "app.zygote."); ok {
			out = append(out, fmt.Sprintf("%s %s %s: %s%s", name, text(audit.AttrSubject), text(audit.AttrActor), text(audit.AttrError), text(audit.AttrReason)))
		}
	}
	return out
}

// count returns how many texts contain what.
func count(texts []string, what string) (n int) {
	for _, s := range texts {
		if strings.Contains(s, what) {
			n++
		}
	}
	return n
}

// log returns what the service has of a source's log.
func (s *service) log(source string) (out []string) {
	for _, l := range s.Received().Logs[source] {
		out = append(out, l.Text)
	}
	return out
}

const serviceHost = "host.docker.internal"

func newService(t *testing.T) *service {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	key, err := release.GenerateKey()
	must(err)
	tlsKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	must(err)
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "zyg test"}, DNSNames: []string{serviceHost},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &tlsKey.PublicKey, tlsKey)
	must(err)
	// Docker Desktop forwards to the loopback interface; elsewhere containers
	// come in through the bridge.
	address := "127.0.0.1:0"
	if runtime.GOOS == "linux" {
		address = "0.0.0.0:0"
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", address)
	must(err)
	url := fmt.Sprintf("https://%s:%d", serviceHost, listener.Addr().(*net.TCPAddr).Port)
	s := &service{
		Server: fleettest.New(url), key: key, pub: release.FormatPublicKey(key.PublicKey()),
		ca: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
	s.Interval = 1
	server := &http.Server{
		Handler: s, ReadHeaderTimeout: 10 * time.Second, ErrorLog: log.New(t.Output(), "", 0),
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: tlsKey}}},
	}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() {
		_ = server.Close()
		for _, p := range s.Problems() {
			t.Error("the host broke the protocol:", p)
		}
	})
	return s
}

func (s *service) signed(t *testing.T, r *release.Release) *release.Envelope {
	t.Helper()
	e, err := release.Sign(r, s.key)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (s *service) update(t *testing.T, version string, epoch int, build []byte) *release.Envelope {
	t.Helper()
	e, err := release.SignUpdate(&release.Update{
		Format: release.Format, Version: version, Epoch: epoch, Builds: map[string]string{"linux/" + goarch: sum(build)},
	}, s.key)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func sum(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

// offerInstaller makes the service hand out an installer for a build.
func (s *service) offerInstaller(t *testing.T, build []byte, sum string) {
	t.Helper()
	name := "htc-zygote-linux-" + goarch
	s.Offer(name, build)
	script, err := installer.Render(installer.Params{
		ServiceURL: s.URL, ReleaseKeys: []string{s.pub},
		Builds: map[string]installer.Build{goarch: {URL: s.URL + "/download/" + name, SHA256: sum}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script = script
}

// build compiles htc-zygote for Linux.
func build(t *testing.T, version, arch string, set ...string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "htc-zygote")
	ldflags := "-s -w -X github.com/htcondor/htc-fleet/version.Version=" + version
	for _, s := range set {
		ldflags += " -X " + s
	}
	cmd := newLimited(t, buildLimit, "go", "build", "-trimpath", "-o", path, "-ldflags", ldflags, "../cmd/htc-zygote")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	if out, err := cmd.output(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	data, err := os.ReadFile(path) //nolint:gosec // below t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// registry is a registry in Docker, with images that act as components.
type registry struct {
	inside string // its name on the network run
	ref    map[string]string
}

// The component of version 1, 2, ... runs until it is told to stop; "bad"
// exits at once.
const appImage = `FROM busybox:1.37
ENV VERSION=%s
RUN printf '#!/bin/sh\ntouch /tmp/drained\n' > /bin/drain \
 && printf '#!/bin/sh\ntest -e /tmp/drained && ! test -e /host/busy\n' > /bin/idle \
 && printf '#!/bin/sh\ncat /config/app.conf >> /tmp/reloads\n' > /bin/reload \
 && chmod 755 /bin/drain /bin/idle /bin/reload
CMD ["sh", "-c", "%s"]
`

func newRegistry(t *testing.T) *registry {
	t.Helper()
	r := &registry{inside: run + "-registry:5000", ref: map[string]string{}}
	docker(t, "network", "create", run)
	t.Cleanup(func() { _, _ = tryDocker(t, "network", "rm", run) })
	// Two on the same data: one where Docker itself reaches it without TLS, which
	// is only on its own loopback interface, and one for machines in containers.
	data := run + "-registry:/var/lib/registry"
	address := fmt.Sprintf("127.0.0.1:%d", 20000+time.Now().UnixNano()/1000%20000)
	docker(t, "run", "-d", "--name", run+"-registry-local", "--network", "host", "-v", data, "-e", "REGISTRY_HTTP_ADDR="+address, "registry:2")
	docker(t, "run", "-d", "--name", run+"-registry", "--network", run, "-v", data, "registry:2")
	t.Cleanup(func() {
		_, _ = tryDocker(t, "rm", "-f", run+"-registry", run+"-registry-local")
		_, _ = tryDocker(t, "volume", "rm", run+"-registry")
	})
	serve := "trap 'echo last words; exit 0' TERM; echo serving $(cat /token/pool 2>/dev/null); while :; do sleep 1 & wait; done"
	for name, cmd := range map[string]string{"1": serve, "2": serve, "bad": "echo bad setting; exit 7"} {
		tag := address + "/" + run + "/app:" + name
		if out, err := runDocker(t, commandLimit, fmt.Sprintf(appImage, name, cmd), "build", "-q", "-t", tag, "-"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		eventually(t, "push of "+name, func() bool { _, err := tryDocker(t, "push", "-q", tag); return err == nil })
		digests := docker(t, "inspect", "--format", "{{join .RepoDigests \"\\n\"}}", tag)
		_, digest, ok := strings.Cut(digests, "@")
		if !ok {
			t.Fatalf("no digest for %s: %s", tag, digests)
		}
		digest, _, _ = strings.Cut(digest, "\n")
		r.ref[name] = address + "/" + run + "/app@" + digest
		docker(t, "rmi", tag) // the agent is to download it
	}
	return r
}

// at returns the reference of an image for another way to reach the registry.
func (r *registry) at(address, name string) string {
	_, path, _ := strings.Cut(r.ref[name], "/")
	return address + "/" + path
}

// putFile writes a file in a container.
func putFile(t *testing.T, container, path string, data []byte, mode string) {
	t.Helper()
	script := fmt.Sprintf("mkdir -p $(dirname %[1]s) && cat > %[1]s.tmp && chmod %[2]s %[1]s.tmp && mv %[1]s.tmp %[1]s", path, mode)
	cmd := newLimited(t, commandLimit, "docker", "exec", "-i", container, "sh", "-c", script)
	cmd.Stdin = bytes.NewReader(data)
	if out, err := cmd.output(); err != nil {
		t.Fatalf("%s: %v\n%s", path, err, out)
	}
}

// writeTar writes one program as a tar archive, for docker cp.
func writeTar(w io.WriteCloser, path string, data []byte) error {
	archive := tar.NewWriter(w)
	err := archive.WriteHeader(&tar.Header{Name: path, Mode: 0o755, Size: int64(len(data))})
	if err == nil {
		_, err = archive.Write(data)
	}
	return errors.Join(err, archive.Close(), w.Close())
}

// addHost lets a container on a network find the service by name. Docker
// Desktop has the name already. On Linux it is this host's address on the
// container's network. host-gateway would be the default bridge's address,
// which a machine's own Docker gives its own bridge, so that the machine would
// connect to itself.
func addHost(t *testing.T, network string) []string {
	t.Helper()
	if runtime.GOOS != "linux" {
		return nil
	}
	gateways := docker(t, "network", "inspect", "--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}", network)
	for g := range strings.FieldsSeq(gateways) {
		if ip := net.ParseIP(g); ip != nil && ip.To4() != nil {
			return []string{"--add-host", serviceHost + ":" + g}
		}
	}
	t.Fatalf("the network %s has no IPv4 gateway: %q", network, gateways)
	return nil
}
