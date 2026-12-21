package dockerproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const api = "/v1.44"

// rig is a proxy in front of a fake daemon.
type rig struct {
	t        *testing.T
	d        *fakeDaemon
	m        *Manager
	sock     string
	execute  string // where jobs' sandboxes are
	cache    string // read-only for jobs
	policy   *Policy
	mu       sync.Mutex
	refusals []Refusal
}

// newRig makes a rig; each of opts changes its manager before the socket is
// served.
func newRig(t *testing.T, opts ...func(*Manager)) *rig {
	t.Helper()
	r := &rig{t: t, d: newFakeDaemon(t)}
	root := shortDir(t)
	r.execute, r.cache = filepath.Join(root, "execute"), filepath.Join(root, "cache")
	for _, d := range []string{filepath.Join(r.execute, "dir_1", "scratch"), r.cache} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r.policy = &Policy{
		Label: "test.job=true", Images: []string{"chtc-job/", "htcondor.org/"},
		OwnImage: "ghcr.io/x/ep@sha256:" + strings.Repeat("a", 64),
		Networks: []string{"none", "jobs"}, DNS: []string{"10.77.0.1"},
		Binds: []Bind{
			{Path: r.execute, Writable: true, Volume: BindVolume("ep", r.execute)},
			{Path: r.cache, Volume: BindVolume("ep", r.cache)},
		},
		Devices: []string{"/dev/fuse"}, GPUs: true, AppArmor: "htc-ep",
		Env: []string{"NVIDIA_DRIVER_CAPABILITIES=compute,utility"}, MinUID: 1900000000,
	}
	sum, err := SeccompHash(`{"defaultAction": "SCMP_ACT_ERRNO"}`)
	if err != nil {
		t.Fatal(err)
	}
	r.policy.Seccomp = sum
	for _, b := range r.policy.Binds {
		r.d.addVolume(b.Volume, b.Path)
	}
	r.policy.JobLabels = []string{r.policy.Label, "other.job=yes"}
	r.policy.Reserved = []string{"ep", "htc-ep", "vpn", "htc-vpn"}
	r.d.images = []fakeImage{
		{ID: "sha256:" + strings.Repeat("1", 64), RepoTags: []string{"chtc-job/ubuntu:24.04"}},
		{ID: "sha256:" + strings.Repeat("2", 64), RepoTags: []string{"htcondor.org/alice/ubuntu:24.04"}},
		{ID: "sha256:" + strings.Repeat("3", 64), RepoDigests: []string{r.policy.OwnImage}},
	}
	r.m = New(r.d.socket, filepath.Join(root, "run"), slog.New(slog.DiscardHandler), func(f Refusal) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.refusals = append(r.refusals, f)
	})
	for _, o := range opts {
		o(r.m)
	}
	t.Cleanup(r.m.Close)
	dir, err := r.m.Serve("ep", r.policy)
	if err != nil {
		t.Fatal(err)
	}
	r.sock = filepath.Join(dir, SocketName)
	return r
}

// change gives the socket a changed copy of the policy.
func (r *rig) change(f func(*Policy)) {
	r.t.Helper()
	p := *r.policy
	f(&p)
	r.policy = &p
	if _, err := r.m.Serve("ep", &p); err != nil {
		r.t.Fatal(err)
	}
}

// client talks HTTP to the proxy.
func (r *rig) client() *http.Client {
	var d net.Dialer
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return d.DialContext(ctx, "unix", r.sock) },
	}, Timeout: 20 * time.Second}
}

type answer struct {
	status int
	body   string
}

func (r *rig) do(method, path string, body any) answer {
	r.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		data, err := json.Marshal(b)
		if err != nil {
			r.t.Fatal(err)
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(r.t.Context(), method, "http://docker"+path, rd)
	if err != nil {
		r.t.Fatal(err)
	}
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.client().Do(req)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, string(data)}
}

// forwarded returns the requests that the proxy passed on, which keep the
// version: its own lookups have none.
func (r *rig) forwarded() []seenRequest {
	var out []seenRequest
	for _, s := range r.d.requests() {
		if strings.HasPrefix(s.Path, "/v1.") {
			out = append(out, s)
		}
	}
	return out
}

func (r *rig) lastForwarded() *seenRequest {
	f := r.forwarded()
	if len(f) == 0 {
		return nil
	}
	return &f[len(f)-1]
}

func TestAllowedRequestsPass(t *testing.T) {
	r := newRig(t)
	job := r.d.add("HTCJob1_0_slot1_1_PID9", true)
	r.d.images = []fakeImage{{ID: "sha256:" + strings.Repeat("b", 64), RepoTags: []string{"chtc-job/ubuntu:24.04", "ubuntu:24.04"}}}
	for _, c := range []struct {
		method, path string
		status       int
		wantPath     string // as Docker got it, if not the same
	}{
		{"GET", api + "/_ping", 200, ""},
		{"HEAD", api + "/_ping", 200, ""},
		{"GET", api + "/version", 200, ""},
		{"GET", api + "/info", 200, ""},
		{"GET", api + "/containers/json?all=1", 200, ""},
		{"POST", api + "/containers/prune", 200, ""},
		{"GET", api + "/containers/" + job.Name + "/json", 200, api + "/containers/" + job.ID + "/json"},
		{"GET", api + "/containers/" + job.Name + "/stats?stream=0", 200, api + "/containers/" + job.ID + "/stats"},
		{"GET", api + "/containers/" + job.Name + "/logs?stdout=1", 200, api + "/containers/" + job.ID + "/logs"},
		{"HEAD", api + "/containers/" + job.Name + "/archive?path=/x", 200, api + "/containers/" + job.ID + "/archive"},
		{"POST", api + "/containers/" + job.Name + "/kill?signal=15", 204, api + "/containers/" + job.ID + "/kill"},
		{"POST", api + "/containers/" + job.Name + "/stop", 204, api + "/containers/" + job.ID + "/stop"},
		{"POST", api + "/containers/" + job.Name + "/pause", 204, api + "/containers/" + job.ID + "/pause"},
		{"POST", api + "/containers/" + job.Name + "/unpause", 204, api + "/containers/" + job.ID + "/unpause"},
		{"POST", api + "/containers/" + job.Name + "/start", 204, api + "/containers/" + job.ID + "/start"},
		{"GET", api + "/images/json", 200, ""},
		{"GET", api + "/images/chtc-job/ubuntu:24.04/json", 200, ""},
		{"POST", api + "/images/chtc-job/ubuntu:24.04/tag?repo=htcondor.org/u/ubuntu&tag=24.04", 201, ""},
		{"DELETE", api + "/images/chtc-job/ubuntu:24.04", 200, ""},
		{"GET", api + "/networks", 200, ""},
		{"GET", api + "/networks/jobs", 200, api + "/networks/n1"},
		{"GET", api + "/events", 200, ""},
		{"DELETE", api + "/containers/" + job.Name + "?force=1&v=1", 204, api + "/containers/" + job.ID},
	} {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			got := r.do(c.method, c.path, nil)
			if got.status != c.status {
				t.Fatalf("status %d, want %d: %s", got.status, c.status, got.body)
			}
			want := cmpOr(c.wantPath, strings.Split(c.path, "?")[0])
			if last := r.lastForwarded(); last == nil || last.Path != want || last.Method != c.method {
				t.Fatalf("Docker got %+v, want %s %s", last, c.method, want)
			}
		})
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func TestDisallowedRequestsAreRefused(t *testing.T) {
	r := newRig(t)
	job := r.d.add("job", true)
	for _, c := range []struct{ method, path string }{
		{"POST", api + "/images/create?fromImage=ubuntu"},
		{"POST", api + "/build"},
		{"POST", api + "/containers/" + job.ID + "/update"},
		{"POST", api + "/containers/" + job.ID + "/rename?name=x"},
		{"POST", api + "/containers/" + job.ID + "/restart"},
		{"PUT", api + "/containers/" + job.ID + "/archive?path=/"},
		{"GET", api + "/containers/" + job.ID + "/export"},
		{"POST", api + "/commit?container=" + job.ID},
		{"POST", api + "/networks/create"},
		{"POST", api + "/networks/jobs/connect"},
		{"DELETE", api + "/networks/jobs"},
		{"POST", api + "/volumes/create"},
		{"GET", api + "/volumes"},
		{"POST", api + "/swarm/init"},
		{"POST", api + "/plugins/pull"},
		{"POST", api + "/session"},
		{"GET", api + "/system/df"},
		{"POST", api + "/auth"},
		{"DELETE", api + "/containers/" + job.ID + "?link=1"},
		{"DELETE", api + "/images/chtc-job/x:1?force=1"},
		{"DELETE", api + "/images/ubuntu:24.04"},
		{"POST", api + "/images/chtc-job/x:1/tag?repo=ubuntu&tag=latest"},
		{"POST", api + "/images/prune"},
		{"GET", api + "/images/chtc-job/x:1/get"},
		{"GET", api + "/containers/" + job.ID + "/attach/ws"},
		{"GET", api + "/exec/whatever/start"},
	} {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			before := len(r.forwarded())
			got := r.do(c.method, c.path, nil)
			if got.status != http.StatusForbidden && got.status != http.StatusNotFound {
				t.Fatalf("status %d: %s", got.status, got.body)
			}
			if after := r.forwarded(); len(after) != before {
				t.Fatalf("Docker got %+v", after[len(after)-1])
			}
		})
	}
}

func TestObjectsThatAreNotJobsAreNotFound(t *testing.T) {
	r := newRig(t)
	for _, c := range []struct{ method, path string }{
		{"GET", api + "/volumes/data"},
		{"GET", api + "/plugins/x/json"},
		{"GET", api + "/networks/owners"},
		{"GET", api + "/networks/n2"},
		{"GET", api + "/images/ubuntu:24.04/json"},
	} {
		if got := r.do(c.method, c.path, nil); got.status != http.StatusNotFound {
			t.Errorf("%s %s: %d %s", c.method, c.path, got.status, got.body)
		}
	}
}

// The identity of a container is checked against Docker, and what goes on
// names the container that was checked, by its full ID.
func TestOnlyJobsContainersCanBeTouched(t *testing.T) {
	r := newRig(t)
	owner := r.d.add("owners-db", false)
	job := r.d.add("HTCJob1_0_slot1_1_PID9", true)
	// A job's container whose name is the start of the owner's ID.
	tricky := r.d.add(owner.ID[:12], true)
	if got := r.do("GET", api+"/containers//"+owner.Name+"/json", nil); got.status != http.StatusForbidden {
		t.Errorf("an empty reference: %d %s", got.status, got.body)
	}
	for _, ref := range []string{owner.ID, owner.Name, owner.ID[:20]} {
		for _, action := range []string{"/json", "/kill", "/start", "/attach", "/exec", ""} {
			method := "POST"
			switch action {
			case "/json":
				method = "GET"
			case "":
				method = "DELETE"
			}
			before := len(r.forwarded())
			got := r.do(method, api+"/containers/"+ref+action, map[string]any{"Cmd": []string{"sh"}})
			if got.status != http.StatusNotFound || !strings.Contains(got.body, "No such container") {
				t.Errorf("%s %s%s: %d %s", method, ref, action, got.status, got.body)
			}
			if len(r.forwarded()) != before {
				t.Errorf("%s %s%s reached Docker", method, ref, action)
			}
		}
	}
	// Docker takes the name before the start of an ID, and the proxy acts
	// on what Docker found.
	if got := r.do("POST", api+"/containers/"+owner.ID[:12]+"/kill", nil); got.status != 204 {
		t.Fatalf("kill: %d %s", got.status, got.body)
	}
	if last := r.lastForwarded(); last.Path != api+"/containers/"+tricky.ID+"/kill" {
		t.Fatalf("Docker got %s", last.Path)
	}
	// The start of an ID that two containers share is not taken as either.
	other := r.d.add("x", true)
	r.d.mu.Lock()
	delete(r.d.containers, other.ID)
	other.ID = job.ID[:6] + other.ID[6:]
	r.d.containers[other.ID] = other
	r.d.mu.Unlock()
	before := len(r.forwarded())
	if got := r.do("POST", api+"/containers/"+job.ID[:6]+"/kill", nil); got.status == 204 || len(r.forwarded()) != before {
		t.Fatalf("an ambiguous ID went on: %d %s", got.status, got.body)
	}
	// Only a job's containers are listed, whatever the filters ask.
	got := r.do("GET", api+`/containers/json?filters={"label":["other=1"],"name":["db"]}`, nil)
	var filters map[string]map[string]bool
	if err := json.Unmarshal([]byte(queryValue(r.lastForwarded().Query, "filters")), &filters); err != nil {
		t.Fatal(err, got)
	}
	if !filters["label"]["test.job=true"] || !filters["label"]["other=1"] || !filters["name"]["db"] {
		t.Fatalf("filters %v", filters)
	}
	if strings.Contains(got.body, owner.ID) {
		t.Fatalf("the owner's container is listed: %s", got.body)
	}
	if got := r.do("GET", api+`/containers/json?filters={"LABEL":{"x":true}}`, nil); got.status != http.StatusForbidden {
		t.Fatalf("a label filter in other case: %d", got.status)
	}
}

func queryValue(raw, key string) string {
	q, _ := url.ParseQuery(raw)
	return q.Get(key)
}

func TestExecOnlyInJobsContainers(t *testing.T) {
	r := newRig(t)
	job := r.d.add("job", true)
	owner := r.d.add("owner", false)
	got := r.do("POST", api+"/containers/job/exec", map[string]any{"Cmd": []string{"id"}, "AttachStdout": true})
	if got.status != http.StatusCreated {
		t.Fatalf("exec create: %d %s", got.status, got.body)
	}
	var e struct {
		ID string `json:"Id"`
	}
	_ = json.Unmarshal([]byte(got.body), &e)
	if got := r.do("GET", api+"/exec/"+e.ID+"/json", nil); got.status != 200 {
		t.Fatalf("exec inspect: %d %s", got.status, got.body)
	}
	for _, body := range []map[string]any{
		{"Cmd": []string{"id"}, "Privileged": true},
		{"Cmd": []string{"id"}, "privileged": true},
		{"Cmd": []string{"id"}, "User": "root"},
		{"Cmd": []string{"id"}, "Env": []string{"NVIDIA_VISIBLE_DEVICES=all"}},
	} {
		if got := r.do("POST", api+"/containers/job/exec", body); got.status != http.StatusForbidden {
			t.Errorf("%v: %d %s", body, got.status, got.body)
		}
	}
	// An exec instance of another container is not there for jobs.
	r.d.mu.Lock()
	r.d.execs["ownersexec"] = owner.ID
	r.d.mu.Unlock()
	for _, p := range []string{"/exec/ownersexec/json", "/exec/ownersexec/start", "/exec/ownersexec/resize"} {
		method := "POST"
		if strings.HasSuffix(p, "json") {
			method = "GET"
		}
		if got := r.do(method, api+p, map[string]any{}); got.status != http.StatusNotFound {
			t.Errorf("%s: %d %s", p, got.status, got.body)
		}
	}
	_ = job
}
