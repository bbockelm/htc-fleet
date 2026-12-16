// Package fleettest is a small fleet service for tests. It checks what a host
// sends as strictly as a real one should.
package fleettest

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htc-zygote/api"
)

// Server is the service. Its URL is the issuer.
type Server struct {
	URL string

	mu       sync.Mutex
	changed  chan struct{} // closed and replaced on every change
	oauth    *provider
	prefix   string               // of the OAuth endpoints
	alter    func(map[string]any) // the metadata
	requests map[string]int       // to the OAuth endpoints
	enrolled map[string]bool      // by thumbprint
	amnesia  bool
	revoked  bool
	count    int
	slowed   int
	desired  api.Desired
	statuses []api.Status
	pool     func() *api.PoolToken
	problems []string
	builds   map[string][]byte
	trouble  func(path string) Trouble
	got      Received
	journals map[string]*journal // by stream

	// CodeLife is how long a device code is good for.
	CodeLife time.Duration
	// Interval is the least time between polls, in seconds.
	Interval int
}

// New returns a service that knows no hosts.
func New(url string) *Server {
	return &Server{
		URL: url, changed: make(chan struct{}), oauth: newProvider(url), prefix: "/oauth", enrolled: map[string]bool{}, requests: map[string]int{},
		desired: api.Desired{Generation: "none"}, CodeLife: 10 * time.Minute, Interval: 5,
	}
}

func (s *Server) change(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
	close(s.changed)
	s.changed = make(chan struct{})
}

// Want changes what the host should run. The generation is made here.
func (s *Server) Want(d api.Desired) string {
	s.change(func() {
		s.count++
		d.Generation = "g" + strconv.Itoa(s.count)
		s.desired = d
	})
	return d.Generation
}

// Revoke removes every host, or takes them back.
func (s *Server) Revoke(yes bool) { s.change(func() { s.revoked = yes }) }

// PoolTokens sets where pool tokens come from; nil means there are none.
func (s *Server) PoolTokens(f func() *api.PoolToken) { s.change(func() { s.pool = f }) }

// Forgive drops the problems noted so far.
func (s *Server) Forgive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.problems = nil
}

// Offer puts a build where hosts download it.
func (s *Server) Offer(name string, data []byte) {
	s.change(func() {
		if s.builds == nil {
			s.builds = map[string][]byte{}
		}
		s.builds[name] = data
	})
}

// Status returns the last report, or nil.
func (s *Server) Status() *api.Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.statuses) == 0 {
		return nil
	}
	return &s.statuses[len(s.statuses)-1]
}

// Problems returns what hosts did that they should not have.
func (s *Server) Problems() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.problems
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	route := r.Method + " " + r.URL.Path
	switch route {
	case "GET " + api.MetadataPath:
		s.metadata(w)
		return
	case "POST " + s.prefix + registerPath:
		s.register(w, r)
		return
	case "POST " + s.prefix + devicePath:
		s.authorizeDevice(w, r)
		return
	case "POST " + s.prefix + tokenPath:
		s.token(w, r)
		return
	}
	if name, ok := strings.CutPrefix(r.URL.Path, api.DownloadPath); ok {
		data, ok := s.builds[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
		return
	}
	if !s.admitted(r) {
		fail(w, http.StatusUnauthorized, "invalid_token")
		return
	}
	if s.revoked {
		fail(w, http.StatusForbidden, api.ErrHostRevoked)
		return
	}
	switch route {
	case "GET " + api.DesiredPath:
		s.wait(w, r)
	case "POST " + api.StatusPath:
		var st api.Status
		if err := json.NewDecoder(r.Body).Decode(&st); err != nil {
			s.problem(w, "status: "+err.Error())
			return
		}
		s.statuses = append(s.statuses, st)
		w.WriteHeader(http.StatusNoContent)
	case "POST " + api.AuditPath, "POST " + api.LogPath:
		s.received(w, r)
	case "POST " + api.PoolTokenPath:
		if s.pool == nil {
			fail(w, http.StatusNotFound, "no_pool_token")
			return
		}
		answer(w, s.pool())
	default:
		s.problem(w, "unknown route "+route)
	}
}

func (s *Server) problem(w http.ResponseWriter, what string) {
	s.problems = append(s.problems, what)
	http.Error(w, `{"error":"invalid_request","error_description":`+strconv.Quote(what)+`}`, http.StatusBadRequest)
}

func answer(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(api.ErrorResponse{Error: code})
}

func (s *Server) wait(w http.ResponseWriter, r *http.Request) {
	seconds, err := strconv.Atoi(r.URL.Query().Get("wait"))
	if err != nil || seconds > api.MaxWaitSeconds {
		s.problem(w, "wait="+r.URL.Query().Get("wait"))
		return
	}
	limit := time.NewTimer(time.Duration(seconds) * time.Second)
	defer limit.Stop()
	for s.desired.Generation == r.URL.Query().Get("generation") && !s.revoked {
		changed := s.changed
		s.mu.Unlock()
		over := false
		select {
		case <-changed:
		case <-limit.C:
			over = true
		case <-r.Context().Done():
			over = true
		}
		s.mu.Lock()
		if over {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if s.revoked {
		fail(w, http.StatusForbidden, api.ErrHostRevoked)
		return
	}
	answer(w, s.desired)
}
