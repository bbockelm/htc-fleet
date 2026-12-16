// Package fleettest is a small fleet service for tests. It checks what a host
// sends as strictly as a real one should.
package fleettest

import (
	"crypto/mldsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htc-zygote/api"
)

// Server is the service. Its URL is needed to check assertions.
type Server struct {
	URL string

	mu       sync.Mutex
	changed  chan struct{} // closed and replaced on every change
	keys     map[string]*mldsa.PublicKey
	enrolled map[string]bool // by thumbprint
	revoked  bool
	tokens   map[string]time.Time
	used     map[string]bool // assertion ids
	codes    map[string]*code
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

type code struct {
	user, thumbprint string
	expires, polled  time.Time
	approved, denied bool
	interval         time.Duration
}

// New returns a service that knows no hosts.
func New(url string) *Server {
	return &Server{
		URL: url, changed: make(chan struct{}), keys: map[string]*mldsa.PublicKey{}, enrolled: map[string]bool{},
		tokens: map[string]time.Time{}, used: map[string]bool{}, codes: map[string]*code{},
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

// Register admits a key beforehand.
func (s *Server) Register(pub *mldsa.PublicKey) {
	s.change(func() {
		id := api.KeyThumbprint(pub)
		s.keys[id], s.enrolled[id] = pub, true
	})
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

// Decide approves or denies the code that a host shows.
func (s *Server) Decide(userCode string, approve bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.codes {
		if c.user == userCode {
			c.approved, c.denied = approve, !approve
			return nil
		}
	}
	return fmt.Errorf("no code %s", userCode)
}

// Slow raises the least time between polls with a code, without telling the host.
func (s *Server) Slow(userCode string, interval time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.codes {
		if c.user == userCode {
			c.interval = interval
		}
	}
}

// SlowDowns returns how often a host polled too soon.
func (s *Server) SlowDowns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.slowed
}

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
	case "POST " + api.EnrollPath:
		s.enroll(w, r)
		return
	case "POST " + api.TokenPath:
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
	bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if expires, ok := s.tokens[bearer]; !ok || time.Now().After(expires) {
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

func (s *Server) enroll(w http.ResponseWriter, r *http.Request) {
	var req api.EnrollRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.problem(w, "bad enrollment")
		return
	}
	pub, err := mldsa.NewPublicKey(mldsa.MLDSA87(), req.PublicKey)
	if err != nil {
		s.problem(w, "bad enrollment")
		return
	}
	id := api.KeyThumbprint(pub)
	if _, err := s.check(req.Assertion, api.EnrollPath, id, pub); err != nil {
		s.problems = append(s.problems, "enrollment: "+err.Error())
		fail(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	if req.Machine.Hostname == "" || req.Machine.Arch == "" || req.Machine.CPUs == 0 {
		s.problem(w, "enrollment without machine details")
		return
	}
	s.keys[id] = pub
	s.count++
	device := "device-" + strconv.Itoa(s.count)
	c := &code{user: fmt.Sprintf("CODE-%04d", s.count), thumbprint: id, expires: time.Now().Add(s.CodeLife),
		interval: time.Duration(s.Interval) * time.Second, polled: time.Now()}
	s.codes[device] = c
	answer(w, api.EnrollResponse{
		DeviceCode: device, UserCode: c.user, VerificationURI: s.URL + "/device",
		VerificationURIComplete: s.URL + "/device?code=" + c.user,
		ExpiresIn:               int(s.CodeLife / time.Second), Interval: s.Interval,
	})
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		s.problem(w, "token request is not a form")
		return
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	if err := r.ParseForm(); err != nil || r.PostForm.Get("client_assertion_type") != api.AssertionType {
		s.problem(w, "bad token form")
		return
	}
	id, err := s.check(r.PostForm.Get("client_assertion"), api.TokenPath, "", nil)
	if err != nil {
		if id != "" { // somebody unknown is no problem
			s.problems = append(s.problems, err.Error())
		}
		fail(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	if s.revoked {
		fail(w, http.StatusForbidden, api.ErrHostRevoked)
		return
	}
	switch r.PostForm.Get("grant_type") {
	case api.GrantClientCredentials:
		if !s.enrolled[id] {
			fail(w, http.StatusUnauthorized, "invalid_client")
			return
		}
	case api.GrantDevice:
		c := s.codes[r.PostForm.Get("device_code")]
		switch {
		case c == nil || c.thumbprint != id:
			fail(w, http.StatusBadRequest, "invalid_grant")
			return
		case time.Now().After(c.expires):
			fail(w, http.StatusBadRequest, "expired_token")
			return
		case time.Since(c.polled) < c.interval-100*time.Millisecond:
			c.polled = time.Now()
			s.slowed++
			fail(w, http.StatusBadRequest, "slow_down")
			return
		case c.denied:
			fail(w, http.StatusBadRequest, "access_denied")
			return
		case !c.approved:
			c.polled = time.Now()
			fail(w, http.StatusBadRequest, "authorization_pending")
			return
		}
		s.enrolled[id] = true
	default:
		s.problem(w, "grant_type")
		return
	}
	s.count++
	t := "access-" + strconv.Itoa(s.count)
	s.tokens[t] = time.Now().Add(10 * time.Minute)
	answer(w, api.TokenResponse{AccessToken: t, TokenType: "Bearer", ExpiresIn: 600, HostID: "host-" + id[:8]})
}

// check verifies an assertion for a path and returns the thumbprint of the key
// that made it: pub, whose thumbprint is id, or if that is nil, one that is known.
func (s *Server) check(assertion, path, id string, pub *mldsa.PublicKey) (string, error) {
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		return "?", fmt.Errorf("assertion with %d parts", len(parts))
	}
	var header struct{ Alg string }
	var claims struct {
		Iss, Sub, Aud, Jti string
		Exp                int64
	}
	for i, v := range []any{&header, &claims} {
		data, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil {
			return "?", err
		}
		if err := json.Unmarshal(data, v); err != nil {
			return "?", err
		}
	}
	if pub == nil {
		id, pub = claims.Iss, s.keys[claims.Iss]
	}
	if pub == nil {
		return "", fmt.Errorf("unknown key")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	left := time.Until(time.Unix(claims.Exp, 0))
	switch {
	case err != nil || header.Alg != api.AssertionAlg || mldsa.Verify(pub, []byte(parts[0]+"."+parts[1]), sig, &mldsa.Options{}) != nil:
		return claims.Iss, fmt.Errorf("assertion has a bad signature")
	case claims.Iss != id || claims.Sub != id || claims.Aud != s.URL+path:
		return claims.Iss, fmt.Errorf("assertion is for %s at %s", claims.Sub, claims.Aud)
	case left <= 0 || left > 5*time.Minute:
		return claims.Iss, fmt.Errorf("assertion expires in %s", left)
	case claims.Jti == "" || s.used[claims.Jti]:
		return claims.Iss, fmt.Errorf("assertion id %q is empty or reused", claims.Jti)
	}
	s.used[claims.Jti] = true
	return claims.Iss, nil
}
