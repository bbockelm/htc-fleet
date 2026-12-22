package dockerproxy

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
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

// A component has only so many connections open at once whose requests
// are read and checked, and only so many, many more, whose requests Docker
// answers, as each job's container that docker start -a waits for has two.
// Once one ends, another may open.
func TestConnectionsAreLimited(t *testing.T) {
	r := newRig(t, func(m *Manager) { m.maxConns, m.maxStreams = 2, 4 })
	r.d.add("job", true)
	r.m.mu.Lock()
	s := r.m.servers["ep"]
	r.m.mu.Unlock()
	// settle waits until the connections of requests answered before have
	// let their places go: a client reads the answer before that.
	settle := func(conns, streams int32) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); s.conns.Load() != conns || s.streams.Load() != streams; {
			if time.Now().After(deadline) {
				t.Fatalf("%d connections and %d streams counted, want %d and %d", s.conns.Load(), s.streams.Load(), conns, streams)
			}
			runtime.Gosched()
		}
	}
	wait := func() (io.Closer, int) {
		c, _, resp := r.raw("POST " + api + "/containers/job/wait HTTP/1.1\r\nHost: d\r\n\r\n") //nolint:bodyclose // the wait ends with its connection
		if resp.StatusCode != http.StatusOK {
			_ = c.Close()
		}
		return c, resp.StatusCode
	}
	// More streams than connections whose requests are read, and a request
	// that is answered at once beside them.
	var streams []io.Closer
	for range 3 {
		c, status := wait()
		if status != http.StatusOK {
			t.Fatalf("wait: %d", status)
		}
		streams = append(streams, c)
	}
	_, _, resp := r.raw("GET " + api + "/_ping HTTP/1.1\r\nHost: d\r\n\r\n")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a ping beside the streams: %s", resp.Status)
	}
	settle(0, 3)
	c, status := wait()
	if status != http.StatusOK {
		t.Fatalf("a fourth wait: %d", status)
	}
	streams = append(streams, c)
	if _, status := wait(); status != http.StatusTooManyRequests {
		t.Fatalf("a fifth wait: %d", status)
	}
	waits := 0
	for _, f := range r.forwarded() {
		if strings.HasSuffix(f.Path, "/wait") {
			waits++
		}
	}
	if waits != 4 {
		t.Fatalf("Docker got %d waits", waits)
	}
	// Connections that send nothing hold the places of those whose requests
	// are read.
	settle(0, 4)
	var idle []*net.UnixConn
	for range 2 {
		c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: r.sock, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		idle = append(idle, c)
	}
	for deadline := time.Now().Add(20 * time.Second); s.conns.Load() < 2; {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections counted", s.conns.Load())
		}
		runtime.Gosched()
	}
	_, _, resp = r.raw("GET " + api + "/_ping HTTP/1.1\r\nHost: d\r\n\r\n")
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("a ping beside the idle connections: %s", resp.Status)
	}
	_ = idle[0].Close()
	_ = streams[0].Close()
	for deadline := time.Now().Add(20 * time.Second); ; {
		c, status := wait()
		if status == http.StatusOK {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after a stream ended: %d", status)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var reasons []string
	for _, f := range r.refusals {
		reasons = append(reasons, f.Reason)
	}
	if all := strings.Join(reasons, "\n"); !strings.Contains(all, "requests open that Docker answers") || !strings.Contains(all, "not yet answered") {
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
