package dockerproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SocketName is the socket's name in the directory that Serve returns.
const SocketName = "docker.sock"

const (
	headerLimit   = time.Minute      // to send the head of a request
	bodyLimit     = time.Minute      // to send a body that is checked
	dialLimit     = 10 * time.Second // to reach Docker
	lookupLimit   = 30 * time.Second // for what the proxy asks Docker itself
	maxHead       = 64 << 10         // of the head of a request
	maxBody       = 1 << 20          // of a request whose body is checked
	maxAnswer     = 64 << 20         // of an answer that is changed
	maxConns      = 64               // on one component's socket, whose requests are not yet passed on
	maxStreams    = 4096             // on one component's socket, whose requests Docker answers
	maxRequest    = 256              // of a request as reports name it
	refusalPeriod = time.Minute      // between log lines for the same refusal
	maxRefusals   = 1024             // reasons of refusals whose reports are spaced out
)

// Refusal is a request that the proxy did not pass on.
type Refusal struct {
	Component string
	Request   string // such as "POST /containers/create"
	Reason    string
	// Repeats counts the refusals for the same reason that were not
	// reported since the last.
	Repeats int
}

// Manager serves the sockets of components. It keeps their listeners, and
// the streams that pass through them, across a restart of the agent: see
// HandOff and Inherit.
type Manager struct {
	upstream string // Docker's socket
	dir      string // RUN/docker: a directory for each component
	log      *slog.Logger
	report   func(Refusal)
	client   *http.Client

	mu        sync.Mutex
	servers   map[string]*Server
	inherited map[string]*net.UnixListener
	splices   map[*splice]bool
	closed    bool
	handlers  sync.WaitGroup
	limiter   limiter
	// maxConns is the most connections open at once on a component's
	// socket whose requests are read and checked, maxStreams the most whose
	// requests went on to Docker, and bodyLimit the time to send a body that
	// is checked.
	maxConns   int32
	maxStreams int32
	bodyLimit  time.Duration

	// What Docker last said of itself, and when. recheck is set once
	// Docker could not be reached, as while it restarts, perhaps as
	// another version.
	factsMu sync.Mutex
	facts   daemonFacts
	factsAt time.Time
	recheck atomic.Bool

	// stored, if set, keeps a listener with the service manager, so that
	// it outlasts a crash of the agent; unstored forgets it.
	stored   func(name string, f *os.File) error
	unstored func(name string)
}

// New returns a manager that puts sockets below dir and forwards to Docker at
// upstream. report is told of refusals, no more than once a minute for
// each reason of each component.
func New(upstream, dir string, log *slog.Logger, report func(Refusal)) *Manager {
	var d net.Dialer
	m := &Manager{}
	*m = Manager{
		upstream: upstream, dir: dir, log: log, report: report,
		client: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				conn, err := d.DialContext(ctx, "unix", upstream)
				if err != nil {
					m.Recheck()
				}
				return conn, err
			},
			MaxIdleConns: 4, IdleConnTimeout: time.Minute,
		}},
		servers: map[string]*Server{}, inherited: map[string]*net.UnixListener{}, splices: map[*splice]bool{},
		limiter: limiter{seen: map[string]*limited{}}, maxConns: maxConns, maxStreams: maxStreams, bodyLimit: bodyLimit,
	}
	return m
}

// Recheck makes the proxy ask Docker again what it is before it next
// needs to know, as after Docker restarted.
func (m *Manager) Recheck() {
	m.recheck.Store(true)
}

// Server is one component's socket.
type Server struct {
	m         *Manager
	component string
	dir       string
	ln        *net.UnixListener
	policy    atomic.Pointer[Policy]
	stop      chan struct{}
	conns     atomic.Int32 // open, whose requests are not yet passed on
	streams   atomic.Int32 // open, whose requests went on to Docker
}

// slot is a connection's place in the counts of its server: among those
// whose requests are read and checked, and then, once its request goes on,
// among those that Docker answers. Those may stream for as long as a job
// runs, as docker start -a does, and are many on a machine with many jobs.
type slot struct {
	mu sync.Mutex
	n  *atomic.Int32 // the count that it is in; nil once the connection is closed
}

// move puts the connection in another count, unless that has most in it.
func (sl *slot) move(to *atomic.Int32, most int32) bool {
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if sl.n == nil {
		return false
	}
	if to.Add(1) > most {
		to.Add(-1)
		return false
	}
	sl.n.Add(-1)
	sl.n = to
	return true
}

// release takes the connection out of its count, once it is closed.
func (sl *slot) release() {
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if sl.n != nil {
		sl.n.Add(-1)
		sl.n = nil
	}
}

// Dir is the directory of a component's socket.
func (m *Manager) Dir(component string) string { return filepath.Join(m.dir, component) }

// Served reports whether the component's socket is open.
func (m *Manager) Served(component string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.servers[component] != nil
}

// Serve opens the component's socket, or keeps the one open, with the policy
// p from now on. It returns the directory that holds the socket, for the
// component's container to mount.
func (m *Manager) Serve(component string, p *Policy) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return "", errors.New("the Docker sockets of components are closed")
	}
	if s := m.servers[component]; s != nil {
		s.policy.Store(p)
		return s.dir, nil
	}
	dir := m.Dir(component)
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	ln := m.inherited[component]
	delete(m.inherited, component)
	if ln == nil {
		var err error
		if ln, err = m.listen(component, dir); err != nil {
			return "", err
		}
		m.store(component, ln)
	}
	s := &Server{m: m, component: component, dir: dir, ln: ln, stop: make(chan struct{})}
	s.policy.Store(p)
	m.servers[component] = s
	go s.accept()
	return dir, nil
}

// listenUnix is net.ListenUnix, or what a test puts in its place.
var listenUnix = net.ListenUnix

// listen makes the component's socket in dir. The component can change what
// is in dir, so the socket is made and its mode set in the agent's own
// directory, and then renamed into dir: a rename replaces whatever has the
// name, and follows no link.
func (m *Manager) listen(component, dir string) (*net.UnixListener, error) {
	staged := filepath.Join(m.dir, "."+component+".sock")
	if err := os.Remove(staged); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := listenUnix("unix", &net.UnixAddr{Name: staged, Net: "unix"})
	if err != nil {
		return nil, err
	}
	ln.SetUnlinkOnClose(false) // the socket is not where it was made
	// Who may connect is up to the directory, which the component may give
	// to a group of its own.
	err = os.Chmod(staged, 0o666) //nolint:gosec // see above
	if err == nil {
		sock := filepath.Join(dir, SocketName)
		if err = os.Remove(sock); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		if err == nil {
			err = os.Rename(staged, sock)
		}
	}
	if err != nil {
		_ = ln.Close()
		_ = os.Remove(staged)
		return nil, err
	}
	return ln, nil
}

// store keeps a copy of a new listener with the service manager.
func (m *Manager) store(component string, ln *net.UnixListener) {
	if m.stored == nil {
		return
	}
	f, err := ln.File()
	if err != nil {
		m.log.Warn("could not keep a socket with the service manager", "component", component, "error", err)
		return
	}
	defer func() { _ = f.Close() }()
	if err := m.stored(listenerName(component), f); err != nil {
		m.log.Warn("could not keep a socket with the service manager", "component", component, "error", err)
	}
}

// Keep closes the sockets of all components but those named. Streams that
// pass through them go on.
func (m *Manager) Keep(components map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, s := range m.servers {
		if !components[name] {
			s.close(true)
			delete(m.servers, name)
		}
	}
	for name, ln := range m.inherited {
		if !components[name] {
			ln.SetUnlinkOnClose(false) // the directory goes, with the socket
			_ = ln.Close()
			if m.unstored != nil {
				m.unstored(listenerName(name))
			}
			_ = os.RemoveAll(m.Dir(name))
			delete(m.inherited, name)
		}
	}
}

// close stops the server. With remove set, the socket goes as well.
func (s *Server) close(remove bool) {
	close(s.stop)
	s.ln.SetUnlinkOnClose(false) // the directory goes, with the socket
	_ = s.ln.Close()
	if remove {
		if s.m.unstored != nil {
			s.m.unstored(listenerName(s.component))
		}
		_ = os.RemoveAll(s.dir)
	}
}

// Close closes every socket and stream.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	for name, s := range m.servers {
		s.close(true)
		delete(m.servers, name)
	}
	for name, ln := range m.inherited {
		_ = ln.Close()
		delete(m.inherited, name)
	}
	splices := slices.Collect(func(yield func(*splice) bool) {
		for sp := range m.splices {
			if !yield(sp) {
				return
			}
		}
	})
	m.mu.Unlock()
	for _, sp := range splices {
		sp.closeAll()
	}
}

func (s *Server) accept() {
	var delay time.Duration
	for {
		c, err := s.ln.AcceptUnix()
		if err != nil {
			select {
			case <-s.stop:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			delay = min(max(2*delay, 10*time.Millisecond), time.Second)
			time.Sleep(delay)
			continue
		}
		delay = 0
		if s.conns.Add(1) > s.m.maxConns {
			s.conns.Add(-1)
			s.tooMany(c, refusalOf("the component has %d connections open whose requests are not yet answered", s.m.maxConns), "")
			_ = c.Close()
			continue
		}
		sl := &slot{n: &s.conns}
		s.m.handlers.Add(1)
		go func() {
			defer s.m.handlers.Done()
			s.handle(c, sl)
		}()
	}
}

// tooMany answers a connection beyond the most that the socket keeps open.
func (s *Server) tooMany(c *net.UnixConn, r *refusal, request string) {
	s.m.refuse(Refusal{Component: s.component, Request: request, Reason: r.why}, r.code)
	_ = c.SetWriteDeadline(time.Now().Add(time.Second))
	writeError(c, http.StatusTooManyRequests, "htc-zygote: "+r.why)
}

// versionRE is the API version that may start a path.
var versionRE = regexp.MustCompile(`^(/v[0-9]{1,3}\.[0-9]{1,3})(/.*)$`)

// errHeadTooBig is the head of a request that is longer than maxHead.
var errHeadTooBig = errors.New("the head of the request is too big")

// headReader lets through no more than left bytes, for the head of a
// request.
type headReader struct {
	r    io.Reader
	left int
}

func (h *headReader) Read(p []byte) (int, error) {
	if h.left <= 0 {
		return 0, errHeadTooBig
	}
	if len(p) > h.left {
		p = p[:h.left]
	}
	n, err := h.r.Read(p)
	h.left -= n
	return n, err
}

// handle answers the one request of a connection. Its slot is released once
// the connection is closed.
func (s *Server) handle(c *net.UnixConn, sl *slot) {
	spliced := false
	defer func() {
		if !spliced {
			_ = c.Close()
			sl.release()
		}
	}()
	hr := &headReader{r: c, left: maxHead}
	br := bufio.NewReader(hr)
	_ = c.SetReadDeadline(time.Now().Add(headerLimit))
	req, err := http.ReadRequest(br)
	if err != nil {
		if hr.left <= 0 {
			writeError(c, http.StatusRequestHeaderFieldsTooLarge, "htc-zygote: "+errHeadTooBig.Error())
		}
		return
	}
	hr.left = math.MaxInt
	// A body that is checked is read before the request goes on, in time; an
	// image's archive is passed on as it comes.
	_ = c.SetReadDeadline(time.Now().Add(s.m.bodyLimit))
	p := s.policy.Load()
	ctx, cancel := context.WithTimeout(context.Background(), lookupLimit)
	f, err := s.route(ctx, req, p)
	cancel()
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		s.answerRefusal(c, req, err)
		return
	}
	if !sl.move(&s.streams, s.m.maxStreams) {
		s.tooMany(c, refusalOf("the component has %d requests open that Docker answers", s.m.maxStreams), clip(req.Method+" "+req.URL.Path, maxRequest))
		return
	}
	spliced = s.forward(c, br, req, f, sl.release)
}

// refused reports a refusal of req.
func (s *Server) refused(req *http.Request, r *refusal) {
	s.m.refuse(Refusal{Component: s.component, Request: clip(req.Method+" "+req.URL.Path, maxRequest), Reason: r.why}, r.code)
}

// answerRefusal tells the client why its request did not go on.
func (s *Server) answerRefusal(c net.Conn, req *http.Request, err error) {
	var nf *notFound
	switch {
	case errors.As(err, &nf):
		writeError(c, http.StatusNotFound, nf.Error())
	default:
		r, ok := isRefusal(err)
		if !ok {
			writeError(c, http.StatusBadGateway, "htc-zygote: "+clip(err.Error(), maxReason))
			return
		}
		s.refused(req, r)
		writeError(c, http.StatusForbidden, "htc-zygote: "+r.why)
	}
}

// notFound is an object that a job may not see, as Docker says of one that
// does not exist.
type notFound struct{ what, ref string }

func (n *notFound) Error() string { return fmt.Sprintf("No such %s: %s", n.what, n.ref) }

func writeError(w io.Writer, status int, msg string) {
	body, _ := json.Marshal(map[string]string{"message": msg})
	_, _ = fmt.Fprintf(w, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		status, http.StatusText(status), len(body), body)
}

// mode is how an answer goes back.
type mode int

const (
	plain    mode = iota // as Docker sends it
	takeover             // as a stream both ways, if Docker takes the connection over
	filtered             // its JSON changed by filter
)

// forwarding is a request as it goes on to Docker.
type forwarding struct {
	// version is the version of the API that Docker is asked with, if not
	// the request's.
	version string
	path    string // without the version
	query   url.Values
	body    io.Reader // nil to send none
	mode    mode
	filter  func([]byte) ([]byte, error)
	// header changes the head of Docker's answer, if set.
	header func(http.Header)
}

// route decides what becomes of a request.
func (s *Server) route(ctx context.Context, req *http.Request, p *Policy) (*forwarding, error) {
	if p == nil {
		return nil, refuse("this socket has no policy yet")
	}
	version, rest := splitVersion(req.URL.Path)
	if err := checkVersion(version, req.Method); err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimPrefix(rest, "/"), "/")
	q := req.URL.Query()
	f := &forwarding{path: rest, query: q}
	m := req.Method
	switch {
	case parts[0] == "_ping" && len(parts) == 1 && (m == http.MethodGet || m == http.MethodHead):
		f.header = capPing
		return f, nil
	case rest == "/version" && m == http.MethodGet:
		f.mode, f.filter = filtered, capVersion
		return f, nil
	case rest == "/info" && m == http.MethodGet:
		f.mode, f.filter = filtered, redactInfo
		return f, nil
	case rest == "/events" && m == http.MethodGet:
		return f, p.forceLabel(q)
	case parts[0] == "containers":
		return s.routeContainers(ctx, req, p, parts[1:], f)
	case parts[0] == "exec" && len(parts) == 3:
		return s.routeExec(ctx, req, p, parts[1], parts[2], f)
	case parts[0] == "images":
		return s.routeImages(ctx, req, p, rest, f)
	case parts[0] == "networks" && len(parts) == 1 && m == http.MethodGet:
		f.mode, f.filter = filtered, p.filterNetworks
		return f, nil
	case parts[0] == "networks" && len(parts) == 2 && m == http.MethodGet:
		id, err := s.jobNetwork(ctx, p, parts[1])
		f.path = "/networks/" + id
		f.mode, f.filter = filtered, func(data []byte) ([]byte, error) { return s.filterNetwork(p, data) }
		return f, err
	case parts[0] == "volumes" && len(parts) == 2 && m == http.MethodGet:
		return nil, &notFound{"volume", parts[1]}
	case parts[0] == "plugins" && len(parts) == 3 && parts[2] == "json" && m == http.MethodGet:
		return nil, &notFound{"plugin", parts[1]}
	}
	return nil, refuse("jobs have no use for %s %s", m, rest)
}

func splitVersion(p string) (string, string) {
	if m := versionRE.FindStringSubmatch(p); m != nil {
		return m[1], m[2]
	}
	return "", p
}

// The versions of Docker's API that the proxy passes on: 1.44 (Docker 25)
// to 1.52 (Docker 29). Below 1.44, Docker mounts read-only binds with what is
// mounted below them writable; below 1.41, it gives a container the
// machine's cgroup namespace on cgroup v1 unless it asks for its own. The
// docker command asks _ping for the version, which the proxy answers with no
// more than the highest here.
const (
	minAPI = 44
	maxAPI = 52
)

// checkVersion refuses an API version that the proxy does not pass on. A
// request with none gets Docker's own, whatever that is, so it may only
// read: HTCondor asks for the stats of a container so.
func checkVersion(version, method string) error {
	if version == "" {
		if method != http.MethodGet && method != http.MethodHead {
			return refuse("a request that changes something must name the version of the API")
		}
		return nil
	}
	minor, ok := apiMinor(strings.TrimPrefix(version, "/v"))
	if !ok || minor < minAPI || minor > maxAPI {
		return refuse("version %s of the API is not served here: 1.%d to 1.%d are", strings.TrimPrefix(version, "/v"), minAPI, maxAPI)
	}
	return nil
}

// apiMinor is the minor number of an API version 1.N, as Docker compares
// versions: as numbers.
func apiMinor(v string) (int, bool) {
	major, minor, ok := strings.Cut(v, ".")
	a, err1 := atoiStrict(major)
	b, err2 := atoiStrict(minor)
	return b, ok && err1 == nil && err2 == nil && a == 1
}

// capPing gives the docker command no higher version of the API than the
// proxy serves, so that it uses one that is.
func capPing(h http.Header) {
	if minor, ok := apiMinor(h.Get("Api-Version")); ok && minor > maxAPI {
		h.Set("Api-Version", fmt.Sprintf("1.%d", maxAPI))
	}
}

// capVersion does for Docker's version what capPing does for _ping.
func capVersion(data []byte) ([]byte, error) {
	var v map[string]json.RawMessage
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	var api string
	if json.Unmarshal(v["ApiVersion"], &api) == nil {
		if minor, ok := apiMinor(api); ok && minor > maxAPI {
			v["ApiVersion"], _ = json.Marshal(fmt.Sprintf("1.%d", maxAPI))
		}
	}
	return json.Marshal(v)
}

func (s *Server) routeContainers(ctx context.Context, req *http.Request, p *Policy, parts []string, f *forwarding) (*forwarding, error) {
	m, q := req.Method, f.query
	switch {
	case len(parts) == 1 && parts[0] == "json" && m == http.MethodGet:
		return f, p.forceLabel(q)
	case len(parts) == 1 && parts[0] == "prune" && m == http.MethodPost:
		return f, p.forceLabel(q)
	case len(parts) == 1 && parts[0] == "create" && m == http.MethodPost:
		return s.routeCreate(ctx, req, p, f)
	case len(parts) == 0 || parts[0] == "":
		return nil, refuse("jobs have no use for %s /containers", m)
	}
	c, err := s.jobContainer(ctx, p, parts[0])
	if err != nil {
		return nil, err
	}
	f.path = "/containers/" + c.ID
	if len(parts) == 1 {
		if m != http.MethodDelete || q.Get("link") != "" {
			return nil, refuse("jobs have no use for %s /containers/%s", m, parts[0])
		}
		return f, nil
	}
	if len(parts) != 2 {
		return nil, refuse("jobs have no use for %s %s", m, req.URL.Path)
	}
	return s.routeContainer(ctx, req, p, c, parts[0], parts[1], f)
}

// routeCreate decides what becomes of a request to make a container.
func (s *Server) routeCreate(ctx context.Context, req *http.Request, p *Policy, f *forwarding) (*forwarding, error) {
	name := f.query.Get("name")
	if err := p.containerName(name); err != nil {
		return nil, err
	}
	// The container's image is the one that is checked, whatever its
	// platform.
	if f.query.Get("platform") != "" {
		return nil, refuse("a job's container may not ask for a platform")
	}
	f.query = url.Values{}
	if name != "" {
		f.query.Set("name", name)
	}
	facts, err := s.m.daemon(ctx)
	if err != nil {
		return nil, err
	}
	how := &creating{
		image:    func(ref string) (*imageInfo, error) { return s.inspectImage(ctx, ref) },
		volume:   func(b Bind) error { return s.bindVolume(ctx, b) },
		systemd:  facts.systemd,
		subpaths: facts.api >= subpathAPI,
	}
	if _, err := withBody(req, f, func(body []byte) ([]byte, error) { return p.create(body, how) }); err != nil {
		return nil, err
	}
	// Docker takes a path within a volume only with a version of the API
	// that has them. What the create does is the same in the versions
	// between.
	version, _ := splitVersion(req.URL.Path)
	if minor, _ := apiMinor(strings.TrimPrefix(version, "/v")); how.subpath && minor < subpathAPI {
		f.version = fmt.Sprintf("/v1.%d", subpathAPI)
	}
	return f, nil
}

// bindVolume checks that the volume of a bind is a local volume of the
// bind's path, as the agent made it.
func (s *Server) bindVolume(ctx context.Context, b Bind) error {
	var v struct {
		Name    string
		Driver  string
		Options map[string]string
	}
	status, err := s.lookup(ctx, "/volumes/"+url.PathEscape(b.Volume), &v)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound || v.Name != b.Volume {
		return refuse("a job may not mount what is below %s yet: the machine has not made its volume", b.Path)
	}
	if v.Driver != "local" || !maps.Equal(v.Options, BindVolumeOptions(b.Path)) {
		return refuse("a job may not mount what is below %s: its volume is not as the machine made it", b.Path)
	}
	return nil
}

// routeContainer decides what becomes of a request about a job's container,
// which the client called ref.
func (s *Server) routeContainer(ctx context.Context, req *http.Request, p *Policy, c *container, ref, action string, f *forwarding) (*forwarding, error) {
	m := req.Method
	f.path += "/" + action
	switch {
	case m == http.MethodGet && slices.Contains([]string{"json", "logs", "stats"}, action):
		return f, nil
	case (m == http.MethodGet || m == http.MethodHead) && action == "archive":
		return f, nil
	case m == http.MethodPost && slices.Contains([]string{"stop", "kill", "wait", "pause", "unpause", "resize"}, action):
		return f, nil
	case m == http.MethodPost && action == "start":
		// Docker before 26 drops the paths within volumes of the containers
		// it loads, as after it was downgraded, and mounts all of each.
		facts, err := s.m.daemon(ctx)
		if err != nil {
			return nil, err
		}
		if facts.api < subpathAPI {
			return nil, refuse("a job's container may start only with Docker 26 or later")
		}
		image := func() (*imageInfo, error) { return s.inspectImage(ctx, c.Image) }
		if err := p.startable(c, image, func(b Bind) error { return s.bindVolume(ctx, b) }); err != nil {
			return nil, err
		}
		return f, nil
	case m == http.MethodPost && action == "attach":
		f.mode = takeover
		return f, nil
	case m == http.MethodPost && action == "exec":
		return withBody(req, f, p.exec)
	}
	return nil, refuse("jobs have no use for %s /containers/%s/%s", m, ref, action)
}

// withBody passes on the request's body as check changes it.
func withBody(req *http.Request, f *forwarding, check func([]byte) ([]byte, error)) (*forwarding, error) {
	body, err := readBody(req)
	if err != nil {
		return nil, err
	}
	out, err := check(body)
	if err != nil {
		return nil, err
	}
	f.body = strings.NewReader(string(out))
	return f, nil
}

func (s *Server) routeExec(ctx context.Context, req *http.Request, p *Policy, id, action string, f *forwarding) (*forwarding, error) {
	m := req.Method
	allowed := (m == http.MethodPost && (action == "start" || action == "resize")) || (m == http.MethodGet && action == "json")
	if !allowed {
		return nil, refuse("jobs have no use for %s /exec/%s/%s", m, id, action)
	}
	var e struct {
		ID          string
		ContainerID string
	}
	if status, err := s.lookup(ctx, "/exec/"+url.PathEscape(id)+"/json", &e); err != nil {
		return nil, err
	} else if status == http.StatusNotFound || e.ID == "" {
		return nil, &notFound{"exec instance", id}
	}
	if _, err := s.jobContainer(ctx, p, e.ContainerID); err != nil {
		return nil, &notFound{"exec instance", id}
	}
	f.path = "/exec/" + e.ID + "/" + action
	if action == "start" {
		if _, err := withBody(req, f, execStart); err != nil {
			return nil, err
		}
		f.mode = takeover
	}
	return f, nil
}

func (s *Server) routeImages(ctx context.Context, req *http.Request, p *Policy, rest string, f *forwarding) (*forwarding, error) {
	m, q := req.Method, f.query
	name := strings.TrimPrefix(rest, "/images/")
	switch {
	case rest == "/images/json" && m == http.MethodGet:
		f.mode, f.filter = filtered, p.filterImages
		return f, nil
	case rest == "/images/load" && m == http.MethodPost:
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(p.load(pw, req.Body)) }()
		f.body = pr
		return f, nil
	case m == http.MethodGet && strings.HasSuffix(name, "/json"):
		ref := strings.TrimSuffix(name, "/json")
		if !validRef(ref) {
			return nil, &notFound{"image", ref}
		}
		f.path = "/images/" + ref + "/json"
		f.mode, f.filter = filtered, func(b []byte) ([]byte, error) { return p.filterImage(ref, b) }
		return f, nil
	case m == http.MethodPost && strings.HasSuffix(name, "/tag"):
		ref := strings.TrimSuffix(name, "/tag")
		if !validRef(ref) {
			return nil, &notFound{"image", ref}
		}
		if err := s.jobImage(ctx, p, ref); err != nil {
			return nil, err
		}
		dst := q.Get("repo")
		if t := q.Get("tag"); t != "" {
			dst += ":" + t
		}
		if !p.jobImage(dst) {
			return nil, refuse("a job's image may not be named %q", dst)
		}
		f.path = "/images/" + ref + "/tag"
		return f, nil
	case m == http.MethodDelete && name != "" && !strings.Contains(name, "/json"):
		if !p.jobImage(name) {
			return nil, refuse("a job may not remove image %q", name)
		}
		if v := q.Get("force"); v != "" && v != "0" && v != "false" {
			return nil, refuse("a job may not force the removal of an image")
		}
		f.path = "/images/" + name
		return f, nil
	}
	return nil, refuse("jobs have no use for %s %s", m, rest)
}

// idRE is an image's ID, or the start of one.
var idRE = regexp.MustCompile(`^(sha256:)?[0-9a-f]{1,64}$`)

// validRef reports whether ref is an image's name or ID, with nothing that
// could mean more in a URL.
func validRef(ref string) bool { return imageRE.MatchString(ref) || idRE.MatchString(ref) }

func readBody(req *http.Request) ([]byte, error) {
	if req.Body == nil {
		return []byte("{}"), nil
	}
	data, err := io.ReadAll(io.LimitReader(req.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBody {
		return nil, refuse("the request is too big")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return []byte("{}"), nil // as Docker takes no body
	}
	return data, nil
}

// container is what the proxy needs to know of a container.
type container struct {
	ID     string `json:"Id"`
	Image  string // its ID
	Config struct {
		Labels map[string]string
	}
	HostConfig struct {
		Privileged  bool
		PidMode     string
		IpcMode     string
		UTSMode     string
		UsernsMode  string
		NetworkMode string
		CapAdd      []string
		Devices     []struct{ PathOnHost string }
		Binds       []string
		Mounts      []mountSpec
	}
	Mounts []struct {
		Type        string
		Name        string
		Source      string
		Destination string
		Driver      string
		RW          bool
	}
}

// mountSpec is a mount as the container was made with it.
type mountSpec struct {
	Type          string
	Source        string
	Target        string
	ReadOnly      bool
	BindOptions   json.RawMessage
	TmpfsOptions  json.RawMessage
	VolumeOptions *struct {
		NoCopy       bool
		Subpath      string
		Labels       map[string]string
		DriverConfig json.RawMessage
	}
}

// anonymousRE is the name that Docker gives a volume of its own making.
var anonymousRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// jobContainer finds the container that ref names, which must be a job's.
// Docker takes a full ID, a name or the start of an ID; what is done next
// names the container by the ID found here.
func (s *Server) jobContainer(ctx context.Context, p *Policy, ref string) (*container, error) {
	var c container
	status, err := s.lookup(ctx, "/containers/"+url.PathEscape(ref)+"/json", &c)
	if err != nil {
		return nil, err
	}
	key, value := p.labelKV()
	if status == http.StatusNotFound || c.ID == "" || c.Config.Labels[key] != value {
		return nil, &notFound{"container", ref}
	}
	return &c, nil
}

// startable checks again, before it starts, what a job's container was made
// with. image inspects the container's image, and volume checks the volume
// of a bind.
func (p *Policy) startable(c *container, image func() (*imageInfo, error), volume func(Bind) error) error {
	h := c.HostConfig
	switch {
	case h.Privileged:
		return refuse("the container is privileged")
	case h.PidMode != "" || h.UTSMode != "" || h.UsernsMode != "" || !slices.Contains([]string{"", "private", "none"}, h.IpcMode):
		return refuse("the container shares the machine's namespaces")
	case !slices.Contains(p.Networks, h.NetworkMode):
		return refuse("the container is on network %s", h.NetworkMode)
	}
	for _, name := range h.CapAdd {
		if !p.capAllowed(name) {
			return refuse("the container has capability %s", name)
		}
	}
	for _, d := range h.Devices {
		if !slices.Contains(p.Devices, d.PathOnHost) {
			return refuse("the container has device %s", d.PathOnHost)
		}
	}
	if err := p.mountSpecs(h.Binds, h.Mounts, volume); err != nil {
		return err
	}
	var img *imageInfo
	for _, mt := range c.Mounts {
		if mt.Type != "volume" {
			return refuse("the container has a mount of type %s", mt.Type)
		}
		if i := slices.IndexFunc(p.Binds, func(b Bind) bool { return b.Volume != "" && b.Volume == mt.Name }); i >= 0 {
			// Its spec, checked above, is at the same place.
			spec := slices.IndexFunc(h.Mounts, func(s mountSpec) bool { return s.Source == mt.Name && s.Target == mt.Destination })
			if mt.Driver != "local" || spec < 0 || (mt.RW && !p.Binds[i].Writable) {
				return refuse("the container mounts the volume of %s otherwise than it may", p.Binds[i].Path)
			}
			continue
		}
		// Docker makes a volume of its own for each VOLUME of the image,
		// which only this container has.
		if img == nil {
			var err error
			if img, err = image(); err != nil {
				return err
			}
		}
		if _, ok := img.Config.Volumes[mt.Destination]; !ok || mt.Driver != "local" || !anonymousRE.MatchString(mt.Name) {
			return refuse("the container mounts volume %s", mt.Name)
		}
	}
	return nil
}

// mountSpecs checks the mounts that a job's container was made with: only
// those that create gives Docker, mounts of the volumes of binds.
func (p *Policy) mountSpecs(binds []string, specs []mountSpec, volume func(Bind) error) error {
	if len(binds) > 0 {
		return refuse("the container has binds")
	}
	for _, s := range specs {
		i := slices.IndexFunc(p.Binds, func(b Bind) bool { return b.Volume != "" && b.Volume == s.Source })
		switch {
		case s.Type != "volume" || i < 0:
			return refuse("the container has a mount of %s %s", s.Type, s.Source)
		case len(s.BindOptions) > 0 && string(s.BindOptions) != "null", len(s.TmpfsOptions) > 0 && string(s.TmpfsOptions) != "null":
			return refuse("the container has options of another type for the mount of %s", s.Source)
		case !s.ReadOnly && !p.Binds[i].Writable:
			return refuse("the container may mount %s only read-only", p.Binds[i].Path)
		case !cleanPath(s.Target):
			return refuse("the container mounts %s at %q", p.Binds[i].Path, s.Target)
		}
		if o := s.VolumeOptions; o != nil {
			if !o.NoCopy || len(o.Labels) > 0 || len(o.DriverConfig) > 0 && string(o.DriverConfig) != "null" {
				return refuse("the container mounts the volume of %s with options it may not have", p.Binds[i].Path)
			}
			if o.Subpath != "" && !validSubpath(o.Subpath) {
				return refuse("the container mounts %q below %s", o.Subpath, p.Binds[i].Path)
			}
		} else {
			return refuse("the container mounts the volume of %s with options it may not have", p.Binds[i].Path)
		}
		if err := volume(p.Binds[i]); err != nil {
			return err
		}
	}
	return nil
}

// inspectImage looks at an image that a job's container is to have, or has.
func (s *Server) inspectImage(ctx context.Context, ref string) (*imageInfo, error) {
	var img imageInfo
	if !validRef(ref) {
		return nil, &notFound{"image", ref}
	}
	status, err := s.lookup(ctx, "/images/"+ref+"/json", &img)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound || !idRE.MatchString(img.ID) {
		return nil, &notFound{"image", ref}
	}
	return &img, nil
}

// jobNetwork finds the network that ref names, which must be a job's.
func (s *Server) jobNetwork(ctx context.Context, p *Policy, ref string) (string, error) {
	var n struct {
		ID   string `json:"Id"`
		Name string
	}
	status, err := s.lookup(ctx, "/networks/"+url.PathEscape(ref), &n)
	if err != nil {
		return "", err
	}
	if status == http.StatusNotFound || n.ID == "" || !slices.Contains(p.Networks, n.Name) {
		return "", &notFound{"network", ref}
	}
	return n.ID, nil
}

// jobImage checks that ref names a job's image, or the component's own.
func (s *Server) jobImage(ctx context.Context, p *Policy, ref string) error {
	if p.image(ref) {
		return nil
	}
	var img struct{ RepoTags, RepoDigests []string }
	status, err := s.lookup(ctx, "/images/"+ref+"/json", &img)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound || !slices.ContainsFunc(slices.Concat(img.RepoTags, img.RepoDigests), p.image) {
		return &notFound{"image", ref}
	}
	return nil
}

// lookup asks Docker for path, and decodes the answer into out. It returns
// the status, and an error only if Docker could not answer.
func (s *Server) lookup(ctx context.Context, path string, out any) (int, error) {
	return s.m.lookup(ctx, path, out)
}

// factsPeriod is how long the proxy goes by what Docker said of itself.
const factsPeriod = 5 * time.Minute

// daemonFacts are what the proxy needs to know of Docker itself.
type daemonFacts struct {
	systemd bool // its cgroup driver is systemd
	api     int  // the newest version of the API that it has, as 1.api
}

// daemon returns what Docker said of itself within factsPeriod.
func (m *Manager) daemon(ctx context.Context) (daemonFacts, error) {
	m.factsMu.Lock()
	defer m.factsMu.Unlock()
	if m.recheck.Swap(false) {
		m.factsAt = time.Time{}
	}
	if !m.factsAt.IsZero() && time.Since(m.factsAt) < factsPeriod {
		return m.facts, nil
	}
	var info struct{ CgroupDriver string }
	if _, err := m.lookup(ctx, "/info", &info); err != nil {
		return daemonFacts{}, err
	}
	if info.CgroupDriver == "" {
		return daemonFacts{}, errors.New("Docker did not say what its cgroup driver is") //nolint:staticcheck // a name
	}
	var version struct {
		APIVersion string `json:"ApiVersion"`
	}
	if _, err := m.lookup(ctx, "/version", &version); err != nil {
		return daemonFacts{}, err
	}
	api, ok := apiMinor(version.APIVersion)
	if !ok {
		return daemonFacts{}, errors.New("Docker did not say what version of its API it has") //nolint:staticcheck // a name
	}
	m.facts, m.factsAt = daemonFacts{systemd: info.CgroupDriver == "systemd", api: api}, time.Now()
	return m.facts, nil
}

func (m *Manager) lookup(ctx context.Context, path string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil) //nolint:gosec // Docker's own socket
	if err != nil {
		return 0, err
	}
	resp, err := m.client.Do(req) //nolint:gosec // Docker's own socket
	if err != nil {
		return 0, errors.New("Docker cannot be reached") //nolint:staticcheck // a name
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, nil
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("Docker answered %s", resp.Status) //nolint:staticcheck // a name
	}
	return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(out)
}

// forceLabel adds the job's label to the filters of a request, which Docker
// then applies with any others.
func (p *Policy) forceLabel(q url.Values) error {
	filters := map[string]map[string]bool{}
	if raw := q.Get("filters"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &filters); err != nil {
			var old map[string][]string
			if json.Unmarshal([]byte(raw), &old) != nil {
				return refuse("the filters cannot be read")
			}
			filters = map[string]map[string]bool{}
			for k, vs := range old {
				filters[k] = map[string]bool{}
				for _, v := range vs {
					filters[k][v] = true
				}
			}
		}
	}
	for k := range filters {
		if strings.EqualFold(k, "label") && k != "label" {
			return refuse("the filters cannot be read")
		}
	}
	if filters["label"] == nil {
		filters["label"] = map[string]bool{}
	}
	filters["label"][p.Label] = true
	data, _ := json.Marshal(filters)
	q.Set("filters", string(data))
	return nil
}

// infoFields are what the proxy passes on of Docker's info: what the docker
// command shows of the server, and HTCondor and the component's scripts
// read, such as the cgroup driver.
var infoFields = []string{"ServerVersion", "CgroupDriver", "CgroupVersion", "OSType", "OperatingSystem", "OSVersion",
	"Architecture", "KernelVersion", "NCPU", "MemTotal", "Driver"}

// redactInfo leaves out of Docker's info what jobs have no use for.
func redactInfo(data []byte) ([]byte, error) {
	var info map[string]json.RawMessage
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, err
	}
	out := map[string]json.RawMessage{}
	for _, k := range infoFields {
		if v, ok := info[k]; ok {
			out[k] = v
		}
	}
	return json.Marshal(out)
}

// names keeps those of the names that a job may use.
func (p *Policy) names(list []string) []string {
	out := []string{}
	for _, n := range list {
		if p.image(n) {
			out = append(out, n)
		}
	}
	return out
}

// filterImages keeps the images that a job may use, with only their names
// that it may.
func (p *Policy) filterImages(data []byte) ([]byte, error) {
	var list []map[string]json.RawMessage
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	out := []map[string]json.RawMessage{}
	for _, img := range list {
		var tags, digests []string
		_ = json.Unmarshal(img["RepoTags"], &tags)
		_ = json.Unmarshal(img["RepoDigests"], &digests)
		tags, digests = p.names(tags), p.names(digests)
		if len(tags)+len(digests) == 0 {
			continue
		}
		img["RepoTags"], _ = json.Marshal(tags)
		img["RepoDigests"], _ = json.Marshal(digests)
		out = append(out, img)
	}
	return json.Marshal(out)
}

// filterImage answers for an image only if a job may use it.
func (p *Policy) filterImage(ref string, data []byte) ([]byte, error) {
	var img map[string]json.RawMessage
	if err := json.Unmarshal(data, &img); err != nil {
		return nil, err
	}
	var tags, digests []string
	_ = json.Unmarshal(img["RepoTags"], &tags)
	_ = json.Unmarshal(img["RepoDigests"], &digests)
	tags, digests = p.names(tags), p.names(digests)
	if len(tags)+len(digests) == 0 {
		return nil, &notFound{"image", ref}
	}
	img["RepoTags"], _ = json.Marshal(tags)
	img["RepoDigests"], _ = json.Marshal(digests)
	return json.Marshal(img)
}

// filterNetworks keeps the networks that jobs may be on, without what is on
// them.
func (p *Policy) filterNetworks(data []byte) ([]byte, error) {
	var list []map[string]json.RawMessage
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	out := []map[string]json.RawMessage{}
	for _, n := range list {
		var name string
		_ = json.Unmarshal(n["Name"], &name)
		if slices.Contains(p.Networks, name) {
			for _, k := range []string{"Containers", "Services", "Peers"} {
				delete(n, k)
			}
			out = append(out, n)
		}
	}
	return json.Marshal(out)
}

// filterNetwork keeps of what is on a job's network only the containers of
// jobs.
func (s *Server) filterNetwork(p *Policy, data []byte) ([]byte, error) {
	var n map[string]json.RawMessage
	if err := json.Unmarshal(data, &n); err != nil {
		return nil, err
	}
	for _, k := range []string{"Services", "Peers"} {
		delete(n, k)
	}
	var on map[string]json.RawMessage
	if raw, ok := n["Containers"]; ok && json.Unmarshal(raw, &on) == nil && len(on) > 0 {
		q := url.Values{}
		if err := p.forceLabel(q); err != nil {
			return nil, err
		}
		q.Set("all", "1")
		ctx, cancel := context.WithTimeout(context.Background(), lookupLimit)
		defer cancel()
		var jobs []struct {
			ID string `json:"Id"`
		}
		if _, err := s.lookup(ctx, "/containers/json?"+q.Encode(), &jobs); err != nil {
			return nil, err
		}
		kept := map[string]json.RawMessage{}
		for _, j := range jobs {
			if v, ok := on[j.ID]; ok {
				kept[j.ID] = v
			}
		}
		n["Containers"], _ = json.Marshal(kept)
	}
	return json.Marshal(n)
}

// limiter spaces out the reports of refusals.
type limiter struct {
	mu   sync.Mutex
	seen map[string]*limited
}

type limited struct {
	last    time.Time
	repeats int
}

// refuse reports a refusal, unless one for the same reason, code, was
// reported less than refusalPeriod ago.
func (m *Manager) refuse(r Refusal, code string) {
	l := &m.limiter
	l.mu.Lock()
	key := r.Component + "\x00" + code
	now := time.Now()
	e := l.seen[key]
	if e != nil && now.Sub(e.last) < refusalPeriod {
		e.repeats++
		l.mu.Unlock()
		return
	}
	if e == nil {
		if len(l.seen) >= maxRefusals {
			for k, v := range l.seen {
				if now.Sub(v.last) >= refusalPeriod {
					delete(l.seen, k)
				}
			}
		}
		if len(l.seen) >= maxRefusals {
			l.mu.Unlock()
			return // as if reported: there are only so many reasons
		}
		e = &limited{}
		l.seen[key] = e
	}
	r.Repeats, e.repeats, e.last = e.repeats, 0, now
	l.mu.Unlock()
	if m.report != nil {
		m.report(r)
	}
}
