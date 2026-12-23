package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/secret"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
)

const maxStatusBody = api.MaxStatusBytes

// Error codes: OAuth's, and a few for what it does not cover.
const (
	errInvalidRequest     = "invalid_request"
	errInvalidClient      = "invalid_client"
	errInvalidGrant       = "invalid_grant"
	errUnauthorizedClient = "unauthorized_client"
	errInvalidToken       = "invalid_token" //nolint:gosec // an error code
	errSlowDown           = "slow_down"
	errUnavailableNow     = "temporarily_unavailable"
	errStaffOnly          = "staff_only"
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

func revoked(w http.ResponseWriter) {
	apiError(w, http.StatusForbidden, api.ErrHostRevoked, "this machine was revoked")
}

// waitTime reads how long a host asks to wait for a change, and lets the
// request take that long. It answers the request if it cannot.
func (s *Server) waitTime(w http.ResponseWriter, r *http.Request) (time.Duration, bool) {
	seconds := 0
	if v := r.URL.Query().Get("wait"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			apiError(w, http.StatusBadRequest, errInvalidRequest, "wait must be a number of seconds")
			return 0, false
		}
		seconds = min(n, api.MaxWaitSeconds)
	}
	// The server's own time limits are meant for ordinary requests.
	ctl := http.NewResponseController(w)
	until := time.Now().Add(time.Duration(seconds)*time.Second + 30*time.Second)
	if err := errors.Join(ctl.SetReadDeadline(until), ctl.SetWriteDeadline(until)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.apiFail(w, r, err)
		return 0, false
	}
	return time.Duration(seconds) * time.Second, true
}

// waitForChange waits for a change of the host, or for the end of the
// request's time. It reports whether to look again. A time on again is also a
// reason to look again.
func (s *Server) waitForChange(r *http.Request, wake *wait, t *time.Timer, again <-chan time.Time) bool {
	if s.beforeWait != nil {
		s.beforeWait()
	}
	select {
	case <-wake.wake:
		return true
	case <-again:
		return true
	case <-wake.gone:
	case <-s.stopping:
	case <-t.C:
	case <-r.Context().Done():
	}
	return false
}

// apiDesired answers with what the host should run, waiting for a change if
// the host asks for that.
func (s *Server) apiDesired(w http.ResponseWriter, r *http.Request, q *request) {
	if !s.desiredLimit.allow(q.host.ID) {
		tooFast(w, "too many requests")
		return
	}
	have := r.URL.Query().Get("generation")
	wait, ok := s.waitTime(w, r)
	if !ok {
		return
	}
	t := time.NewTimer(wait)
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
		d, commit, stopped, err := s.desiredFor(r.Context(), h)
		if err == nil {
			err = s.remember(r, h.ID, d, commit, stopped)
		}
		if err != nil {
			s.apiFail(w, r, err)
			return
		}
		if d.Generation != have {
			writeJSON(w, http.StatusOK, d)
			return
		}
		if !s.waitForChange(r, wake, t, nil) {
			if r.Context().Err() == nil {
				w.WriteHeader(http.StatusNotModified)
			}
			return
		}
	}
}

// apiState answers with where the host stands, waiting for a change if the
// host asks for that. A host that waits for staff uses it to learn their
// answer.
func (s *Server) apiState(w http.ResponseWriter, r *http.Request, q *request) {
	if !s.desiredLimit.allow(q.host.ID) {
		tooFast(w, "too many requests")
		return
	}
	have := r.URL.Query().Get("state")
	wait, ok := s.waitTime(w, r)
	if !ok {
		return
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	// The time for staff may run out while it waits.
	var lapse <-chan time.Time
	if ends := q.host.ApprovalEnds(s.cfg.Enrollment.ApprovalLifetime.D()); !ends.IsZero() && time.Until(ends) < wait {
		l := time.NewTimer(max(time.Until(ends), 0))
		defer l.Stop()
		lapse = l.C
	}
	wake := s.hub.join(q.host.ID)
	defer s.hub.leave(wake)
	for {
		st, err := s.hostState(r.Context(), q.host)
		if e, ok := errors.AsType[revokedError](err); ok {
			s.refusedRevoked(r, e.host)
			revoked(w)
			return
		}
		if err != nil {
			s.apiFail(w, r, err)
			return
		}
		if st.State != have {
			writeJSON(w, http.StatusOK, st)
			return
		}
		if !s.waitForChange(r, wake, t, lapse) {
			if r.Context().Err() == nil {
				w.WriteHeader(http.StatusNotModified)
			}
			return
		}
	}
}

// hostState says where a host stands now. was is the host as it was when the
// request began.
func (s *Server) hostState(ctx context.Context, was *store.Host) (*api.HostState, error) {
	h, err := s.store.Host(ctx, was.ID)
	switch {
	case errors.Is(err, store.ErrNotFound) && was.State == store.StateAwaiting:
		// Staff turned it down, or nobody approved it in time.
		out := &api.HostState{State: api.HostLapsed, HostID: was.ID}
		c, err := s.store.ContactOf(ctx, was.Thumbprint)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if c != nil && !c.Refused.Before(was.CreatedAt) {
			out.State = api.HostRefused
		}
		return out, nil
	case err != nil:
		return nil, err
	case h.State == store.StateRevoked:
		return nil, revokedError{h}
	case h.State == store.StateAwaiting && s.lapsed(h):
		return &api.HostState{State: api.HostLapsed, HostID: h.ID}, nil
	case h.State == store.StateAwaiting:
		left := time.Until(h.ApprovalEnds(s.cfg.Enrollment.ApprovalLifetime.D()))
		return &api.HostState{State: api.HostAwaiting, HostID: h.ID, Owner: display(h.OwnerName, h.Owner),
			ApprovalExpiresIn: max(int64(left/time.Second), 1)}, nil
	}
	return &api.HostState{State: api.HostActive, HostID: h.ID}, nil
}

// remember records what a host is about to be told, once per generation, with
// the commit in force.
func (s *Server) remember(r *http.Request, id string, d *api.Desired, commit, stopped string) error {
	if v, ok := s.told.Load(id); ok && v == d.Generation {
		return nil
	}
	if err := s.store.SaveDesired(r.Context(), id, d, commit, stopped); err != nil {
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
	var happened []hostEvent
	var allowChanged bool
	err := s.store.SaveStatus(r.Context(), q.host.ID, &st, func(old *api.Status) []string {
		happened = events(old, &st)
		allowChanged = old == nil || !reflect.DeepEqual(allowOf(old), allowOf(&st))
		texts := make([]string, len(happened))
		for i, e := range happened {
			texts[i] = e.Text
		}
		return texts
	})
	if errors.Is(err, store.ErrRevoked) {
		revoked(w)
		return
	}
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	s.logEvents(r.Context(), q.host, st.Machine.Hostname, happened)
	if allowChanged || q.host.Machine.Host != st.Machine.Host {
		s.hub.changed(q.host.ID) // what it should run may differ now
	}
	if st.UpdateError != "" {
		s.updateSoon()
	}
	s.advertiseSoon()
	w.WriteHeader(http.StatusNoContent)
}

// allowOf is the policy that a host reported, and where it is.
func allowOf(st *api.Status) *api.Settings {
	if st.Settings == nil || st.Settings.Allow == nil {
		return nil
	}
	origins := map[string]string{}
	for name, from := range st.Settings.Origins {
		if name == "allow" || strings.HasPrefix(name, "ZYGOTE_ALLOW") || name == "ZYGOTE_REQUIRE_ISOLATION" {
			origins[name] = from
		}
	}
	return &api.Settings{File: st.Settings.File, Origins: origins, Allow: st.Settings.Allow}
}

// hostEvent is a change in what a host reports. Bad ones are logged as
// warnings. Refusal is set when the host refused or rolled back what it was
// told to run.
type hostEvent struct {
	Text    string
	Bad     bool
	Refusal bool
}

// events says what changed between two reports.
func events(old, now *api.Status) (out []hostEvent) {
	add := func(bad bool, text string) { out = append(out, hostEvent{Text: text, Bad: bad}) }
	refusal := func(text string) { out = append(out, hostEvent{Text: text, Bad: true, Refusal: true}) }
	if old == nil {
		old = &api.Status{}
		add(false, "First report.")
	}
	if now.Refused != old.Refused {
		if now.Refused != "" {
			refusal("Refused its configuration: " + now.Refused)
		} else {
			add(false, "Accepted its configuration.")
		}
	}
	if now.RolledBack != old.RolledBack {
		if now.RolledBack {
			refusal("Rolled back to the previous release because the new one failed.")
		} else {
			add(false, "No longer rolled back.")
		}
	}
	if now.OwnerPaused != old.OwnerPaused {
		if now.OwnerPaused {
			add(false, "Paused by the owner.")
		} else {
			add(false, "Resumed by the owner.")
		}
	}
	if now.Machine.Zygote != old.Machine.Zygote && old.Machine.Zygote != "" {
		add(false, "htc-zygote changed from "+old.Machine.Zygote+" to "+now.Machine.Zygote+".")
	}
	if now.UpdateError != old.UpdateError && now.UpdateError != "" {
		add(true, "Could not update htc-zygote: "+now.UpdateError)
	}
	if now.InstallProblem != old.InstallProblem && now.InstallProblem != "" {
		add(true, "Installation of htc-zygote: "+now.InstallProblem)
	}
	before := map[string]string{}
	for _, c := range old.Components {
		before[c.Name] = c.State
	}
	for _, c := range now.Components {
		if c.State == "failed" && before[c.Name] != "failed" {
			add(true, strings.TrimSuffix("Component "+c.Name+" failed: "+c.Error, ": "))
		}
	}
	return out
}

// logEvents logs what a host's report changed. A refusal names the commit
// that assigned what was refused. Each host has a budget of lines, so that
// one whose report flaps cannot fill the log; the next line that is logged
// says how many were left out.
func (s *Server) logEvents(ctx context.Context, h *store.Host, hostname string, happened []hostEvent) {
	for _, e := range happened {
		if !s.eventLogLimit.allow(h.ID) {
			s.eventsUnlogged.Add(h.ID, 1)
			continue
		}
		level := slog.LevelInfo
		if e.Bad {
			level = slog.LevelWarn
		}
		attrs := []any{"host", h.ID, "label", h.Label, "hostname", hostname, "event", e.Text}
		if e.Refusal {
			commit, err := s.store.DesiredCommit(ctx, h.ID)
			if err != nil {
				s.log.Error("cannot find the commit that a machine refused", "host", h.ID, "err", err)
			}
			attrs = append(attrs, "commit", cmp.Or(commit, "unknown"))
		}
		if n := s.eventsUnlogged.Take(h.ID); n > 0 {
			attrs = append(attrs, "unlogged_before", n)
		}
		s.log.Log(ctx, level, "machine event", attrs...)
	}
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
	if s.webhookLimit.blocked(s.clientIP(r)) {
		tooFast(w, "too many failed requests from this network")
		return
	}
	ok, err := s.webhookSigned(w, r)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	if !ok {
		s.webhookLimit.allow(s.clientIP(r))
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

// counts are numbers by key.
type counts struct {
	mu sync.Mutex
	n  map[string]int64
}

// Add adds n to key's count.
func (c *counts) Add(key string, n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int64{}
	}
	c.n[key] += n
}

// Take returns key's count and forgets it.
func (c *counts) Take(key string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.n[key]
	delete(c.n, key)
	return n
}
