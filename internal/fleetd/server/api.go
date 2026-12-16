package server

import (
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/internal/fleetd/secret"
	"github.com/bbockelm/htc-zygote/internal/fleetd/store"
)

// Limits of the host API.
const (
	accessLife    = 10 * time.Minute
	pollSeconds   = 5
	maxEnrollBody = 8 << 10  // a public key is 3.5 kB in base64
	maxTokenBody  = 10 << 10 // an assertion is about 6.5 kB
	maxStatusBody = 256 << 10
)

// Error codes: OAuth's, and a few for what it does not cover.
const (
	errInvalidRequest = "invalid_request"
	errInvalidClient  = "invalid_client"
	errInvalidGrant   = "invalid_grant"
	errInvalidToken   = "invalid_token" //nolint:gosec // an error code
	errSlowDown       = "slow_down"
	errUnavailableNow = "temporarily_unavailable"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, status int, code, description string) {
	writeJSON(w, status, api.ErrorResponse{Error: code, Description: description})
}

func (s *Server) apiFail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errUnavailable) {
		s.log.Error("cannot answer a host", "err", err)
	} else if r.Context().Err() == nil {
		s.log.Error("request failed", "path", r.URL.Path, "err", err)
	}
	w.Header().Set("Retry-After", "30")
	apiError(w, http.StatusServiceUnavailable, errUnavailableNow, "try again later")
}

func tooFast(w http.ResponseWriter, description string) {
	w.Header().Set("Retry-After", "60")
	apiError(w, http.StatusTooManyRequests, errSlowDown, description)
}

func readJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v); err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			apiError(w, http.StatusRequestEntityTooLarge, errInvalidRequest, "the request is too large")
		} else {
			apiError(w, http.StatusBadRequest, errInvalidRequest, "the body is not the JSON that was expected")
		}
		return false
	}
	return true
}

func (s *Server) apiNotFound(w http.ResponseWriter, _ *http.Request, _ *request) {
	apiError(w, http.StatusNotFound, "not_found", "there is nothing here")
}

// apiEnroll starts an enrollment.
func (s *Server) apiEnroll(w http.ResponseWriter, r *http.Request, _ *request) {
	ip := s.clientIP(r)
	if !s.enrollLimit.allow(ip) {
		tooFast(w, "too many requests from this network")
		return
	}
	var req api.EnrollRequest
	if !readJSON(w, r, maxEnrollBody, &req) {
		return
	}
	pub, err := mldsa.NewPublicKey(mldsa.MLDSA87(), req.PublicKey)
	if err != nil {
		apiError(w, http.StatusBadRequest, errInvalidRequest, "public_key must be the raw bytes of an ML-DSA-87 key")
		return
	}
	lim := s.cfg.Enrollment
	e, device, err := s.store.Enroll(r.Context(), pub, cleanMachine(req.Machine), ip, limiterKey(ip), store.EnrollLimits{
		CodeLifetime: lim.CodeLifetime.D(), ApprovalLifetime: lim.ApprovalLifetime.D(),
		MaxPerSource: lim.MaxPerSource, MaxTotal: lim.MaxTotal, PollSeconds: pollSeconds})
	switch {
	case errors.Is(err, store.ErrRevoked):
		apiError(w, http.StatusForbidden, api.ErrHostRevoked, "this machine was revoked; it needs a new key to join again")
		return
	case errors.Is(err, store.ErrTooMany):
		tooFast(w, "too many machines are waiting to be authorized")
		return
	case err != nil:
		s.apiFail(w, r, err)
		return
	}
	s.log.Info("enrollment requested", "client", ip, "key", e.Thumbprint)
	writeJSON(w, http.StatusOK, api.EnrollResponse{
		DeviceCode:              device,
		UserCode:                e.UserCode,
		VerificationURI:         s.cfg.PublicURL + "/authorize",
		VerificationURIComplete: s.cfg.PublicURL + "/authorize?code=" + e.UserCode,
		ExpiresIn:               int(e.ExpiresAt.Sub(e.CreatedAt) / time.Second),
		Interval:                e.PollSeconds,
	})
}

// apiToken is the token endpoint.
func (s *Server) apiToken(w http.ResponseWriter, r *http.Request, _ *request) {
	ip := s.clientIP(r)
	if s.failLimit.blocked(ip) {
		tooFast(w, "too many failed requests from this network")
		return
	}
	known := "" // the host whose key was named
	fail := func(status int, code, description string) {
		s.failLimit.allow(ip)
		if code == errInvalidClient || code == errInvalidGrant {
			s.refused(r, stranger(ip), store.AssertionRefused, known, code, description)
		}
		apiError(w, status, code, description)
	}
	if t, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || t != "application/x-www-form-urlencoded" {
		fail(http.StatusBadRequest, errInvalidRequest, "send application/x-www-form-urlencoded")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTokenBody)
	if err := r.ParseForm(); err != nil {
		fail(http.StatusBadRequest, errInvalidRequest, "the form could not be read")
		return
	}
	for name, v := range r.PostForm {
		if len(v) > 1 {
			fail(http.StatusBadRequest, errInvalidRequest, "a parameter is repeated: "+cleanText(name, 40))
			return
		}
	}
	form := r.PostForm
	grant := form.Get("grant_type")
	if grant != api.GrantDevice && grant != api.GrantClientCredentials {
		fail(http.StatusBadRequest, "unsupported_grant_type", "")
		return
	}
	if form.Get("client_assertion_type") != api.AssertionType {
		fail(http.StatusUnauthorized, errInvalidClient, "client_assertion_type must be "+api.AssertionType)
		return
	}
	a, err := parseAssertion(form.Get("client_assertion"))
	if err != nil {
		fail(http.StatusUnauthorized, errInvalidClient, err.Error())
		return
	}
	if id := form.Get("client_id"); id != "" && id != a.Subject {
		fail(http.StatusUnauthorized, errInvalidClient, "client_id is not the assertion's sub")
		return
	}
	ctx := r.Context()
	var enrolled *store.Enrollment
	var host *store.Host
	if grant == api.GrantDevice {
		enrolled, err = s.store.EnrollmentByDeviceCode(ctx, form.Get("device_code"))
		if errors.Is(err, store.ErrNotFound) || (err == nil && a.Subject != enrolled.Thumbprint) {
			fail(http.StatusBadRequest, errInvalidGrant, "this machine was not given that device code")
			return
		}
	}
	if err == nil {
		host, err = s.store.HostByThumbprint(ctx, a.Subject)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.apiFail(w, r, err)
		return
	}
	if host != nil {
		known = host.ID
	}
	var key []byte
	switch {
	case enrolled != nil:
		key = enrolled.PublicKey
	case host != nil:
		key = host.PublicKey
	default:
		fail(http.StatusUnauthorized, errInvalidClient, "this key is not registered")
		return
	}
	if err := a.verify(key, s.tokenURL(), s.now()); err != nil {
		fail(http.StatusUnauthorized, errInvalidClient, err.Error())
		return
	}
	if err := s.store.UseAssertion(ctx, a.Subject, a.ID, a.useUntil()); errors.Is(err, store.ErrReplay) {
		s.log.Warn("an assertion was used twice", "key", a.Subject, "client", ip)
		fail(http.StatusUnauthorized, errInvalidClient, "this assertion was already used")
		return
	} else if err != nil {
		s.apiFail(w, r, err)
		return
	}
	// The caller holds the key.
	if host != nil && host.State == store.StateActive {
		s.issue(w, r, host, ip)
		return
	}
	if host != nil && host.State == store.StateRevoked {
		s.refusedRevoked(r, host)
		revoked(w)
		return
	}
	if enrolled == nil {
		apiError(w, http.StatusUnauthorized, errInvalidClient, "this machine is waiting for approval")
		return
	}
	s.pending(w, r, enrolled, host)
}

// pending answers a poll for an enrollment that is not finished.
func (s *Server) pending(w http.ResponseWriter, r *http.Request, e *store.Enrollment, claimed *store.Host) {
	switch {
	case claimed == nil && e.Denied:
		apiError(w, http.StatusBadRequest, "access_denied", "the request was turned down")
		return
	case claimed == nil && !s.now().Before(e.ExpiresAt):
		apiError(w, http.StatusBadRequest, "expired_token", "nobody authorized this machine in time")
		return
	}
	tooSoon, err := s.store.Poll(r.Context(), e)
	switch {
	case err != nil:
		s.apiFail(w, r, err)
	case tooSoon:
		apiError(w, http.StatusBadRequest, errSlowDown, "wait "+strconv.Itoa(e.PollSeconds)+" seconds between requests")
	case claimed != nil:
		apiError(w, http.StatusBadRequest, "authorization_pending", "staff have yet to approve this machine")
	default:
		apiError(w, http.StatusBadRequest, "authorization_pending", "nobody has authorized this machine yet")
	}
}

func revoked(w http.ResponseWriter) {
	apiError(w, http.StatusForbidden, api.ErrHostRevoked, "this machine was revoked")
}

func (s *Server) issue(w http.ResponseWriter, r *http.Request, h *store.Host, ip string) {
	tok, err := s.store.IssueAccess(r.Context(), h.ID, ip, accessLife)
	if errors.Is(err, store.ErrRevoked) {
		revoked(w)
		return
	}
	if err == nil {
		err = s.store.Seen(r.Context(), h, ip)
	}
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, api.TokenResponse{AccessToken: tok, TokenType: "Bearer",
		ExpiresIn: int(accessLife / time.Second), HostID: h.ID})
}

func (s *Server) tokenURL() string { return s.cfg.PublicURL + api.TokenPath }

// hostFromToken finds the host that a request's access token belongs to, or
// answers the request and returns nil.
func (s *Server) hostFromToken(w http.ResponseWriter, r *http.Request) *store.Host {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var h *store.Host
	err := store.ErrNotFound
	if ok && tok != "" {
		h, err = s.store.HostByAccess(r.Context(), tok)
	}
	if errors.Is(err, store.ErrRevoked) {
		s.refusedRevoked(r, h)
		revoked(w)
		return nil
	}
	if errors.Is(err, store.ErrNotFound) {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		apiError(w, http.StatusUnauthorized, errInvalidToken, "get a new access token")
		return nil
	}
	if err == nil {
		err = s.store.Seen(r.Context(), h, s.clientIP(r))
	}
	if err != nil {
		s.apiFail(w, r, err)
		return nil
	}
	return h
}

// apiDesired answers with what the host should run, waiting for a change if
// the host asks for that.
func (s *Server) apiDesired(w http.ResponseWriter, r *http.Request, q *request) {
	have := r.URL.Query().Get("generation")
	seconds := 0
	if v := r.URL.Query().Get("wait"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			apiError(w, http.StatusBadRequest, errInvalidRequest, "wait must be a number of seconds")
			return
		}
		seconds = min(n, api.MaxWaitSeconds)
	}
	// The server's own time limits are meant for ordinary requests.
	ctl := http.NewResponseController(w)
	until := time.Now().Add(time.Duration(seconds)*time.Second + 30*time.Second)
	if err := errors.Join(ctl.SetReadDeadline(until), ctl.SetWriteDeadline(until)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.apiFail(w, r, err)
		return
	}
	t := time.NewTimer(time.Duration(seconds) * time.Second)
	defer t.Stop()
	// Joining before reading means that no change falls between the two.
	wake := s.hub.join(q.host.ID)
	defer s.hub.leave(wake)
	for {
		h, err := s.store.Host(r.Context(), q.host.ID)
		if err != nil {
			s.apiFail(w, r, err)
			return
		}
		if h.State != store.StateActive {
			revoked(w)
			return
		}
		d, err := s.desiredFor(r.Context(), h)
		if err == nil {
			err = s.remember(r, h.ID, d)
		}
		if err != nil {
			s.apiFail(w, r, err)
			return
		}
		if d.Generation != have {
			writeJSON(w, http.StatusOK, d)
			return
		}
		if s.beforeWait != nil {
			s.beforeWait()
		}
		select {
		case <-wake.wake:
			continue
		case <-wake.gone:
		case <-s.stopping:
		case <-t.C:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusNotModified)
		return
	}
}

// remember records what a host is about to be told, once per generation.
func (s *Server) remember(r *http.Request, id string, d *api.Desired) error {
	if v, ok := s.told.Load(id); ok && v == d.Generation {
		return nil
	}
	if err := s.store.SaveDesired(r.Context(), id, d); err != nil {
		return err
	}
	s.told.Store(id, d.Generation)
	return nil
}

// apiStatus takes a host's report.
func (s *Server) apiStatus(w http.ResponseWriter, r *http.Request, q *request) {
	if !s.statusLimit.allow(q.host.ID) {
		tooFast(w, "too many reports")
		return
	}
	var st api.Status
	if !readJSON(w, r, maxStatusBody, &st) {
		return
	}
	if len(st.Components) > maxComponents {
		apiError(w, http.StatusBadRequest, errInvalidRequest, "too many components")
		return
	}
	cleanStatus(&st)
	err := s.store.SaveStatus(r.Context(), q.host.ID, &st, func(old *api.Status) []string { return events(old, &st) })
	if errors.Is(err, store.ErrRevoked) {
		revoked(w)
		return
	}
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	if st.UpdateError != "" {
		s.updateSoon()
	}
	w.WriteHeader(http.StatusNoContent)
}

// events says what changed between two reports.
func events(old, now *api.Status) (out []string) {
	if old == nil {
		old = &api.Status{}
		out = append(out, "Reported for the first time.")
	}
	if now.Refused != old.Refused {
		if now.Refused != "" {
			out = append(out, "Refused its configuration: "+now.Refused)
		} else {
			out = append(out, "No longer refuses its configuration.")
		}
	}
	if now.RolledBack != old.RolledBack {
		if now.RolledBack {
			out = append(out, "Went back to the previous release because the new one failed.")
		} else {
			out = append(out, "Is no longer on the previous release.")
		}
	}
	if now.OwnerPaused != old.OwnerPaused {
		if now.OwnerPaused {
			out = append(out, "Was paused by its owner, on the machine.")
		} else {
			out = append(out, "Was resumed by its owner, on the machine.")
		}
	}
	if now.Machine.Zygote != old.Machine.Zygote && old.Machine.Zygote != "" {
		out = append(out, "Now runs htc-zygote "+now.Machine.Zygote+", and before that "+old.Machine.Zygote+".")
	}
	if now.UpdateError != old.UpdateError && now.UpdateError != "" {
		out = append(out, "Could not update htc-zygote: "+now.UpdateError)
	}
	before := map[string]string{}
	for _, c := range old.Components {
		before[c.Name] = c.State
	}
	for _, c := range now.Components {
		if c.State == "failed" && before[c.Name] != "failed" {
			out = append(out, strings.TrimSuffix("Component "+c.Name+" failed: "+c.Error, ": "))
		}
	}
	return out
}

// apiPoolToken issues an IDTOKEN for the host.
func (s *Server) apiPoolToken(w http.ResponseWriter, r *http.Request, q *request) {
	if s.minter == nil {
		apiError(w, http.StatusNotFound, "not_found", "this service issues no pool tokens")
		return
	}
	if !s.poolLimit.allow(q.host.ID) {
		tooFast(w, "too many pool tokens")
		return
	}
	tok, err := s.minter.Mint(q.host.ID)
	if err == nil {
		err = s.store.RecordPoolToken(r.Context(), store.HostActor(q.host, s.clientIP(r)), q.host.ID, store.PoolToken{JTI: tok.JTI, Subject: tok.Subject,
			IssuedAt: tok.IssuedAt, Expires: tok.Expires})
	}
	if errors.Is(err, store.ErrRevoked) {
		revoked(w)
		return
	}
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	s.log.Info("issued a pool token", "host", q.host.ID, "jti", tok.JTI, "expires", tok.Expires)
	writeJSON(w, http.StatusOK, api.PoolToken{Token: tok.Raw, Expires: tok.Expires})
}

// webhook prompts a check of the repository. Its body is not used.
func (s *Server) webhook(w http.ResponseWriter, r *http.Request, _ *request) {
	if s.cfg.Git.WebhookSecretFile == "" {
		s.apiNotFound(w, r, nil)
		return
	}
	if s.failLimit.blocked(s.clientIP(r)) {
		tooFast(w, "too many failed requests from this network")
		return
	}
	ok, err := s.webhookSigned(w, r)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	if !ok {
		s.failLimit.allow(s.clientIP(r))
		s.refused(r, stranger(s.clientIP(r)), store.AccessRefused, "", "webhook_secret", "The webhook's secret was wrong.")
		apiError(w, http.StatusUnauthorized, "invalid_signature", "the webhook's secret is wrong")
		return
	}
	s.promptSync()
	w.WriteHeader(http.StatusAccepted)
}

// webhookSigned checks GitHub's signature of the body, or GitLab's token.
func (s *Server) webhookSigned(w http.ResponseWriter, r *http.Request) (bool, error) {
	key, err := readSecretFile(s.cfg.Git.WebhookSecretFile)
	if err != nil {
		return false, err
	}
	if tok := r.Header.Get("X-Gitlab-Token"); tok != "" {
		return secret.Equal(secret.Hash(tok), secret.Hash(key)), nil
	}
	return bodySigned(http.MaxBytesReader(w, r.Body, 5<<20), key, r.Header.Get("X-Hub-Signature-256")), nil
}
