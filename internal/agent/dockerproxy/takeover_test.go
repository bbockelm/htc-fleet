package dockerproxy

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// privileged is a create request that the proxy would refuse.
const privileged = `{"Image":"alpine","HostConfig":{"Privileged":true,"Binds":["/:/host"],"NetworkMode":"host"}}`

// followedByCreate is first with a create request after it on the same
// connection.
func followedByCreate(first string) string {
	return first + fmt.Sprintf("POST "+api+"/containers/create?name=x HTTP/1.1\r\nHost: d\r\nContent-Type: application/json\r\n"+
		"Content-Length: %d\r\n\r\n%s", len(privileged), privileged)
}

// sawPrivileged reports whether Docker got the create of followedByCreate.
func sawPrivileged(r *rig) bool {
	for _, s := range r.d.requests() {
		if strings.HasSuffix(s.Path, "/containers/create") && strings.Contains(string(s.Body), `"Privileged":true`) {
			return true
		}
	}
	return false
}

// answers sends data on a connection of its own, and returns the statuses of
// the answers that come before the proxy closes it.
func answers(t *testing.T, sock, data string) []int {
	t.Helper()
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.WriteString(c, data); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	var codes []int
	for {
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			return codes
		}
		codes = append(codes, resp.StatusCode)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}

// When Docker answers an attach or the start of a command without taking the
// connection over, that answer is the last on the connection: what the client
// sends after the request does not reach Docker.
func TestAnswerWithoutTakeoverIsTheLast(t *testing.T) {
	r := newRig(t)
	r.d.add("job", true)
	// A version that the proxy serves and this Docker does not: Docker
	// answers 400 and keeps the connection.
	attach := "POST /v1.48/containers/job/attach?stream=1&stdin=1 HTTP/1.1\r\nHost: d\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Length: 0\r\n\r\n"
	if got := answers(t, r.sock, followedByCreate(attach)); len(got) != 1 || got[0] != http.StatusBadRequest {
		t.Errorf("attach that Docker refused: %v", got)
	}
	if sawPrivileged(r) {
		t.Fatal("the request after an attach that Docker refused reached Docker")
	}

	got := r.do("POST", api+"/containers/job/exec", map[string]any{"Cmd": []string{"true"}})
	var e struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal([]byte(got.body), &e); err != nil {
		t.Fatal(err, got)
	}
	for _, body := range []string{`{"Detach":true}`, `{"detach":1}`, `{"Detach":false,"detach":true}`} {
		start := fmt.Sprintf("POST %s/exec/%s/start HTTP/1.1\r\nHost: d\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
			api, e.ID, len(body), body)
		if got := answers(t, r.sock, followedByCreate(start)); len(got) != 1 || got[0] != http.StatusForbidden {
			t.Errorf("start %s: %v", body, got)
		}
	}
	if sawPrivileged(r) {
		t.Fatal("the request after a detached start reached Docker")
	}
	for _, s := range r.d.requests() {
		if strings.HasSuffix(s.Path, "/start") && strings.Contains(strings.ToLower(string(s.Body)), "detach") {
			t.Errorf("Docker got the start %s", s.Body)
		}
	}
}

// Only the versions of the API that the proxy knows are passed on; a request
// with none may only read; and the docker command is told of no higher
// version than the proxy's.
func TestVersionsOfTheAPI(t *testing.T) {
	r := newRig(t)
	job := r.d.add("job", true)
	for _, path := range []string{"/v1.24", "/v1.40", "/v1.43", "/v1.53", "/v2.44", "/v1.044x"} {
		if got := r.do("GET", path+"/containers/job/json", nil); got.status == http.StatusOK {
			t.Errorf("%s: %d %s", path, got.status, got.body)
		}
	}
	if got := r.do("POST", "/containers/"+job.ID+"/kill", nil); got.status != http.StatusForbidden {
		t.Errorf("a change with no version: %d %s", got.status, got.body)
	}
	for _, s := range r.d.requests() {
		if strings.HasSuffix(s.Path, "/kill") || strings.Contains(s.Path, "/v1.24") || strings.Contains(s.Path, "/v1.43") || strings.Contains(s.Path, "/v1.53") {
			t.Errorf("Docker got %s %s", s.Method, s.Path)
		}
	}
	r.d.mu.Lock()
	r.d.apiVersion = "1.54"
	r.d.mu.Unlock()
	_, _, resp := r.raw("GET /_ping HTTP/1.1\r\nHost: d\r\n\r\n")
	_ = resp.Body.Close()
	if v := resp.Header.Get("Api-Version"); v != fmt.Sprintf("1.%d", maxAPI) {
		t.Errorf("_ping says %s", v)
	}
	if got := r.do("GET", api+"/version", nil); !strings.Contains(got.body, fmt.Sprintf(`"ApiVersion":"1.%d"`, maxAPI)) {
		t.Errorf("version: %s", got.body)
	}
	r.d.mu.Lock()
	r.d.apiVersion = "1.44"
	r.d.mu.Unlock()
	_, _, resp = r.raw("HEAD /_ping HTTP/1.1\r\nHost: d\r\n\r\n")
	_ = resp.Body.Close()
	if v := resp.Header.Get("Api-Version"); v != "1.44" {
		t.Errorf("_ping says %s", v)
	}
}
