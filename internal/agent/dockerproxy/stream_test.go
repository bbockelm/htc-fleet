package dockerproxy

import (
	"archive/tar"
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// raw sends a request as written, and returns the connection with the head
// of the answer read.
func (r *rig) raw(request string) (*net.UnixConn, *bufio.Reader, *http.Response) {
	r.t.Helper()
	return rawTo(r.t, r.sock, request)
}

func rawTo(t *testing.T, sock, request string) (*net.UnixConn, *bufio.Reader, *http.Response) {
	t.Helper()
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	// A refusal may be answered, and the connection closed, before all of the
	// request is written; the answer can still be read.
	if _, err := io.WriteString(c, request); err != nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, br, resp
}

func readLine(t *testing.T, br *bufio.Reader) string {
	t.Helper()
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("after %q: %v", line, err)
	}
	return strings.TrimSuffix(line, "\n")
}

// echo checks that a hijacked stream goes both ways, and ends when the
// client stops sending.
func echo(t *testing.T, c *net.UnixConn, br *bufio.Reader, prefix string) {
	t.Helper()
	for i := range 3 {
		_, _ = fmt.Fprintf(c, "hello %d\n", i)
		if got, want := readLine(t, br), fmt.Sprintf("%shello %d", prefix, i); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got := readLine(t, br); got != "bye" {
		t.Fatalf("got %q at the end", got)
	}
	if rest, _ := io.ReadAll(br); len(rest) != 0 {
		t.Fatalf("%q after the end", rest)
	}
}

func TestAttachAndExecStreamThrough(t *testing.T) {
	r := newRig(t)
	r.d.add("job", true)
	for _, upgrade := range []bool{true, false} {
		head := "POST " + api + "/containers/job/attach?stream=1&stdin=1&stdout=1 HTTP/1.1\r\nHost: docker\r\n"
		if upgrade {
			head += "Connection: Upgrade\r\nUpgrade: tcp\r\n"
		}
		c, br, resp := r.raw(head + "\r\n")
		defer func(b io.Closer) { _ = b.Close() }(resp.Body)
		want := http.StatusOK
		if upgrade {
			want = http.StatusSwitchingProtocols
		}
		if resp.StatusCode != want {
			t.Fatalf("attach: %s", resp.Status)
		}
		echo(t, c, br, "attached:")
	}
	got := r.do("POST", api+"/containers/job/exec", map[string]any{"Cmd": []string{"sh"}, "AttachStdin": true})
	var e struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal([]byte(got.body), &e); err != nil {
		t.Fatal(err, got)
	}
	body := `{"Detach":false,"Tty":false}`
	c, br, resp := r.raw(fmt.Sprintf("POST %s/exec/%s/start HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n"+
		"Content-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", api, e.ID, len(body), body))
	defer func(b io.Closer) { _ = b.Close() }(resp.Body)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("exec start: %s", resp.Status)
	}
	echo(t, c, br, "exec:")
}

// An answer that comes in pieces, as logs that are followed, comes through
// as each piece comes; and a request that waits can be waited on.
func TestStreamingAnswers(t *testing.T) {
	r := newRig(t)
	r.d.add("job", true)
	_, br, resp := r.raw("GET " + api + "/containers/job/logs?follow=1&stdout=1 HTTP/1.1\r\nHost: docker\r\n\r\n")
	defer func(b io.Closer) { _ = b.Close() }(resp.Body)
	if resp.StatusCode != 200 || len(resp.TransferEncoding) == 0 {
		t.Fatalf("%s %v", resp.Status, resp.TransferEncoding)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil || string(data) != "line 0\nline 1\nline 2\n" {
		t.Fatalf("%q %v", data, err)
	}
	_ = br
	waited := make(chan answer)
	go func() { waited <- r.do("POST", api+"/containers/job/wait?condition=next-exit", nil) }()
	select {
	case a := <-waited:
		t.Fatalf("the wait ended early: %+v", a)
	case <-time.After(200 * time.Millisecond):
	}
	close(r.d.waits)
	if a := <-waited; a.status != 200 || !strings.Contains(a.body, `"StatusCode":7`) {
		t.Fatalf("wait: %+v", a)
	}
	_, _, resp = r.raw("GET " + api + "/events HTTP/1.1\r\nHost: docker\r\n\r\n")
	defer func(b io.Closer) { _ = b.Close() }(resp.Body)
	if line, _ := bufio.NewReader(resp.Body).ReadString('\n'); !strings.Contains(line, "container") {
		t.Fatalf("events: %q", line)
	}
	if q := r.lastForwarded().Query; !strings.Contains(queryValue(q, "filters"), "test.job=true") {
		t.Fatalf("events without the job's label: %s", q)
	}
}

// Every version of the API is passed on as it came, and HTCondor's own
// requests, in HTTP/1.0 with no Host, are answered.
func TestVersionsAndHTCondorsRequests(t *testing.T) {
	r := newRig(t)
	job := r.d.add("HTCJob1_0_slot1_1_PID9", true)
	for _, prefix := range []string{"", "/v1.44", "/v1.45", "/v1.47"} {
		if got := r.do("GET", prefix+"/containers/"+job.Name+"/json", nil); got.status != 200 {
			t.Fatalf("%s: %d %s", prefix, got.status, got.body)
		}
		var last *seenRequest
		for _, s := range r.d.requests() {
			if strings.HasSuffix(s.Path, job.ID+"/json") {
				last = &s
			}
		}
		if last == nil || last.Path != prefix+"/containers/"+job.ID+"/json" {
			t.Fatalf("%s: Docker got %+v", prefix, last)
		}
	}
	for _, req := range []string{
		"GET /containers/" + job.Name + "/stats?stream=0 HTTP/1.0\r\n\r\n",
		"GET /containers/" + job.Name + "/json HTTP/1.0\r\n\r\n",
	} {
		_, _, resp := r.raw(req)
		data, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || !json.Valid(bytes.TrimSpace(data)) {
			t.Fatalf("%q: %s %q", req, resp.Status, data)
		}
	}
	_, _, resp := r.raw("GET /containers/someone-else/stats?stream=0 HTTP/1.0\r\n\r\n")
	defer func(b io.Closer) { _ = b.Close() }(resp.Body)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("stats of another container: %s", resp.Status)
	}
}

func TestInfoAndImages(t *testing.T) {
	r := newRig(t)
	r.d.images = []fakeImage{
		{ID: "sha256:" + strings.Repeat("1", 64), RepoTags: []string{"chtc-job/ubuntu:24.04", "ubuntu:24.04"}},
		{ID: "sha256:" + strings.Repeat("2", 64), RepoTags: []string{"postgres:16"}},
		{ID: "sha256:" + strings.Repeat("3", 64), RepoDigests: []string{r.policy.OwnImage}},
	}
	info := r.do("GET", api+"/info", nil)
	if info.status != 200 || strings.Contains(info.body, "secret") || !strings.Contains(info.body, "CgroupDriver") {
		t.Fatalf("info: %+v", info)
	}
	list := r.do("GET", api+"/images/json", nil)
	if strings.Contains(list.body, "postgres") || strings.Contains(list.body, `"ubuntu:24.04"`) ||
		!strings.Contains(list.body, "chtc-job/ubuntu:24.04") || !strings.Contains(list.body, r.policy.OwnImage) {
		t.Fatalf("images: %s", list.body)
	}
	for ref, status := range map[string]int{
		"chtc-job/ubuntu:24.04":             200,
		strings.Repeat("1", 12):             200,
		"sha256:" + strings.Repeat("2", 64): 404,
		"postgres:16":                       404,
		r.policy.OwnImage:                   200,
		"x%3Fy":                             404,
	} {
		if got := r.do("GET", api+"/images/"+ref+"/json", nil); got.status != status {
			t.Errorf("inspect %s: %d %s", ref, got.status, got.body)
		}
	}
	for src, ok := range map[string]bool{
		strings.Repeat("1", 12): true,  // an ID of a job's image
		strings.Repeat("2", 12): false, // of the owner's
		"postgres:16":           false,
		r.policy.OwnImage:       true,
	} {
		got := r.do("POST", api+"/images/"+src+"/tag?repo=chtc-job/x&tag=1", nil)
		if (got.status == http.StatusCreated) != ok {
			t.Errorf("tag %s: %d %s", src, got.status, got.body)
		}
	}
	nets := r.do("GET", api+"/networks", nil)
	if strings.Contains(nets.body, "owners") || !strings.Contains(nets.body, `"jobs"`) {
		t.Fatalf("networks: %s", nets.body)
	}
}

type entry struct {
	name, link string
	kind       byte
	data       string
}

func archive(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.kind, Mode: 0o644, Size: int64(len(e.data)), Linkname: e.link}
		if e.kind == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			_, _ = io.WriteString(tw, e.data)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func manifest(tags ...string) string {
	data, _ := json.Marshal([]map[string]any{{"Config": "c.json", "RepoTags": tags, "Layers": []string{"l/layer.tar"}}})
	return string(data)
}

func TestImageLoads(t *testing.T) {
	r := newRig(t)
	good := []entry{{name: "c.json", data: "{}"}, {name: "l/", kind: tar.TypeDir}, {name: "l/layer.tar", data: "x"},
		{name: "blobs/sha256/aa", data: "y"}, {name: "l/link.tar", kind: tar.TypeSymlink, link: "../blobs/sha256/aa"}}
	for _, c := range []struct {
		name    string
		entries []entry
		ok      bool
	}{
		{"a job's image", append(good, entry{name: "manifest.json", data: manifest("chtc-job/ubuntu:24.04")}), true},
		{"a job's image of a user", append(good, entry{name: "manifest.json", data: manifest("htcondor.org/alice/x:1")}), true},
		{"the owner's name", append(good, entry{name: "manifest.json", data: manifest("ubuntu:24.04")}), false},
		{"the component's own name", append(good, entry{name: "manifest.json", data: manifest("ghcr.io/x/ep:latest")}), false},
		{"a legacy name", append(good, entry{name: "repositories", data: `{"ubuntu":{"latest":"abc"}}`}), false},
		{"an OCI name", append(good, entry{name: "index.json", data: `{"manifests":[{"annotations":{"io.containerd.image.name":"docker.io/library/ubuntu:latest"}}]}`}), false},
		{"an OCI reference", append(good, entry{name: "index.json", data: `{"manifests":[{"annotations":{"org.opencontainers.image.ref.name":"latest"}}]}`}), false},
		{"the manifest twice", append(good, entry{name: "manifest.json", data: manifest("chtc-job/a:1")}, entry{name: "./manifest.json", data: manifest("ubuntu:1")}), false},
		{"the manifest as a link", append(good, entry{name: "evil.json", data: manifest("ubuntu:1")}, entry{name: "manifest.json", kind: tar.TypeSymlink, link: "evil.json"}), false},
		{"the manifest through a linked directory", append(good, entry{name: "manifest.json", data: manifest("chtc-job/a:1")}, entry{name: "d", kind: tar.TypeSymlink, link: "."}, entry{name: "d/manifest.json", data: manifest("ubuntu:1")}), false},
		{"a link out", append(good, entry{name: "out", kind: tar.TypeSymlink, link: "../../etc/passwd"}), false},
		{"an absolute link", append(good, entry{name: "out", kind: tar.TypeSymlink, link: "/etc/passwd"}), false},
		{"a hard link", append(good, entry{name: "hard", kind: tar.TypeLink, link: "c.json"}), false},
		{"a path up", append(good, entry{name: "../manifest.json", data: manifest("chtc-job/a:1")}), false},
		{"a device", append(good, entry{name: "dev", kind: tar.TypeChar}), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := len(r.d.loaded)
			got := r.do("POST", api+"/images/load?quiet=1", archive(t, c.entries...))
			if c.ok != (got.status == 200) {
				t.Fatalf("%d %s", got.status, got.body)
			}
			r.d.mu.Lock()
			loaded := r.d.loaded[before:]
			r.d.mu.Unlock()
			for _, n := range loaded {
				if !strings.HasPrefix(n, "chtc-job/") && !strings.HasPrefix(n, "htcondor.org/") {
					t.Fatalf("Docker loaded %s", n)
				}
			}
		})
	}
	if got := r.do("POST", api+"/images/load", "\x1f\x8b compressed"); got.status != http.StatusForbidden {
		t.Fatalf("a compressed archive: %d %s", got.status, got.body)
	}
}

func TestRefusalsAreReportedNowAndThen(t *testing.T) {
	r := newRig(t)
	for range 5 {
		r.do("POST", api+"/build", nil)
	}
	r.do("POST", api+"/swarm/init", nil) // the same reason, whatever the path
	r.do("POST", api+"/containers/create", map[string]any{"Image": "postgres"})
	r.mu.Lock()
	got := append([]Refusal(nil), r.refusals...)
	r.mu.Unlock()
	if len(got) != 2 || got[0].Component != "ep" || got[0].Request != "POST "+api+"/build" || !strings.Contains(got[1].Reason, "postgres") {
		t.Fatalf("%+v", got)
	}
	r.m.limiter.mu.Lock()
	for _, e := range r.m.limiter.seen {
		e.last = e.last.Add(-refusalPeriod)
	}
	r.m.limiter.mu.Unlock()
	r.do("POST", api+"/build", nil)
	r.mu.Lock()
	defer r.mu.Unlock()
	if last := r.refusals[len(r.refusals)-1]; len(r.refusals) != 3 || last.Repeats != 5 {
		t.Fatalf("%+v", r.refusals)
	}
}

// A new run of the agent takes over the listener and the streams under way,
// and the client sees nothing of it.
func TestHandOff(t *testing.T) {
	r := newRig(t)
	r.d.add("job", true)
	c, br, resp := r.raw("POST " + api + "/containers/job/attach?stream=1&stdin=1 HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
	defer func(b io.Closer) { _ = b.Close() }(resp.Body)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatal(resp.Status)
	}
	_, _ = io.WriteString(c, "one\n")
	if got := readLine(t, br); got != "attached:one" {
		t.Fatal(got)
	}
	waited := make(chan answer)
	go func() { waited <- r.do("POST", api+"/containers/job/wait", nil) }()
	time.Sleep(100 * time.Millisecond) // the wait has reached Docker
	handed := r.m.HandOff(5 * time.Second)
	if len(handed) != 5 { // the listener, and both ends of two streams
		t.Fatalf("handed %d files", len(handed))
	}
	// The new run of the agent: nothing is served until the engine says so.
	next := New(r.d.socket, filepath.Dir(filepath.Dir(r.sock)), slog.New(slog.DiscardHandler), nil)
	t.Cleanup(next.Close)
	next.Inherit(handed)
	_, _ = io.WriteString(c, "two\n")
	if got := readLine(t, br); got != "attached:two" {
		t.Fatal(got)
	}
	connected := make(chan answer)
	go func() { connected <- r.do("GET", api+"/_ping", nil) }()
	select {
	case a := <-connected:
		t.Fatalf("answered before the engine served the socket: %+v", a)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := next.Serve("ep", r.policy); err != nil {
		t.Fatal(err)
	}
	if a := <-connected; a.status != 200 {
		t.Fatalf("ping: %+v", a)
	}
	close(r.d.waits)
	if a := <-waited; a.status != 200 || !strings.Contains(a.body, "StatusCode") {
		t.Fatalf("wait: %+v", a)
	}
	echo(t, c, br, "attached:")
}

func TestKeepClosesOthers(t *testing.T) {
	r := newRig(t)
	dir, err := r.m.Serve("other", r.policy)
	if err != nil {
		t.Fatal(err)
	}
	r.m.Keep(map[string]bool{"ep": true})
	if r.m.Served("other") || !r.m.Served("ep") {
		t.Fatal("kept the wrong ones")
	}
	if _, err := (&net.Dialer{}).DialContext(t.Context(), "unix", filepath.Join(dir, SocketName)); err == nil {
		t.Fatal("the closed socket answers")
	}
	if got := r.do("GET", api+"/_ping", nil); got.status != 200 {
		t.Fatalf("%+v", got)
	}
}
