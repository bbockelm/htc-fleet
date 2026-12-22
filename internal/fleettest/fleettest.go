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

	"github.com/bbockelm/htc-fleet/api"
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
	unknown  bool // every key, for now
	revoked  bool
	count    int
	slowed   int
	desired  api.Desired
	statuses []api.Status
	pool     func() *api.PoolToken
	problems []string
	builds   map[string][]byte
	trouble  func(path string) Trouble
	proxy    string // the page of every answer, if set
	got      Received
	journals map[string]*journal  // by stream
	staff    bool                 // owners' approvals wait for staff
	waiting  map[string]time.Time // hosts that wait for staff, by thumbprint, and until when
	ended    map[string]string    // how waiting ended for a host that staff did not approve

	// CodeLife is how long a device code is good for.
	CodeLife time.Duration
	// Interval is the least time between polls, in seconds.
	Interval int
	// ApprovalLife is how long staff have to approve a host.
	ApprovalLife time.Duration
	// Owner is the name of who accepted the hosts that wait for staff;
	// Olive Owner if empty.
	Owner string
}

// New returns a service that knows no hosts.
func New(url string) *Server {
	return &Server{
		URL: url, changed: make(chan struct{}), oauth: newProvider(url), prefix: "/oauth", enrolled: map[string]bool{}, requests: map[string]int{},
		desired: api.Desired{Generation: "none"}, CodeLife: 10 * time.Minute, Interval: 5, ApprovalLife: 14 * 24 * time.Hour,
		waiting: map[string]time.Time{}, ended: map[string]string{},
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

// Proxy makes every answer a 404 with this page, as a proxy in front of the
// service sends while the service restarts; "" ends it.
func (s *Server) Proxy(page string) { s.change(func() { s.proxy = page }) }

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

// Reports counts the reports that have come.
func (s *Server) Reports() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.statuses)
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
	if s.proxy != "" {
		http.Error(w, s.proxy, http.StatusNotFound)
		return
	}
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
	client, ok := s.admitted(r)
	if !ok {
		fail(w, http.StatusUnauthorized, "invalid_token")
		return
	}
	if s.revoked {
		fail(w, http.StatusForbidden, api.ErrHostRevoked)
		return
	}
	if route == "GET "+api.StatePath {
		s.requests["state"]++
		s.state(w, r, client)
		return
	}
	if _, ok := s.waiting[client]; ok {
		s.requests["held back"]++
		fail(w, http.StatusForbidden, api.ErrHostAwaiting)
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
	case "POST " + api.AuditPath, "POST " + api.LogPath, "POST " + api.ActivityPath:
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

// StaffDecide makes a person's approval of a host wait for staff, or not.
func (s *Server) StaffDecide(yes bool) { s.change(func() { s.staff = yes }) }

// Waiting returns how many hosts wait for staff.
func (s *Server) Waiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.waiting)
}

// Approve has staff approve every host that waits for them.
func (s *Server) Approve() { s.change(func() { clear(s.waiting) }) }

// Deny has staff turn every host down that waits for them. The service
// forgets their keys and tokens.
func (s *Server) Deny() {
	s.change(func() {
		for id := range s.waiting {
			s.ended[id] = api.HostRefused
			delete(s.enrolled, id)
			delete(s.oauth.store.Clients, id)
			for sig, r := range s.oauth.store.AccessTokens {
				if r.GetClient().GetID() == id {
					delete(s.oauth.store.AccessTokens, sig)
				}
			}
		}
		clear(s.waiting)
	})
}

// Lapse lets the time for staff pass for every host that waits for them. The
// service forgets the hosts, and keeps their keys.
func (s *Server) Lapse() {
	s.change(func() {
		for id := range s.waiting {
			s.ended[id] = api.HostLapsed
			delete(s.enrolled, id)
		}
		clear(s.waiting)
	})
}

func hostID(client string) string { return "host-" + client[:8] }

func (s *Server) standing(client string) api.HostState {
	if how := s.ended[client]; how != "" {
		return api.HostState{State: how, HostID: hostID(client)}
	}
	if until, ok := s.waiting[client]; ok {
		owner := s.Owner
		if owner == "" {
			owner = "Olive Owner"
		}
		return api.HostState{State: api.HostAwaiting, HostID: hostID(client), Owner: owner,
			ApprovalExpiresIn: max(int64(time.Until(until)/time.Second), 1)}
	}
	return api.HostState{State: api.HostActive, HostID: hostID(client)}
}

// state answers where a host stands, waiting for a change.
func (s *Server) state(w http.ResponseWriter, r *http.Request, client string) {
	seconds, err := strconv.Atoi(r.URL.Query().Get("wait"))
	if err != nil || seconds > api.MaxWaitSeconds {
		s.problem(w, "wait="+r.URL.Query().Get("wait"))
		return
	}
	limit := time.NewTimer(time.Duration(seconds) * time.Second)
	defer limit.Stop()
	for s.standing(client).State == r.URL.Query().Get("state") {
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
	answer(w, s.standing(client))
}
