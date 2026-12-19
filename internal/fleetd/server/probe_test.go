package server

import (
	"bufio"
	"context"
	"crypto/sha1" //nolint:gosec // RFC 6455
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/release"
)

// fakeNet answers a prober without a network: names resolve as it says,
// and an address that it serves answers with its function.
type fakeNet struct {
	mu       sync.Mutex
	names    map[string][]string
	serve    map[string]func(net.Conn) // by host:port
	dialed   []string
	resolved []string
}

func (n *fakeNet) prober(own ...string) *prober {
	return &prober{
		resolve: func(_ context.Context, host string) ([]netip.Addr, error) {
			n.mu.Lock()
			n.resolved = append(n.resolved, host)
			n.mu.Unlock()
			list, ok := n.names[strings.TrimSuffix(host, ".")]
			if !strings.HasSuffix(host, ".") {
				list, ok = nil, false // only absolute names
			}
			if !ok {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			}
			var out []netip.Addr
			for _, a := range list {
				out = append(out, netip.MustParseAddr(a))
			}
			return out, nil
		},
		dial: func(ctx context.Context, _, address string) (net.Conn, error) {
			n.mu.Lock()
			n.dialed = append(n.dialed, address)
			serve := n.serve[address]
			n.mu.Unlock()
			switch {
			case serve == nil && strings.HasPrefix(address, "203.0.113.7:"):
				<-ctx.Done() // a host that never answers
				return nil, ctx.Err()
			case serve == nil:
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
			}
			client, server := net.Pipe()
			go func() {
				defer func() { _ = server.Close() }()
				serve(server)
			}()
			return client, nil
		},
		own: func() []netip.Addr {
			var out []netip.Addr
			for _, a := range own {
				out = append(out, netip.MustParseAddr(a))
			}
			return out
		},
		dialFor: 50 * time.Millisecond,
	}
}

func (n *fakeNet) dials() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.dialed...)
}

func idle(c net.Conn) { _, _ = c.Read(make([]byte, 1)) }

// stall reads until the connection is closed.
func stall(c net.Conn) { _, _ = io.Copy(io.Discard, c) }

// brokerCert is a certificate for name, and a pool that trusts it.
func brokerCert(t *testing.T, name string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	certFile, keyFile, roots := testCert(t, name)
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	return cert, roots
}

// broker serves TLS with cert, and answers a WebSocket request with status
// and body.
func broker(cert tls.Certificate, status int, body string) func(net.Conn) {
	return func(c net.Conn) {
		tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		if tc.HandshakeContext(context.Background()) != nil {
			return
		}
		req, err := http.ReadRequest(bufio.NewReader(tc))
		if err != nil {
			return
		}
		resp := &http.Response{StatusCode: status, ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
		if status == http.StatusSwitchingProtocols && req.URL.Path == "/ccb/tunnel" && req.Header.Get("Upgrade") == "websocket" {
			sum := sha1.Sum([]byte(req.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) //nolint:gosec // RFC 6455
			resp.Header.Set("Upgrade", "websocket")
			resp.Header.Set("Connection", "Upgrade")
			resp.Header.Set("Sec-WebSocket-Accept", base64.StdEncoding.EncodeToString(sum[:]))
		} else if status == http.StatusSwitchingProtocols {
			resp.StatusCode = http.StatusNotFound
		}
		_ = resp.Write(tc)
	}
}

func steps(r *testResult) string {
	var out []string
	for _, s := range r.Steps {
		out = append(out, fmt.Sprintf("%t %s", s.OK, s.Text))
	}
	return strings.Join(out, "\n")
}

func TestSplitPool(t *testing.T) {
	for value, want := range map[string]string{
		"cm.example.org":                  "cm.example.org 9618",
		"cm.example.org:9619":             "cm.example.org 9619",
		"<192.0.2.1:9618?sock=collector>": "192.0.2.1 9618",
		"[2001:db8::1]:9620":              "2001:db8::1 9620",
		"2001:db8::1":                     "2001:db8::1 9618",
		"cm.example.org:0":                "error",
		"cm.example.org:http":             "error",
		"a.example.org, b.example.org":    "error",
		"":                                "error",
		"[2001:db8::1":                    "error",
	} {
		host, port, err := splitPool(value)
		got := host + " " + port
		if err != nil {
			got = "error"
		}
		if got != want {
			t.Errorf("%q: %q, want %q", value, got, want)
		}
	}
}

func TestProbeRefusesLocalAddresses(t *testing.T) {
	p := (&fakeNet{}).prober("203.0.113.99")
	for _, a := range []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0", "224.0.0.1",
		"255.255.255.255", "::1", "::", "fe80::1", "fd00::1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "2002:a00:1::1", "ff02::1",
		"203.0.113.99", "::ffff:203.0.113.99",
		// IPv6 forms that lead to IPv4.
		"::7f00:1", "::ffff:0:7f00:1", "100::1", "64:ff9b::7f00:1", "64:ff9b:1::7f00:1", "::a00:1", "2001::1",
	} {
		if !p.refused(netip.MustParseAddr(a)) {
			t.Errorf("%s is tested", a)
		}
	}
	for _, a := range []string{"128.104.100.44", "203.0.113.10", "2607:f388::1", "192.0.2.1"} {
		if p.refused(netip.MustParseAddr(a)) {
			t.Errorf("%s is not tested", a)
		}
	}
}

func TestProbePool(t *testing.T) {
	n := &fakeNet{
		names: map[string][]string{"cm.example.org": {"10.0.0.5", "203.0.113.10"}, "inside.example.org": {"10.0.0.5", "::1"},
			"slow.example.org": {"203.0.113.7"}, "closed.example.org": {"203.0.113.8"}, "v6.example.org": {"::7f00:1"}},
		serve: map[string]func(net.Conn){"203.0.113.10:9618": idle, "203.0.113.10:9700": idle},
	}
	p := n.prober()
	pool := poolTarget("")
	for value, want := range map[string]struct {
		ok    bool
		steps string
	}{
		"cm.example.org": {true, "true cm.example.org resolves to 203.0.113.10.\n" +
			"true Port 9618 of 203.0.113.10 accepts connections."},
		"cm.example.org:9618": {true, "true cm.example.org resolves to 203.0.113.10.\n" +
			"true Port 9618 of 203.0.113.10 accepts connections."},
		"cm.example.org.": {true, "true cm.example.org. resolves to 203.0.113.10.\n" +
			"true Port 9618 of 203.0.113.10 accepts connections."},
		// The same, whether a name has only addresses that are not tested
		// or none, and those addresses are never named.
		"inside.example.org":  {false, "false inside.example.org has no public address that the fleet service tests."},
		"nowhere.example.org": {false, "false nowhere.example.org has no public address that the fleet service tests."},
		"v6.example.org":      {false, "false v6.example.org has no public address that the fleet service tests."},
		"127.0.0.1:9618":      {false, "false 127.0.0.1 has no public address that the fleet service tests."},
		"slow.example.org": {false, "true slow.example.org resolves to 203.0.113.7.\n" +
			"false Port 9618 of 203.0.113.7 did not answer within 50ms."},
		"closed.example.org": {false, "true closed.example.org resolves to 203.0.113.8.\n" +
			"false Port 9618 of 203.0.113.8 refuses connections."},
		// Only the port of the default.
		"cm.example.org:9700":             {false, ""},
		"cm.example.org:22":               {false, ""},
		strings.Repeat("a.", 127) + "org": {false, ""},
	} {
		r := p.pool(t.Context(), value, pool)
		if r.OK != want.ok || steps(r) != want.steps {
			t.Errorf("%s: %t %q\n%s", value, r.OK, r.Text, steps(r))
		}
		if want.steps != "" && !strings.Contains(r.Text, "from the fleet service") {
			t.Errorf("%s: %q does not say where it was tested from", value, r.Text)
		}
		if strings.Contains(r.Text+steps(r), "10.0.0.5") {
			t.Errorf("%s: names a private address: %s", value, steps(r))
		}
	}
	if r := p.pool(t.Context(), "cm.example.org:9700", pool); r.Text != "Only port 9618 of a central manager can be tested here." {
		t.Errorf("another port: %q", r.Text)
	}
	if r := p.pool(t.Context(), "cm.example.org:9700", poolTarget("<cm.example.org:9700?sock=collector>")); !r.OK {
		t.Errorf("the default's port: %s", steps(r))
	}
	for _, d := range n.dials() {
		if !strings.HasPrefix(d, "203.0.113.") {
			t.Errorf("dialed %s", d)
		}
	}
	for _, name := range n.resolved {
		if !strings.HasSuffix(name, ".") || strings.HasSuffix(name, "..") || len(name) > maxHostName+1 {
			t.Errorf("resolved %q", name)
		}
	}
}

func TestTestTargets(t *testing.T) {
	for def, want := range map[string]testTarget{
		"":                                    {port: "443", path: "/ccb/tunnel"},
		"wss://ccb.example.org/ccb/tunnel":    {port: "443", path: "/ccb/tunnel"},
		"wss://ccb.example.org:8443/x/y?z=1":  {port: "8443", path: "/x/y"},
		"wss://ccb.example.org":               {port: "443", path: "/ccb/tunnel"},
		"https://ccb.example.org:8443/tunnel": {port: "443", path: "/ccb/tunnel"},
	} {
		if got := brokerTarget(def); got != want {
			t.Errorf("broker %q: %+v", def, got)
		}
	}
	for def, want := range map[string]string{"": "9618", "cm.example.org": "9618", "cm.example.org:9700": "9700", "$(OTHER)": "9618"} {
		if got := poolTarget(def); got.port != want {
			t.Errorf("pool %q: %+v", def, got)
		}
	}
}

func TestProbeBroker(t *testing.T) {
	cert, roots := brokerCert(t, "ccb.example.org")
	otherCert, _ := brokerCert(t, "other.example.org")
	n := &fakeNet{
		names: map[string][]string{"ccb.example.org": {"203.0.113.20"}},
		serve: map[string]func(net.Conn){
			"203.0.113.20:443":  broker(cert, http.StatusSwitchingProtocols, ""),
			"203.0.113.20:8443": broker(cert, http.StatusUnauthorized, "missing bearer token\n"),
			"203.0.113.20:8444": broker(cert, http.StatusUnauthorized, "Please log in"),
			"203.0.113.20:9443": broker(cert, http.StatusBadGateway, ""),
			"203.0.113.20:7443": broker(otherCert, http.StatusSwitchingProtocols, ""),
			"203.0.113.20:6443": stall, "203.0.113.20:5444": idle,
		},
	}
	p := n.prober()
	p.roots = roots
	for _, c := range []struct {
		value, def string
		ok         bool
		last       string
	}{
		{"wss://ccb.example.org/ccb/tunnel", "", true, "It accepts WebSocket connections."},
		// The path is the default's, whatever the value's.
		{"wss://ccb.example.org/elsewhere?x=1", "", true, "It accepts WebSocket connections."},
		{"wss://ccb.example.org/ccb/tunnel", "wss://ccb.example.org/elsewhere", false, "It answered the WebSocket request with 404 Not Found."},
		{"wss://ccb.example.org:8443/ccb/tunnel", "wss://x.example.org:8443/ccb/tunnel", true, "It asks for a machine's token, as a broker does."},
		{"wss://ccb.example.org:8444/ccb/tunnel", "wss://x.example.org:8444/ccb/tunnel", false, "It answered, asking for credentials, but not as a broker does."},
		{"wss://ccb.example.org:9443/ccb/tunnel", "wss://x.example.org:9443/", false, "It answered the WebSocket request with 502 Bad Gateway."},
		{"wss://ccb.example.org:7443/ccb/tunnel", "wss://x.example.org:7443/", false, "Its certificate is not valid for ccb.example.org."},
		{"wss://ccb.example.org:5443/ccb/tunnel", "wss://x.example.org:5443/", false, "Port 5443 of 203.0.113.20 refuses connections."},
		{"wss://ccb.example.org:5444/ccb/tunnel", "wss://x.example.org:5444/", false, "It closed the connection during the TLS handshake."},
		// Only the default's port.
		{"wss://ccb.example.org:8443/ccb/tunnel", "", false, ""},
		{"wss://ccb.example.org:443/ccb/tunnel", "wss://x.example.org:8443/", false, ""},
		{"https://ccb.example.org/ccb/tunnel", "", false, ""},
		{"wss://ccb.example.org:99999/x", "", false, ""},
		{"wss://" + strings.Repeat("a.", 127) + "org/", "", false, ""},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		r := p.broker(ctx, c.value, brokerTarget(c.def))
		cancel()
		last := ""
		if len(r.Steps) > 0 {
			last = r.Steps[len(r.Steps)-1].Text
		}
		if r.OK != c.ok || last != c.last {
			t.Errorf("%s (%s): %t %q\n%s", c.value, c.def, r.OK, r.Text, steps(r))
		}
	}
	for _, d := range n.dials() {
		if !strings.HasPrefix(d, "203.0.113.20:") {
			t.Errorf("dialed %s", d)
		}
	}
	// One that holds the connection open runs out of time.
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if r := p.broker(ctx, "wss://ccb.example.org:6443/x", brokerTarget("wss://x.example.org:6443/")); r.OK || !strings.Contains(steps(r), "did not complete a TLS handshake") {
		t.Errorf("stalled: %s", steps(r))
	}
}

// probeRelease is release p 1, whose central manager and broker can be
// tested.
func probeRelease() *release.Release {
	r := knobRelease()
	r.Name = "p"
	r.Variables = map[string]release.Variable{
		"CONDOR_HOST":             {Type: "string", Default: ptr("cm.example.org"), Pattern: `[A-Za-z0-9.:-]+`},
		"CCB_OUTBOUND_NEXT_HOP":   {Type: "string", Default: ptr("wss://ccb.example.org/ccb/tunnel"), Pattern: `wss://[A-Za-z0-9._:/-]+`},
		"RESERVED_MEMORY":         {Type: "int", Default: ptr("1024"), Min: ptr(int64(512))},
		"StartIdleTime":           {Type: "int", Default: ptr("900")},
		"HTC_EP_ALLOWED_NETWORKS": {Type: "string", Default: ptr(""), Pattern: `[0-9.,/]*`},
		"START":                   {Type: release.TypeExpr, Default: ptr("$(START)")},
		"OTHER_HOST":              {Type: "string", Default: ptr("cm.example.org")},
		"RESERVED_DISK":           {Type: "string", Default: ptr("1024")}, // not the type of its kind
	}
	return r
}

func TestSettingKindsAndTests(t *testing.T) {
	f := newFleet(t)
	n := &fakeNet{names: map[string][]string{"cm.example.org": {"203.0.113.10"}, "inside.example.org": {"10.0.0.5"}},
		serve: map[string]func(net.Conn){"203.0.113.10:9618": idle}}
	f.srv.probe = n.prober()
	olive, stan := f.owner(), f.staff()
	h := f.joined(olive, "lab")
	id := h.Token.HostID
	reportFormats(t, h, f.desired(h), release.Formats)
	f.commit(map[string]any{
		"releases/p1.json":      probeRelease(),
		"profiles/default.json": nil,
		"profiles/default.conf": "FLEET_RELEASE = p/1\nSETTABLE_ATTRS_OWNER = CONDOR_HOST\n",
	})
	f.srv.Sync(t.Context())

	kinds := map[string]string{}
	for _, s := range olive.machine(id).Settings {
		kinds[s.Name] = s.Kind
	}
	if want := map[string]string{"CONDOR_HOST": kindPool, "CCB_OUTBOUND_NEXT_HOP": kindBroker, "RESERVED_MEMORY": kindMegabytes,
		"StartIdleTime": kindDuration, "HTC_EP_ALLOWED_NETWORKS": kindNetworks, "START": "", "OTHER_HOST": "", "RESERVED_DISK": ""}; fmt.Sprint(kinds) != fmt.Sprint(want) {
		t.Errorf("kinds = %v", kinds)
	}

	test := func(b *browser, status int, name, value string) *testResult {
		t.Helper()
		var out testResult
		var into any = &out
		if status != http.StatusOK {
			into = nil
		}
		b.expect(status, "POST", "/machines/"+id+"/test", map[string]any{"name": name, "value": value}, into)
		return &out
	}
	if r := test(olive, 200, "condor_host", "cm.example.org"); !r.OK || r.Text != "cm.example.org can be reached from the fleet service." {
		t.Errorf("owner's test: %+v", r)
	}
	if r := test(olive, 200, "CONDOR_HOST", "inside.example.org"); r.OK {
		t.Errorf("a private address was tested: %+v", r)
	}
	test(olive, 403, "CCB_OUTBOUND_NEXT_HOP", "wss://ccb.example.org/ccb/tunnel") // only staff may set it
	test(olive, 422, "OTHER_HOST", "cm.example.org")                              // not a kind that is tested
	test(olive, 422, "RESERVED_MEMORY", "1024")
	test(olive, 422, "NOSUCH", "x")
	test(olive, 422, "CONDOR_HOST", "cm.example.org/evil") // does not fit the release
	test(stan, 200, "CCB_OUTBOUND_NEXT_HOP", "wss://ccb.example.org/ccb/tunnel")

	// A few a minute, for each person.
	for range testsBurst - 2 {
		test(olive, 200, "CONDOR_HOST", "cm.example.org")
	}
	test(olive, 429, "CONDOR_HOST", "cm.example.org")
	test(stan, 200, "CONDOR_HOST", "cm.example.org")

	// Only the port of the default; and the log keeps only so much of a value.
	if r := test(stan, 200, "CONDOR_HOST", "cm.example.org:9700"); r.OK || r.Text != "Only port 9618 of a central manager can be tested here." {
		t.Errorf("another port: %+v", r)
	}
	long := strings.Repeat("a", 300) + ".example.org"
	if r := test(stan, 200, "CONDOR_HOST", long); r.OK {
		t.Errorf("a long name: %+v", r)
	}
	last := f.audit(store.AuditFilter{Events: []string{store.SettingTested.Name}})[0]
	var fields struct{ Value string }
	if err := json.Unmarshal(last.Fields, &fields); err != nil {
		t.Fatal(err)
	}
	shown := []rune(fields.Value)
	if len(shown) == 0 || len(shown) > maxTestedValue+1 || !strings.HasPrefix(long, strings.TrimSuffix(fields.Value, "…")) {
		t.Errorf("long value in the fields: %q", fields.Value)
	}
	if want := "CONDOR_HOST = " + fields.Value + ": not reached from the service."; last.Detail != want {
		t.Errorf("long value in the detail: %q, want %q", last.Detail, want)
	}

	for _, d := range n.dials() {
		if !strings.HasPrefix(d, "203.0.113.") {
			t.Errorf("dialed %s", d)
		}
	}
	tested := f.audit(store.AuditFilter{Events: []string{store.SettingTested.Name}})
	if len(tested) != testsBurst+4 || tested[0].HostID != id || tested[3].Detail != "CONDOR_HOST = cm.example.org: reached from the service." {
		t.Errorf("audit: %d entries, %+v", len(tested), tested[0])
	}
	if refused := f.audit(store.AuditFilter{Events: []string{store.AccessRefused.Name}}); len(refused) != 1 {
		t.Errorf("refusals: %+v", refused)
	}

	// The profile's value names another port.
	f.commit(map[string]any{"profiles/default.conf": "FLEET_RELEASE = p/1\nCONDOR_HOST = cm.example.org:9700\n"})
	f.srv.Sync(t.Context())
	if r := test(stan, 200, "CONDOR_HOST", "cm.example.org:9700"); r.OK || !strings.Contains(steps(r), "Port 9700 of 203.0.113.10 refuses connections.") {
		t.Errorf("the profile's port: %+v", r)
	}

	// Not for a release of the first format, whose variables are not knobs.
	f.commit(map[string]any{"profiles/default.conf": nil, "profiles/default.json": profile{"release": "r/1", "owner_may_set": []string{"a"}}})
	f.srv.Sync(t.Context())
	test(stan, 422, "a", "cm.example.org")
	for _, s := range stan.machine(id).Settings {
		if s.Kind != "" {
			t.Errorf("%s has kind %s", s.Name, s.Kind)
		}
	}
}
