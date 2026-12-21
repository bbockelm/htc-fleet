package dockerproxy

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A head of a request that is too long is answered with 431, before it is
// read whole.
func TestHeadIsLimited(t *testing.T) {
	r := newRig(t)
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: r.sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	// Written as the proxy reads, so that the write ends when it stops.
	go func() {
		_, _ = io.WriteString(c, "GET "+api+"/"+strings.Repeat("a", 4<<20)+" HTTP/1.1\r\nHost: d\r\n\r\n")
	}()
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("%s", resp.Status)
	}
	if len(r.d.requests()) != 0 {
		t.Fatalf("Docker got %v", r.d.requests())
	}
}

// A body that is checked has a limit on its size, and on the time to send it.
func TestBodyIsLimited(t *testing.T) {
	r := newRig(t, func(m *Manager) { m.bodyLimit = 100 * time.Millisecond })
	body := r.starter()
	body["Env"] = []string{"A=" + strings.Repeat("x", maxBody)}
	if got := r.do("POST", api+"/containers/create", body); got.status != http.StatusForbidden || !strings.Contains(got.body, "too big") {
		t.Fatalf("a big body: %d %s", got.status, got.body)
	}
	// A body that does not come in time ends the connection, with nothing
	// sent on.
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: r.sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	_, _ = io.WriteString(c, "POST "+api+"/containers/create HTTP/1.1\r\nHost: d\r\nContent-Length: 100\r\n\r\n{")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode < 400 {
			t.Fatalf("a body that did not come: %s", resp.Status)
		}
	}
	if f := r.forwarded(); len(f) != 0 {
		t.Fatalf("Docker got %+v", f)
	}
}

// A component has only so many connections open at once, streams included;
// once one ends, another may open.
func TestConnectionsAreLimited(t *testing.T) {
	r := newRig(t, func(m *Manager) { m.maxConns = 2 })
	r.d.add("job", true)
	var streams []io.Closer
	for range 2 {
		c, _, resp := r.raw("POST " + api + "/containers/job/wait HTTP/1.1\r\nHost: d\r\n\r\n") //nolint:bodyclose // the wait ends with its connection
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("wait: %s", resp.Status)
		}
		streams = append(streams, c)
	}
	_, _, resp := r.raw("GET " + api + "/_ping HTTP/1.1\r\nHost: d\r\n\r\n")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("a third connection: %s", resp.Status)
	}
	_ = streams[0].Close()
	deadline := time.Now().Add(20 * time.Second)
	for {
		_, _, resp := r.raw("GET " + api + "/_ping HTTP/1.1\r\nHost: d\r\n\r\n")
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after a stream ended: %s", resp.Status)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.refusals) == 0 || !strings.Contains(r.refusals[0].Reason, "connections") {
		t.Fatalf("refusals: %+v", r.refusals)
	}
}

// What the client sent is cut short in a refusal, and refusals for the same
// reason are reported together, whatever the request had in it.
func TestRefusalsAreShort(t *testing.T) {
	r := newRig(t)
	for i := range 3 {
		image := fmt.Sprintf("postgres%d-%s", i, strings.Repeat("x", 4000))
		got := r.do("POST", api+"/containers/create?"+strings.Repeat("q", 4000), map[string]any{"Image": image})
		if got.status != http.StatusForbidden || len(got.body) > 2*maxReason {
			t.Fatalf("%d %d bytes", got.status, len(got.body))
		}
	}
	r.do("POST", api+"/"+strings.Repeat("p", 4000), nil)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.refusals) != 2 {
		t.Fatalf("%d refusals: %+v", len(r.refusals), r.refusals)
	}
	for _, f := range r.refusals {
		if len(f.Reason) > maxReason || len(f.Request) > maxRequest {
			t.Errorf("%d and %d bytes", len(f.Reason), len(f.Request))
		}
	}
}
