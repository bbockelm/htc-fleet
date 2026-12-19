package server

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6455 names SHA-1 for Sec-WebSocket-Accept
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/fleetrepo"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/release"
)

// Tests of a central manager or a broker, from the service. Only a person who
// may set the setting on the machine may test a value of it, a few times a
// minute, only at public addresses, and only at the port (and for a broker
// the path) of the setting's own default: the test must not reach the
// service's own networks, nor be a way to probe other ports.
const (
	testsPerMinute, testsBurst = 6, 6
	poolPort                   = "9618"
	brokerPort                 = "443"
	brokerPath                 = "/ccb/tunnel" // golang-ccb's
	// brokerRefusal is what a golang-ccb broker answers a WebSocket request
	// without a token with.
	brokerRefusal = "missing bearer token"
	maxHostName   = 253
	// testTimeout bounds one test; each connection has dialTimeout of it.
	testTimeout = 10 * time.Second
	dialTimeout = 5 * time.Second
	// testAddresses is how many of a name's addresses are tried.
	testAddresses = 3
	// maxTestedValue is how much of a value the log and the audit log keep.
	maxTestedValue = 120
)

// prober reaches out from the service. Tests replace its parts.
type prober struct {
	resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	dial    func(ctx context.Context, network, address string) (net.Conn, error)
	own     func() []netip.Addr // the service's own addresses
	roots   *x509.CertPool      // nil for the system's
	dialFor time.Duration
}

func newProber() *prober {
	d := &net.Dialer{}
	return &prober{
		resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		dial:    d.DialContext,
		own:     interfaceAddrs,
		dialFor: dialTimeout,
	}
}

func interfaceAddrs() []netip.Addr {
	list, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, a := range list {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Addr().Unmap())
		}
	}
	return out
}

// refusedNets are not tested, besides what is not global unicast: private,
// shared and special networks, and those that lead to IPv4 through IPv6.
var refusedNets = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4",
		"64:ff9b::/96", "64:ff9b:1::/48", "2001::/32", "2002::/16", "fc00::/7",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// globalIPv6 holds the IPv6 addresses that may be tested, but for
// refusedNets. The others include forms that lead to IPv4.
var globalIPv6 = netip.MustParsePrefix("2000::/3")

// refused reports whether an address is not tested.
func (p *prober) refused(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	if a.Is6() && !globalIPv6.Contains(a) || !a.IsGlobalUnicast() || a.IsPrivate() || slices.ContainsFunc(refusedNets, func(n netip.Prefix) bool { return n.Contains(a) }) {
		return true
	}
	return slices.Contains(p.own(), a)
}

// testStep is one thing that a test found.
type testStep struct {
	OK   bool   `json:"ok"`
	Text string `json:"text"`
}

// testResult is what a test found, for people.
type testResult struct {
	OK    bool       `json:"ok"`
	Text  string     `json:"text"`
	Steps []testStep `json:"steps"`
}

func (t *testResult) step(ok bool, format string, args ...any) bool {
	t.Steps = append(t.Steps, testStep{ok, fmt.Sprintf(format, args...)})
	return ok
}

// addresses resolves host and keeps the addresses that may be tested. It
// says the same whether the name does not resolve or resolves only to
// addresses that are not tested, and never names those.
func (p *prober) addresses(ctx context.Context, t *testResult, host string) []netip.Addr {
	var all []netip.Addr
	literal := false
	if a, err := netip.ParseAddr(host); err == nil {
		all, literal = []netip.Addr{a}, true
	} else if len(host) <= maxHostName && host != "" {
		// Absolute, so that the service's own search domains do not apply.
		all, _ = p.resolve(ctx, strings.TrimSuffix(host, ".")+".")
	}
	var ok []string
	var out []netip.Addr
	for _, a := range all {
		a = a.Unmap().WithZone("")
		if p.refused(a) || slices.Contains(out, a) {
			continue
		}
		ok = append(ok, a.String())
		out = append(out, a)
	}
	switch {
	case len(out) == 0:
		t.step(false, "%s has no public address that the fleet service tests.", host)
		return nil
	case !literal:
		t.step(true, "%s resolves to %s.", host, strings.Join(ok, ", "))
	}
	if len(out) > testAddresses {
		out = out[:testAddresses]
	}
	return out
}

// connect reaches port at the first address that answers.
func (p *prober) connect(ctx context.Context, t *testResult, addrs []netip.Addr, port string) net.Conn {
	for _, a := range addrs {
		dctx, cancel := context.WithTimeout(ctx, p.dialFor)
		conn, err := p.dial(dctx, "tcp", net.JoinHostPort(a.String(), port))
		cancel()
		if err == nil {
			t.step(true, "Port %s of %s accepts connections.", port, a)
			return conn
		}
		var ne net.Error
		switch {
		case errors.Is(err, syscall.ECONNREFUSED):
			t.step(false, "Port %s of %s refuses connections.", port, a)
		case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout():
			t.step(false, "Port %s of %s did not answer within %s.", port, a, p.dialFor)
		default:
			t.step(false, "Port %s of %s cannot be reached.", port, a)
		}
	}
	return nil
}

// testTarget is where a test goes besides the host: the port, and for a broker
// the path, of the setting's own default.
type testTarget struct{ port, path string }

// poolTarget is the port of a central manager's default, or 9618.
func poolTarget(def string) testTarget {
	if _, port, err := splitPool(def); err == nil {
		return testTarget{port: port}
	}
	return testTarget{port: poolPort}
}

// brokerTarget is the port and path of a broker's default, or 443 and
// golang-ccb's path.
func brokerTarget(def string) testTarget {
	t := testTarget{port: brokerPort, path: brokerPath}
	if u, err := url.Parse(def); err == nil && u.Scheme == "wss" && u.Hostname() != "" {
		t.port = cmp.Or(u.Port(), brokerPort)
		if u.EscapedPath() != "" {
			t.path = u.EscapedPath()
		}
	}
	return t
}

// splitPool reads a central manager's address as HTCondor writes it: a
// host, host:port, or <host:port?...>.
func splitPool(value string) (host, port string, err error) {
	v := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(value), "<"), ">")
	v, _, _ = strings.Cut(v, "?")
	host, port = v, poolPort
	if h, p, err := net.SplitHostPort(v); err == nil {
		host, port = h, p
	} else if strings.HasPrefix(v, "[") || strings.Count(v, ":") == 1 {
		return "", "", errors.New("is not a host, or a host and a port")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", "", errors.New("has no port from 1 to 65535")
	}
	if host == "" || len(host) > maxHostName || strings.ContainsAny(host, " \t,/@") {
		return "", "", errors.New("is not one host")
	}
	return host, port, nil
}

// pool tests a central manager: that it resolves, and accepts connections
// at the port of to.
func (p *prober) pool(ctx context.Context, value string, to testTarget) *testResult {
	t := &testResult{Steps: []testStep{}}
	host, port, err := splitPool(value)
	if err != nil {
		t.Text = fmt.Sprintf("%s %s.", value, err)
		return t
	}
	if port != to.port {
		t.Text = fmt.Sprintf("Only port %s of a central manager can be tested here.", to.port)
		return t
	}
	if conn := p.connect(ctx, t, p.addresses(ctx, t, host), port); conn != nil {
		_ = conn.Close()
		t.OK = true
	}
	t.Text = summary(t.OK, value)
	return t
}

func summary(ok bool, value string) string {
	if ok {
		return value + " can be reached from the fleet service."
	}
	return value + " cannot be reached from the fleet service."
}

// broker tests a broker's address: that it resolves, accepts connections
// at the port of to, speaks TLS with a valid certificate and answers a
// WebSocket request at the path of to.
func (p *prober) broker(ctx context.Context, value string, to testTarget) *testResult {
	t := &testResult{Steps: []testStep{}}
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "wss" || u.Hostname() == "" || len(u.Hostname()) > maxHostName || u.User != nil || u.Opaque != "" {
		t.Text = value + " is not a wss:// address."
		return t
	}
	port := cmp.Or(u.Port(), brokerPort)
	if port != to.port {
		t.Text = fmt.Sprintf("Only port %s of a broker can be tested here.", to.port)
		return t
	}
	conn := p.connect(ctx, t, p.addresses(ctx, t, u.Hostname()), port)
	if conn == nil {
		t.Text = summary(false, value)
		return t
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	tc := tls.Client(conn, &tls.Config{ServerName: u.Hostname(), RootCAs: p.roots, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}})
	if err := tc.HandshakeContext(ctx); err != nil {
		var cert *tls.CertificateVerificationError
		switch {
		case errors.As(err, &cert):
			t.step(false, "Its certificate is not valid for %s.", u.Hostname())
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
			t.step(false, "It did not complete a TLS handshake in time.")
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrClosedPipe), errors.Is(err, net.ErrClosed), errors.Is(err, syscall.ECONNRESET):
			t.step(false, "It closed the connection during the TLS handshake.")
		default:
			t.step(false, "Its TLS handshake failed.")
		}
		t.Text = summary(false, value)
		return t
	}
	t.step(true, "It speaks TLS with a valid certificate for %s.", u.Hostname())
	t.OK = websocket(t, tc, u.Host, to.path)
	t.Text = summary(t.OK, value)
	return t
}

// websocket asks for a WebSocket at path on conn. A broker refuses one
// without a machine's token, so that answer counts too.
func websocket(t *testResult, conn net.Conn, host, path string) bool {
	key := make([]byte, 16)
	_, _ = rand.Read(key)
	nonce := base64.StdEncoding.EncodeToString(key)
	req := &http.Request{Method: http.MethodGet, URL: &url.URL{Opaque: path}, Host: host, Proto: "HTTP/1.1",
		ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{
			"Upgrade": {"websocket"}, "Connection": {"Upgrade"}, "Sec-Websocket-Key": {nonce}, "Sec-Websocket-Version": {"13"},
			"User-Agent": {"htc-fleetd"},
		}}
	if err := req.Write(conn); err != nil {
		return t.step(false, "It closed the connection before the WebSocket request.")
	}
	resp, err := http.ReadResponse(bufio.NewReader(io.LimitReader(conn, 64<<10)), req)
	if err != nil {
		return t.step(false, "It did not answer the WebSocket request.")
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	_ = resp.Body.Close()
	sum := sha1.Sum([]byte(nonce + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) //nolint:gosec // RFC 6455
	switch {
	case resp.StatusCode == http.StatusSwitchingProtocols && resp.Header.Get("Sec-WebSocket-Accept") == base64.StdEncoding.EncodeToString(sum[:]):
		return t.step(true, "It accepts WebSocket connections.")
	case resp.StatusCode == http.StatusUnauthorized && strings.TrimSpace(string(body)) == brokerRefusal:
		return t.step(true, "It asks for a machine's token, as a broker does.")
	case resp.StatusCode == http.StatusUnauthorized:
		return t.step(false, "It answered, asking for credentials, but not as a broker does.")
	}
	return t.step(false, "It answered the WebSocket request with %d %s.", resp.StatusCode, http.StatusText(resp.StatusCode))
}

// webTest tests a value of a setting from the service.
func (s *Server) webTest(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	if !webRead(w, r, &in) {
		return
	}
	snap := s.snapshot()
	if snap == nil {
		s.webFail(w, r, errUnavailable)
		return
	}
	h := q.host
	if h.State == store.StateRevoked {
		s.webFail(w, r, store.ErrState)
		return
	}
	a := assign(snap, h.Profile, h.Values, h.Status)
	if a.Profile == nil || a.Release == nil {
		webError(w, http.StatusConflict, "no_profile", "The machine needs a profile first.")
		return
	}
	name, v, ok := a.Release.Lookup(in.Name)
	kind := knobKind(a.Release.Format, name, v)
	if !ok || kind != kindPool && kind != kindBroker {
		webError(w, http.StatusUnprocessableEntity, "not_testable", "Only the central manager and the broker can be tested.")
		return
	}
	if !q.staff && !slices.Contains(a.Profile.OwnerMaySet, name) {
		s.refused(r, q.actor(), store.AccessRefused, h.ID, "staff_only", "Only staff can change "+name+".")
		webError(w, http.StatusForbidden, "staff_only", "Only staff can change "+name+".")
		return
	}
	value, err := fleetrepo.NormalizeValue(name, v, in.Value)
	if err == nil {
		err = v.CheckAs(release.FormatConf, name, value)
	}
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, webFailure{Error: "invalid", Message: "Not tested. The value does not fit the release.",
			Problems: []webProblem{{name, err.Error()}}})
		return
	}
	if !s.testLimit.allow(q.session.Principal) {
		webError(w, http.StatusTooManyRequests, "busy", "Too many tests. Try again in a minute.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), testTimeout)
	defer cancel()
	// The setting's own default fixes the port and the path.
	def, ok := a.Profile.Values[name]
	if !ok && v.Default != nil {
		def = *v.Default
	}
	var out *testResult
	if kind == kindPool {
		out = s.probe.pool(ctx, value, poolTarget(def))
	} else {
		out = s.probe.broker(ctx, value, brokerTarget(def))
	}
	shown := cleanText(value, maxTestedValue)
	s.log.Info("tested a setting", "machine", h.ID, "principal", q.session.Principal, "name", name, "value", shown, "ok", out.OK)
	outcome := "not reached"
	if out.OK {
		outcome = "reached"
	}
	if err := s.store.Audit(context.WithoutCancel(r.Context()), q.actor(), store.SettingTested, h.ID, name+" = "+shown+": "+outcome+" from the service.",
		store.Fields{"Variable": name, "Value": shown, "Reached": out.OK}); err != nil {
		s.log.Error("writing the audit log", "event", store.SettingTested.Name, "err", err)
	}
	writeJSON(w, http.StatusOK, out)
}
