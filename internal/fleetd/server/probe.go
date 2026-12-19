package server

import (
	"bufio"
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
// minute, and only at public addresses: the test must not reach the
// service's own networks.
const (
	testsPerMinute, testsBurst = 6, 6
	poolPort                   = "9618"
	brokerPort                 = "443"
	// testTimeout bounds one test; each connection has dialTimeout of it.
	testTimeout = 10 * time.Second
	dialTimeout = 5 * time.Second
	// testAddresses is how many of a name's addresses are tried.
	testAddresses = 3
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

// refused reports whether an address is not tested.
func (p *prober) refused(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	if !a.IsGlobalUnicast() || a.IsPrivate() || slices.ContainsFunc(refusedNets, func(n netip.Prefix) bool { return n.Contains(a) }) {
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

// addresses resolves host and keeps the addresses that may be tested.
func (p *prober) addresses(ctx context.Context, t *testResult, host string) []netip.Addr {
	var all []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		all = []netip.Addr{a}
	} else {
		var err error
		if all, err = p.resolve(ctx, host); err != nil || len(all) == 0 {
			var dns *net.DNSError
			switch {
			case errors.As(err, &dns) && dns.IsNotFound, err == nil:
				t.step(false, "%s does not resolve: there is no such name.", host)
			case errors.As(err, &dns) && dns.IsTimeout, errors.Is(err, context.DeadlineExceeded):
				t.step(false, "%s did not resolve in time.", host)
			default:
				t.step(false, "%s could not be resolved.", host)
			}
			return nil
		}
	}
	var ok, not []string
	var out []netip.Addr
	for _, a := range all {
		a = a.Unmap()
		if p.refused(a) {
			not = append(not, a.String())
			continue
		}
		ok = append(ok, a.String())
		out = append(out, a)
	}
	if len(ok) > 0 && host != all[0].String() {
		t.step(true, "%s resolves to %s.", host, strings.Join(ok, ", "))
	}
	if len(not) > 0 {
		t.step(len(ok) > 0, "%s is a private or local address, which is not tested.", strings.Join(not, ", "))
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
	if host == "" || strings.ContainsAny(host, " \t,/@") {
		return "", "", errors.New("is not one host")
	}
	return host, port, nil
}

// pool tests a central manager: that it resolves, and accepts connections.
func (p *prober) pool(ctx context.Context, value string) *testResult {
	t := &testResult{Steps: []testStep{}}
	host, port, err := splitPool(value)
	if err != nil {
		t.Text = fmt.Sprintf("%s %s.", value, err)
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

// broker tests a broker's address: that it resolves, accepts connections,
// speaks TLS with a valid certificate and answers a WebSocket request.
func (p *prober) broker(ctx context.Context, value string) *testResult {
	t := &testResult{Steps: []testStep{}}
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "wss" || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		t.Text = value + " is not a wss:// address."
		return t
	}
	port := u.Port()
	if port == "" {
		port = brokerPort
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		t.Text = value + " has no port from 1 to 65535."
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
			t.step(false, "Its certificate is not valid for %s: %s.", u.Hostname(), cert.Err)
		case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
			t.step(false, "It did not complete a TLS handshake in time.")
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrClosedPipe), errors.Is(err, net.ErrClosed), errors.Is(err, syscall.ECONNRESET):
			t.step(false, "It closed the connection during the TLS handshake.")
		default:
			t.step(false, "Its TLS handshake failed: %s.", err)
		}
		t.Text = summary(false, value)
		return t
	}
	t.step(true, "It speaks TLS with a valid certificate for %s.", u.Hostname())
	t.OK = websocket(t, tc, u)
	t.Text = summary(t.OK, value)
	return t
}

// websocket asks for a WebSocket on conn. A broker refuses one without a
// machine's token, so that answer counts too.
func websocket(t *testResult, conn net.Conn, u *url.URL) bool {
	key := make([]byte, 16)
	_, _ = rand.Read(key)
	nonce := base64.StdEncoding.EncodeToString(key)
	req := &http.Request{Method: http.MethodGet, URL: &url.URL{Path: u.EscapedPath(), RawQuery: u.RawQuery}, Host: u.Host, Proto: "HTTP/1.1",
		ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{
			"Upgrade": {"websocket"}, "Connection": {"Upgrade"}, "Sec-Websocket-Key": {nonce}, "Sec-Websocket-Version": {"13"},
			"User-Agent": {"htc-fleetd"},
		}}
	if req.URL.Path == "" {
		req.URL.Path = "/"
	}
	if err := req.Write(conn); err != nil {
		return t.step(false, "It closed the connection before the WebSocket request.")
	}
	resp, err := http.ReadResponse(bufio.NewReader(io.LimitReader(conn, 64<<10)), req)
	if err != nil {
		return t.step(false, "It did not answer the WebSocket request.")
	}
	_ = resp.Body.Close()
	sum := sha1.Sum([]byte(nonce + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) //nolint:gosec // RFC 6455
	switch {
	case resp.StatusCode == http.StatusSwitchingProtocols && resp.Header.Get("Sec-WebSocket-Accept") == base64.StdEncoding.EncodeToString(sum[:]):
		return t.step(true, "It accepts WebSocket connections.")
	case resp.StatusCode == http.StatusUnauthorized:
		return t.step(true, "It answers the WebSocket request by asking for a token, as a broker does.")
	}
	return t.step(false, "It answered the WebSocket request with %s.", resp.Status)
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
	var out *testResult
	if kind == kindPool {
		out = s.probe.pool(ctx, value)
	} else {
		out = s.probe.broker(ctx, value)
	}
	s.log.Info("tested a setting", "machine", h.ID, "principal", q.session.Principal, "name", name, "value", value, "ok", out.OK)
	if err := s.store.Audit(context.WithoutCancel(r.Context()), q.actor(), store.SettingTested, h.ID, name+" = "+value+": "+out.Text,
		store.Fields{"Variable": name, "Value": value, "Reached": out.OK}); err != nil {
		s.log.Error("writing the audit log", "event", store.SettingTested.Name, "err", err)
	}
	writeJSON(w, http.StatusOK, out)
}
