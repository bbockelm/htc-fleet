package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"authelia.com/provider/oauth2"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// A person's command-line tool gets an access token with the device grant,
// as the public client api.PersonClientID. The person approves it on toolPage
// with their session, which the token stays bound to: it reads as that
// session's person, with what the session's groups allow at each request, and
// stops working when the session ends.

// toolPage is where a person approves a tool. It is not the page where
// machines are authorized, and neither finds the other's codes.
const toolPage = "/cli"

// toolSessionKey is where an approval keeps the SessionHash of the session.
const toolSessionKey = "session"

// errNotTool is for a token or request that is not a person's tool's.
var errNotTool = errors.New("not a command-line tool's")

// fromTool reports whether a request to the device or token endpoint names
// the tools' client. A host's names none, or authenticates with its key.
func fromTool(r *http.Request) bool {
	return r.PostForm.Get("client_id") == api.PersonClientID && r.PostForm.Get("client_assertion") == ""
}

// toolDevice takes a tool's device authorization request.
func (s *Server) toolDevice(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	req, err := s.oauth.NewRFC862DeviceAuthorizeRequest(ctx, r)
	if err == nil && (req.GetClient().GetID() != api.PersonClientID || !req.GetRequestedScopes().Has(api.ScopePerson)) {
		err = oauth2.ErrInvalidScope.WithHintf("The scope must be '%s'.", api.ScopePerson)
	}
	if err != nil {
		s.toolFail(w, r, err)
		return
	}
	if !s.enrollLimit.allow(s.clientIP(r)) {
		tooFast(w, "too many requests from this network")
		return
	}
	var resp oauth2.DeviceAuthorizeResponder
	err = s.store.AskTool(ctx, s.source(r), s.enrollLimits(), func(ctx context.Context) (string, error) {
		var err error
		resp, err = s.oauth.NewRFC862DeviceAuthorizeResponse(ctx, req, &oauth2.DefaultSession{})
		return req.GetDeviceCodeSignature(), err
	})
	if err != nil {
		s.toolFail(w, r, err)
		return
	}
	page := s.cfg.PublicURL + toolPage
	resp.SetVerificationURI(page)
	resp.SetVerificationURIComplete(page + "?" + url.Values{"user_code": {resp.GetUserCode()}}.Encode())
	s.oauth.WriteRFC862DeviceAuthorizeResponse(ctx, w, req, resp)
}

// toolToken is the token endpoint for tools.
func (s *Server) toolToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	req, err := s.oauth.NewAccessRequest(ctx, r, &oauth2.DefaultSession{})
	if err == nil && (req.GetClient().GetID() != api.PersonClientID || !req.GetGrantTypes().ExactOne(api.GrantDevice)) {
		err = refuse(http.StatusBadRequest, errUnauthorizedClient, "a command-line tool may use the device grant only")
	}
	var sess *store.Session
	if err == nil {
		sess, err = s.toolSession(ctx, req)
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, errNotTool) {
			err = refuse(http.StatusBadRequest, "access_denied", "the browser session that approved this has ended; log in again")
		}
	}
	var resp oauth2.AccessResponder
	if err == nil {
		err = s.store.InTx(ctx, func(ctx context.Context) error {
			var err error
			if resp, err = s.oauth.NewAccessResponse(ctx, req); err != nil {
				return err
			}
			a := store.Actor{Principal: sess.Principal, Name: sess.Name, Peer: s.clientIP(r)}
			return s.store.Audit(ctx, a, store.ToolToken, "", "", store.Fields{"Expires": req.GetSession().GetExpiresAt(oauth2.AccessToken)})
		})
	}
	if err != nil {
		s.toolFail(w, r, err)
		return
	}
	s.oauth.WriteAccessResponse(ctx, w, req, resp)
}

// toolFail answers a tool's request at the device or token endpoint that
// failed.
func (s *Server) toolFail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrTooMany) {
		tooFast(w, "too many command-line tools are waiting for an answer")
		return
	}
	e, ok := errors.AsType[*refusal](err)
	if !ok {
		known := oauth2.ErrorToRFC6749Error(err)
		if known.StatusCode() >= http.StatusInternalServerError {
			s.apiFail(w, r, err)
			return
		}
		e = refuse(known.StatusCode(), known.ErrorField, known.GetDescription())
	}
	switch e.ErrorResponse.Error {
	case errInvalidClient, errInvalidRequest, errInvalidGrant:
		s.failLimit.allow(s.clientIP(r))
	case "access_denied":
		e.status = http.StatusBadRequest
	}
	writeJSON(w, e.status, e.ErrorResponse)
}

// toolSession returns the live session that approved a tool's request or
// token, which must be the same person's.
func (s *Server) toolSession(ctx context.Context, req oauth2.Requester) (*store.Session, error) {
	if req.GetClient().GetID() != api.PersonClientID {
		return nil, errNotTool
	}
	return s.boundSession(ctx, req)
}

// boundSession returns the live session that a request or token is bound
// to, which must be the same person's.
func (s *Server) boundSession(ctx context.Context, req oauth2.Requester) (*store.Session, error) {
	ds, ok := req.GetSession().(*oauth2.DefaultSession)
	if !ok || ds.Subject == "" {
		return nil, errNotTool
	}
	hash, _ := ds.Extra[toolSessionKey].(string)
	if hash == "" {
		return nil, errNotTool
	}
	o := s.cfg.OIDC
	sess, err := s.store.SessionByHash(ctx, hash, o.SessionIdle.D(), o.SessionLifetime.D())
	if err == nil && sess.Principal != ds.Subject {
		err = errNotTool
	}
	return sess, err
}

// isStaff is what a session's groups allow, as identify finds it.
func (s *Server) isStaff(sess *store.Session) bool {
	return slices.ContainsFunc(sess.Groups, func(g string) bool { return slices.Contains(s.cfg.OIDC.StaffGroups, g) })
}

// personFromToken finds the person whose tool sent a request, or answers the
// request and returns false. A host's token is not one.
func (s *Server) personFromToken(w http.ResponseWriter, r *http.Request, q *request) bool {
	scheme, tok, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	err := error(oauth2.ErrRequestUnauthorized)
	var req oauth2.AccessRequester
	if strings.EqualFold(scheme, "Bearer") && tok != "" {
		_, req, err = s.oauth.IntrospectToken(r.Context(), tok, oauth2.AccessToken, &oauth2.DefaultSession{}, api.ScopePerson)
	}
	var sess *store.Session
	if err == nil {
		sess, err = s.toolSession(r.Context(), req)
	}
	known, isKnown := errors.AsType[*oauth2.RFC6749Error](err)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, errNotTool), isKnown && known.StatusCode() < http.StatusInternalServerError:
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		apiError(w, http.StatusUnauthorized, errInvalidToken, "the token has expired or no longer works; log in again")
		return false
	case err != nil:
		s.apiFail(w, r, err)
		return false
	}
	q.session, q.staff = sess, s.isStaff(sess)
	return true
}

// tokenGuard is guard for a route that people read with a token. Its rule is
// one of signedIn, ownerOrStaff and staffOnly.
func (s *Server) tokenGuard(rt route) http.HandlerFunc {
	rule := rt.access &^ byToken
	return func(w http.ResponseWriter, r *http.Request) {
		q := &request{peer: s.clientIP(r)}
		if !s.personFromToken(w, r, q) {
			return
		}
		if rule == staffOnly && !q.staff {
			s.refused(r, q.actor(), store.AccessRefused, "", "staff_only", "Only staff can do this.")
			apiError(w, http.StatusForbidden, "staff_only", "only staff can do this")
			return
		}
		if id := r.PathValue("id"); rule == ownerOrStaff || id != "" {
			h, err := s.personMachine(r, q, id)
			if errors.Is(err, store.ErrNotFound) {
				apiError(w, http.StatusNotFound, "not_found", "there is no such machine, or it belongs to someone else")
				return
			}
			if err != nil {
				s.apiFail(w, r, err)
				return
			}
			q.host = h
		}
		rt.handler(w, r, q)
	}
}

// personMachine is the machine with id if q may read it, as its owner or as
// staff, or ErrNotFound. Somebody else's is noted as refused.
func (s *Server) personMachine(r *http.Request, q *request, id string) (*store.Host, error) {
	h, err := s.store.Host(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if !q.staff && h.Owner != q.session.Principal {
		s.refused(r, q.actor(), store.AccessRefused, h.ID, "not_owner", "The machine belongs to someone else.")
		return nil, store.ErrNotFound
	}
	return h, nil
}

// webToolInfo is a tool's request, for the person who may approve it.
type webToolInfo struct {
	Code      string    `json:"code"`
	SourceIP  string    `json:"source_ip"`
	SameIP    bool      `json:"same_ip"` // as the person's
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	// State is "open", "expired", "approved" or "refused".
	State string `json:"state"`
	// Staff says that the tool would see every machine.
	Staff bool `json:"staff"`
}

// toolLogin finds the tool's request with the code in the path, or answers.
func (s *Server) toolLogin(w http.ResponseWriter, r *http.Request, q *request) *webToolInfo {
	if !s.codeLimit.allow(q.session.Principal) || !s.codeLimit.allow(s.clientIP(r)) {
		s.refused(r, q.actor(), store.AccessRefused, "", "too_many_codes", "Too many codes were tried.")
		webError(w, http.StatusTooManyRequests, "busy", "Too many codes were tried. Wait a minute.")
		return nil
	}
	code := secret.NormalizeUserCode(r.PathValue("code"))
	if code == "" {
		webError(w, http.StatusNotFound, "bad_code", "A code has eight letters, like BCDF-GHJK.")
		return nil
	}
	signature, err := s.oauth.codes.RFC8628UserCodeSignature(r.Context(), code)
	var l *store.ToolLogin
	if err == nil {
		l, err = s.store.ToolLoginByUserCode(r.Context(), signature)
	}
	if errors.Is(err, store.ErrNotFound) {
		webError(w, http.StatusNotFound, "not_found", "No command-line tool is showing the code "+code+". Codes expire; check the code that the tool shows.")
		return nil
	}
	if err != nil {
		s.webFail(w, r, err)
		return nil
	}
	out := &webToolInfo{Code: code, SourceIP: l.SourceIP, SameIP: l.SourceIP == s.clientIP(r), CreatedAt: l.CreatedAt, ExpiresAt: l.ExpiresAt,
		State: "open", Staff: q.staff}
	switch {
	case l.Status == oauth2.DeviceAuthorizeStatusApproved:
		out.State = "approved"
	case l.Status == oauth2.DeviceAuthorizeStatusDenied:
		out.State = "refused"
	case !l.Open(time.Now()):
		out.State = "expired"
	}
	return out
}

func (s *Server) webToolLogin(w http.ResponseWriter, r *http.Request, q *request) {
	if l := s.toolLogin(w, r, q); l != nil {
		writeJSON(w, http.StatusOK, l)
	}
}

func (s *Server) webDecideToolLogin(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Accept bool `json:"accept"`
	}
	if !webRead(w, r, &in) {
		return
	}
	l := s.toolLogin(w, r, q)
	if l == nil {
		return
	}
	if l.State != "open" {
		webError(w, http.StatusConflict, "closed", "This request is no longer open. Start again in the tool.")
		return
	}
	err := s.answerTool(r.Context(), q, l, in.Accept)
	switch {
	case notOpen(err):
		webError(w, http.StatusConflict, "closed", "This request is no longer open. Start again in the tool.")
		return
	case err != nil:
		s.webFail(w, r, err)
		return
	}
	state := "refused"
	if in.Accept {
		state = "approved"
		s.log.Info("a command-line tool was approved", "by", q.session.Principal, "from", l.SourceIP)
	}
	writeJSON(w, http.StatusOK, map[string]string{"state": state})
}

// answerTool records a person's answer to a tool's request, with the audit
// entry. An approval binds the request to the person's session.
func (s *Server) answerTool(ctx context.Context, q *request, l *webToolInfo, accept bool) error {
	form := url.Values{"user_code": {l.Code}}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.PublicURL+toolPage, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	a := q.actor()
	return s.store.InTx(ctx, func(ctx context.Context) error {
		who := &oauth2.DefaultSession{Subject: a.Principal, UserCodeBindingSubject: a.Principal}
		req, err := s.oauth.NewRFC8628UserAuthorizeRequest(ctx, r, who)
		if err != nil {
			return err
		}
		if req.GetClient().GetID() != api.PersonClientID {
			return errNotTool // never: the code was found as a tool's
		}
		answered := &oauth2.DefaultSession{Subject: a.Principal, UserCodeBindingSubject: a.Principal,
			Extra: map[string]any{toolSessionKey: store.SessionHash(q.sessionID)}}
		for _, t := range []oauth2.TokenType{oauth2.DeviceCode, oauth2.UserCode} {
			answered.SetExpiresAt(t, req.GetSession().GetExpiresAt(t))
		}
		event := store.ToolRefused
		if accept {
			event = store.ToolApproved
			req.SetSession(answered)
			store.ApproveTool(req)
		} else {
			req.SetStatus(oauth2.DeviceAuthorizeStatusDenied)
		}
		if err := s.store.Audit(ctx, a, event, "", "The tool asked from "+l.SourceIP+".",
			store.Fields{"Address": l.SourceIP, "Staff": q.staff}); err != nil {
			return err
		}
		_, err = s.oauth.NewRFC8628UserAuthorizeResponse(ctx, req, answered)
		return err
	})
}
