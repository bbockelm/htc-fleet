package dockerproxy

import (
	"archive/tar"
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDaemon is a Docker daemon over a unix socket that answers what the
// proxy passes on, and notes each request.
type fakeDaemon struct {
	t      *testing.T
	socket string
	srv    *http.Server

	mu         sync.Mutex
	seen       []seenRequest
	containers map[string]*fakeBox
	images     []fakeImage
	execs      map[string]string // exec ID: container ID
	loaded     []string          // names in archives that were loaded
	waits      chan struct{}     // closed to end every wait
	apiVersion string            // what _ping and version say, and the newest served
	driver     string            // the cgroup driver, as info says
	volumes    map[string]*fakeVolume
}

type fakeVolume struct {
	Name, Driver    string
	Options, Labels map[string]string
}

type seenRequest struct {
	Method, Path, Query string
	Body                []byte
}

type fakeBox struct {
	ID, Name, Image string
	Labels          map[string]string
	HostConfig      map[string]any
	Mounts          []map[string]any
}

type fakeImage struct {
	ID                    string
	RepoTags, RepoDigests []string
	Labels                map[string]string
	Env                   []string
	Volumes               map[string]struct{}
}

// shortDir is a directory whose name leaves room for a socket's.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "dp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func newFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	f := &fakeDaemon{t: t, socket: filepath.Join(shortDir(t), "d.sock"), containers: map[string]*fakeBox{},
		execs: map[string]string{}, waits: make(chan struct{}), apiVersion: fakeMaxAPI, driver: "systemd",
		volumes: map[string]*fakeVolume{}}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", f.socket)
	if err != nil {
		t.Fatal(err)
	}
	f.srv = &http.Server{Handler: http.HandlerFunc(f.serve), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = f.srv.Serve(ln) }()
	t.Cleanup(func() {
		f.mu.Lock()
		select {
		case <-f.waits:
		default:
			close(f.waits)
		}
		f.mu.Unlock()
		_ = f.srv.Close()
	})
	return f
}

func newID() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// add makes a container; job says whether it has the job's label.
func (f *fakeDaemon) add(name string, job bool) *fakeBox {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addLocked(name, job, nil)
}

func (f *fakeDaemon) addLocked(name string, job bool, host map[string]any) *fakeBox {
	b := &fakeBox{ID: newID(), Name: name, Labels: map[string]string{}, HostConfig: host}
	if job {
		b.Labels["test.job"] = "true"
	}
	if b.HostConfig == nil {
		b.HostConfig = map[string]any{"NetworkMode": "jobs"}
	}
	f.containers[b.ID] = b
	return b
}

func (f *fakeDaemon) requests() []seenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seenRequest(nil), f.seen...)
}

// find resolves a reference as Docker does: a full ID, a name, or the start
// of one ID.
func (f *fakeDaemon) find(ref string) (*fakeBox, int) {
	if b := f.containers[ref]; b != nil {
		return b, 0
	}
	for _, b := range f.containers {
		if b.Name == strings.TrimPrefix(ref, "/") {
			return b, 0
		}
	}
	var found *fakeBox
	for id, b := range f.containers {
		if strings.HasPrefix(id, ref) {
			if found != nil {
				return nil, http.StatusBadRequest
			}
			found = b
		}
	}
	if found == nil {
		return nil, http.StatusNotFound
	}
	return found, 0
}

var fakeVersion = regexp.MustCompile(`^/v([0-9]\.[0-9]{2})(/.*)$`)

// fakeMaxAPI is the highest version of the API that the fake serves, as the
// minor number in two digits.
const fakeMaxAPI = "1.47"

func jsonAnswer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func notFoundAnswer(w http.ResponseWriter, what string) {
	jsonAnswer(w, http.StatusNotFound, map[string]string{"message": "No such " + what})
}

func (f *fakeDaemon) serve(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if m := fakeVersion.FindStringSubmatch(p); m != nil {
		p = m[2]
	}
	f.mu.Lock()
	newest := f.apiVersion
	f.mu.Unlock()
	if v := fakeVersion.FindStringSubmatch(r.URL.Path); v != nil && v[1] > newest {
		// As Docker's check of the version: an error, before any hijack.
		f.mu.Lock()
		f.seen = append(f.seen, seenRequest{r.Method, r.URL.Path, r.URL.RawQuery, nil})
		f.mu.Unlock()
		jsonAnswer(w, http.StatusBadRequest, map[string]string{"message": "client version " + v[1] + " is too new"})
		return
	}
	var body []byte
	if r.URL.Path != "/images/load" && !strings.HasSuffix(r.URL.Path, "/images/load") {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	f.mu.Lock()
	f.seen = append(f.seen, seenRequest{r.Method, r.URL.Path, r.URL.RawQuery, body})
	f.mu.Unlock()
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	switch {
	case p == "/_ping":
		w.Header().Set("Api-Version", f.apiVersion)
		_, _ = io.WriteString(w, "OK")
	case p == "/version":
		jsonAnswer(w, 200, map[string]string{"Version": "27.0.0", "ApiVersion": f.apiVersion})
	case p == "/info":
		f.mu.Lock()
		driver := f.driver
		f.mu.Unlock()
		jsonAnswer(w, 200, map[string]any{"CgroupDriver": driver, "HttpProxy": "http://owner:secret@proxy", "Name": "host",
			"Swarm": map[string]any{"ControlAvailable": false}, "ServerVersion": "27.0.0"})
	case p == "/events":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, `{"Type":"container","Action":"start"}`+"\n")
	case p == "/containers/json":
		f.mu.Lock()
		var out []map[string]any
		for _, b := range f.containers {
			if b.Labels["test.job"] == "true" || !strings.Contains(r.URL.Query().Get("filters"), "test.job=true") {
				out = append(out, map[string]any{"Id": b.ID, "Names": []string{"/" + b.Name}, "Labels": b.Labels})
			}
		}
		f.mu.Unlock()
		jsonAnswer(w, 200, out)
	case p == "/containers/prune":
		jsonAnswer(w, 200, map[string]any{"ContainersDeleted": []string{}})
	case p == "/containers/create":
		f.create(w, r, body)
	case parts[0] == "containers" && len(parts) >= 2:
		f.containerAction(w, r, parts[1], parts[2:], body)
	case parts[0] == "exec" && len(parts) == 3:
		f.execAction(w, r, parts[1], parts[2])
	default:
		f.serveObjects(w, r, p, parts)
	}
}

// create makes a container as Docker does, its mounts of volumes included:
// one of a volume that is not there makes it, and one of a path within a
// volume needs API 1.45.
func (f *fakeDaemon) create(w http.ResponseWriter, r *http.Request, body []byte) {
	var cfg struct {
		Image      string
		Labels     map[string]string
		HostConfig map[string]any
	}
	_ = json.Unmarshal(body, &cfg)
	var specs struct {
		Mounts []struct {
			Type, Source, Target string
			ReadOnly             bool
			VolumeOptions        *struct{ Subpath string }
		}
	}
	data, _ := json.Marshal(cfg.HostConfig)
	_ = json.Unmarshal(data, &specs)
	version := "1.24"
	if v := fakeVersion.FindStringSubmatch(r.URL.Path); v != nil {
		version = v[1]
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var mounts []map[string]any
	for _, m := range specs.Mounts {
		if m.Type != "volume" {
			continue
		}
		if m.VolumeOptions != nil && m.VolumeOptions.Subpath != "" && version < "1.45" {
			jsonAnswer(w, http.StatusBadRequest, map[string]string{"message": "VolumeOptions.Subpath needs API v1.45 or newer"})
			return
		}
		if f.volumes[m.Source] == nil {
			f.volumes[m.Source] = &fakeVolume{Name: m.Source, Driver: "local"}
		}
		mounts = append(mounts, map[string]any{"Type": "volume", "Name": m.Source, "Source": "/var/lib/docker/volumes/" + m.Source + "/_data",
			"Destination": m.Target, "Driver": "local", "RW": !m.ReadOnly})
	}
	b := f.addLocked(r.URL.Query().Get("name"), false, cfg.HostConfig)
	b.Labels, b.Image, b.Mounts = cfg.Labels, cfg.Image, mounts
	jsonAnswer(w, http.StatusCreated, map[string]any{"Id": b.ID})
}

// addVolume makes a local volume of a host path, as the agent does.
func (f *fakeDaemon) addVolume(name, root string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.volumes[name] = &fakeVolume{Name: name, Driver: "local", Options: BindVolumeOptions(root)}
}

// serveObjects answers about images, networks and volumes.
func (f *fakeDaemon) serveObjects(w http.ResponseWriter, r *http.Request, p string, parts []string) {
	switch {
	case p == "/volumes/create" && r.Method == http.MethodPost:
		var v struct {
			Name, Driver       string
			DriverOpts, Labels map[string]string
		}
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &v)
		f.mu.Lock()
		if f.volumes[v.Name] == nil { // else Docker answers with the one there
			f.volumes[v.Name] = &fakeVolume{Name: v.Name, Driver: cmpOr(v.Driver, "local"), Options: v.DriverOpts, Labels: v.Labels}
		}
		vol := *f.volumes[v.Name]
		f.mu.Unlock()
		jsonAnswer(w, http.StatusCreated, vol)
	case parts[0] == "volumes" && len(parts) == 2 && r.Method == http.MethodGet:
		f.mu.Lock()
		v := f.volumes[parts[1]]
		var vol fakeVolume
		if v != nil {
			vol = *v
		}
		f.mu.Unlock()
		if v == nil {
			notFoundAnswer(w, "volume: "+parts[1])
			return
		}
		jsonAnswer(w, 200, vol)
	case p == "/images/json":
		f.mu.Lock()
		var out []map[string]any
		for _, img := range f.images {
			out = append(out, map[string]any{"Id": img.ID, "RepoTags": img.RepoTags, "RepoDigests": img.RepoDigests})
		}
		f.mu.Unlock()
		jsonAnswer(w, 200, out)
	case p == "/images/load":
		f.load(w, r)
	case parts[0] == "images" && r.Method == http.MethodGet && strings.HasSuffix(p, "/json"):
		ref := strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")
		if img := f.image(ref); img != nil {
			jsonAnswer(w, 200, map[string]any{"Id": img.ID, "RepoTags": img.RepoTags, "RepoDigests": img.RepoDigests, "Architecture": "amd64",
				"Config": map[string]any{"Labels": img.Labels, "Env": img.Env, "Volumes": img.Volumes}})
			return
		}
		notFoundAnswer(w, "image")
	case parts[0] == "images" && r.Method == http.MethodPost && strings.HasSuffix(p, "/tag"):
		w.WriteHeader(http.StatusCreated)
	case parts[0] == "images" && r.Method == http.MethodDelete:
		jsonAnswer(w, 200, []map[string]string{{"Untagged": strings.TrimPrefix(p, "/images/")}})
	case p == "/networks":
		jsonAnswer(w, 200, []map[string]string{{"Name": "jobs", "Id": "n1"}, {"Name": "owners", "Id": "n2"}, {"Name": "none", "Id": "n3"}})
	case parts[0] == "networks" && len(parts) == 2:
		for _, n := range [][2]string{{"jobs", "n1"}, {"owners", "n2"}, {"none", "n3"}} {
			if parts[1] == n[0] || parts[1] == n[1] {
				on := map[string]any{}
				f.mu.Lock()
				for _, b := range f.containers {
					if b.HostConfig["NetworkMode"] == n[0] {
						on[b.ID] = map[string]string{"Name": b.Name, "IPv4Address": "10.0.0.2/24"}
					}
				}
				f.mu.Unlock()
				jsonAnswer(w, 200, map[string]any{"Name": n[0], "Id": n[1], "Driver": "bridge", "Containers": on})
				return
			}
		}
		notFoundAnswer(w, "network")
	default:
		jsonAnswer(w, http.StatusNotImplemented, map[string]string{"message": "the fake does not do " + p})
	}
}

func (f *fakeDaemon) image(ref string) *fakeImage {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.images {
		img := &f.images[i]
		if img.ID == ref || strings.HasPrefix(strings.TrimPrefix(img.ID, "sha256:"), ref) ||
			slices.Contains(img.RepoTags, ref) || slices.Contains(img.RepoDigests, ref) {
			return img
		}
	}
	return nil
}

func (f *fakeDaemon) containerAction(w http.ResponseWriter, r *http.Request, ref string, rest []string, body []byte) {
	f.mu.Lock()
	b, status := f.find(ref)
	f.mu.Unlock()
	if b == nil {
		if status == http.StatusBadRequest {
			jsonAnswer(w, status, map[string]string{"message": "multiple IDs found with provided prefix"})
			return
		}
		notFoundAnswer(w, "container: "+ref)
		return
	}
	action := ""
	if len(rest) > 0 {
		action = rest[0]
	}
	switch {
	case action == "" && r.Method == http.MethodDelete:
		f.mu.Lock()
		delete(f.containers, b.ID)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case action == "json":
		jsonAnswer(w, 200, map[string]any{"Id": b.ID, "Name": "/" + b.Name, "Image": b.Image, "Config": map[string]any{"Labels": b.Labels},
			"HostConfig": b.HostConfig, "Mounts": b.Mounts, "State": map[string]any{"Running": false, "ExitCode": 0}})
	case action == "attach":
		hijack(w, r, "attached:")
	case action == "logs":
		w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
		w.WriteHeader(200)
		for i := range 3 {
			_, _ = fmt.Fprintf(w, "line %d\n", i)
			w.(http.Flusher).Flush()
		}
	case action == "wait":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-f.waits
		_, _ = io.WriteString(w, `{"StatusCode":7}`)
	case action == "exec":
		id := newID()
		f.mu.Lock()
		f.execs[id] = b.ID
		f.mu.Unlock()
		jsonAnswer(w, http.StatusCreated, map[string]string{"Id": id})
	case action == "stats":
		jsonAnswer(w, 200, map[string]any{"memory_stats": map[string]int{"usage": 1}})
	case action == "archive":
		w.Header().Set("X-Docker-Container-Path-Stat", "e30=")
		w.WriteHeader(200)
	default:
		_ = body
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *fakeDaemon) execAction(w http.ResponseWriter, r *http.Request, id, action string) {
	f.mu.Lock()
	c, ok := f.execs[id]
	f.mu.Unlock()
	if !ok {
		notFoundAnswer(w, "exec instance")
		return
	}
	switch action {
	case "json":
		jsonAnswer(w, 200, map[string]any{"ID": id, "ContainerID": c, "ExitCode": 0})
	case "start":
		// As Docker: a detached command is started with no hijack.
		var start struct{ Detach bool }
		data, _ := io.ReadAll(r.Body)
		if json.Unmarshal(data, &start) == nil && start.Detach {
			w.WriteHeader(http.StatusOK)
			return
		}
		hijack(w, r, "exec:")
	default:
		w.WriteHeader(200)
	}
}

// hijack takes over the connection as Docker does for attach, and echoes
// what comes, each piece after prefix, until the client stops sending.
func hijack(w http.ResponseWriter, r *http.Request, prefix string) {
	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	if r.Header.Get("Upgrade") == "tcp" {
		_, _ = io.WriteString(rw, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
	} else {
		_, _ = io.WriteString(rw, "HTTP/1.1 200 OK\r\nContent-Type: application/vnd.docker.raw-stream\r\n\r\n")
	}
	_ = rw.Flush()
	sc := bufio.NewScanner(rw)
	for sc.Scan() {
		_, _ = io.WriteString(rw, prefix+sc.Text()+"\n")
		_ = rw.Flush()
	}
	_, _ = io.WriteString(rw, "bye\n")
	_ = rw.Flush()
}

func (f *fakeDaemon) load(w http.ResponseWriter, r *http.Request) {
	tr := tar.NewReader(r.Body)
	var names []string
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			jsonAnswer(w, 500, map[string]string{"message": "broken archive"})
			return
		}
		if h.Name == "manifest.json" {
			var m []struct{ RepoTags []string }
			data, _ := io.ReadAll(tr)
			_ = json.Unmarshal(data, &m)
			for _, i := range m {
				names = append(names, i.RepoTags...)
			}
		}
	}
	f.mu.Lock()
	f.loaded = append(f.loaded, names...)
	f.mu.Unlock()
	jsonAnswer(w, 200, map[string]string{"stream": "Loaded image"})
}
