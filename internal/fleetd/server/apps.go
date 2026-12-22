package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"authelia.com/provider/oauth2"
	"authelia.com/provider/oauth2/handler/cimd"
	"github.com/hashicorp/go-retryablehttp"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// Apps such as Claude read what a person may see at mcpPath. An app is an
// OAuth client named by the URL of its metadata (a Client ID Metadata
// Document), which the service fetches. It asks with the authorization code
// grant and PKCE; the person signs in and allows it on connectPage. The
// approval is a grant of its own (store.AppGrant), apart from the browser
// session: signing out does not end it. It ends after FLEETD_MCP_APP_IDLE
// without use, FLEETD_MCP_APP_LIFETIME after the approval, or when the person
// or staff revoke it. Its tokens are good at mcpPath only.

const (
	mcpPath          = "/mcp"
	resourceMetaPath = "/.well-known/oauth-protected-resource" + mcpPath
	authorizePath    = "/oauth/authorize"
	connectPage      = "/connect"

	// offlineScope may be asked for, and changes nothing: an app's refresh
	// tokens last as long as its grant.
	offlineScope = "offline_access"

	appRequestLife  = 10 * time.Minute
	maxAppRequests  = 1000
	maxAppDocuments = 256
)

// appScopes are those an app may ask for. Taking one away ends the grants
// that hold it.
var appScopes = []string{api.ScopePerson, offlineScope}

func (s *Server) mcpResource() string { return s.cfg.PublicURL + mcpPath }

// app is the client that an app's metadata describes, with what the service
// adds: its scopes, the one resource it may have tokens for, and how long they
// last.
type app struct {
	*cimd.Client
	refreshLife time.Duration
}

// GetAllowOnlineRefreshTokens lets an app refresh without offlineScope.
func (*app) GetAllowOnlineRefreshTokens() bool { return true }

// GetRequestedAudienceImplicit and GetRequestedResourceImplicit make a request
// that names no resource ask for mcpPath.
func (*app) GetRequestedAudienceImplicit() bool { return false }
func (*app) GetRequestedResourceImplicit() bool { return true }

func (a *app) GetEffectiveLifespan(_ oauth2.GrantType, t oauth2.TokenType, fallback time.Duration) time.Duration {
	switch t {
	case oauth2.AccessToken:
		return api.PersonTokenLife
	case oauth2.RefreshToken:
		return a.refreshLife
	}
	return fallback
}

// appStrategy builds an app's client from its metadata.
type appStrategy struct{ s *Server }

func (st appStrategy) NewClient(ctx context.Context, record *oauth2.ClientIDMetadataDocumentRecord) (oauth2.Client, error) {
	c, err := cimd.DefaultClientStrategy{}.NewClient(ctx, record)
	if err != nil {
		return nil, err
	}
	cc, ok := c.(*cimd.Client)
	if !ok {
		return nil, oauth2.ErrServerError.WithDebugf("unexpected client type %T", c)
	}
	cc.Scopes = slices.Clone(appScopes)
	cc.Resource = []string{st.s.mcpResource()}
	cc.Audience = nil
	m := st.s.cfg.MCP
	return &app{Client: cc, refreshLife: min(m.AppIdle.D(), m.AppLifetime.D())}, nil
}

// appDocuments keeps the apps' metadata in memory, at most maxAppDocuments.
type appDocuments struct {
	mu    sync.Mutex
	byID  map[string]*oauth2.ClientIDMetadataDocumentRecord
	store *store.Store
}

var _ oauth2.ClientIDMetadataDocumentStorage = (*appDocuments)(nil)

func (d *appDocuments) GetClientIDMetadataDocument(_ context.Context, id string) (*oauth2.ClientIDMetadataDocumentRecord, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r := d.byID[id]; r != nil {
		return r, nil
	}
	return nil, oauth2.ErrNotFound
}

func (d *appDocuments) SetClientIDMetadataDocument(_ context.Context, r *oauth2.ClientIDMetadataDocumentRecord) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.byID[r.ID]; !ok && len(d.byID) >= maxAppDocuments {
		now := time.Now()
		var oldest string
		for id, o := range d.byID {
			if o.ExpiresAt.Before(now) {
				oldest = id
				break
			}
			if oldest == "" || o.FetchedAt.Before(d.byID[oldest].FetchedAt) {
				oldest = id
			}
		}
		delete(d.byID, oldest)
	}
	d.byID[r.ID] = r
	return nil
}

func (d *appDocuments) DeleteClientIDMetadataDocument(_ context.Context, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.byID, id)
	return nil
}

func (d *appDocuments) DeleteExpiredClientIDMetadataDocuments(_ context.Context, before time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, r := range d.byID {
		if r.ExpiresAt.Before(before) {
			delete(d.byID, id)
		}
	}
	return nil
}

// RevokeClientIDMetadataDocumentRefreshTokens is called when the metadata at
// id names another client: every token of the app ends.
func (d *appDocuments) RevokeClientIDMetadataDocumentRefreshTokens(ctx context.Context, id string) error {
	return d.store.OAuth().RevokeApp(ctx, id)
}

func (d *appDocuments) CountClientIDMetadataDocuments(_ context.Context, domain string) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, r := range d.byID {
		if r.Domain == domain {
			n++
		}
	}
	return n, nil
}

// appFetcher fetches apps' metadata. It connects to public addresses only and
// follows no redirects.
func (s *Server) appFetcher() *retryablehttp.Client {
	if s.appFetch != nil {
		return &retryablehttp.Client{HTTPClient: s.appFetch, RetryMax: 0, CheckRetry: retryablehttp.DefaultRetryPolicy,
			Backoff: retryablehttp.DefaultBackoff, ErrorHandler: retryablehttp.PassthroughErrorHandler}
	}
	return oauth2.NewSpecialUseAddressGuardedHTTPClient()
}

// useApps sets up the OAuth library for apps.
func (s *Server) useApps(cfg *oauth2.Config) error {
	cfg.EndpointURLs.Authorization = s.cfg.PublicURL + authorizePath
	cfg.EnforcePKCE = true
	cfg.ClientIDMetadataDocumentAllowedDomainSuffixes = s.cfg.MCP.ClientDomains
	cfg.ClientIDMetadataDocumentReservedIdentifiers = []string{s.mcpResource()}
	cfg.AuthorizeErrorRedirectPolicy = afterAnswer{}
	resolver, err := cimd.NewResolver(cimd.Config{
		Storage:                  &appDocuments{byID: map[string]*oauth2.ClientIDMetadataDocumentRecord{}, store: s.store},
		HTTPClient:               s.appFetcher(),
		ValidatorConfig:          cfg,
		Strategy:                 appStrategy{s},
		Scopes:                   appScopes,
		GrantTypes:               []string{api.GrantAuthorizationCode, api.GrantRefreshToken},
		TokenEndpointAuthMethods: []string{"none"},
	})
	if err != nil {
		return err
	}
	cfg.ClientIDMetadataDocumentResolver = resolver
	return nil
}

// answeredKey marks the context of an error that answers a person's
// refusal.
type answeredKey struct{}

// afterAnswer sends the browser back to an app with an error only once the
// person has signed in and refused it on connectPage, where its name and the
// host it returns to are shown. Before that, the error is shown on
// connectPage, as anyone may publish an app's redirect_uris.
type afterAnswer struct{}

func (afterAnswer) TrustAuthorizeErrorRedirectURI(ctx context.Context, r oauth2.AuthorizeRequester, err error) bool {
	if answered, _ := ctx.Value(answeredKey{}).(bool); answered {
		return true
	}
	return oauth2.DefaultAuthorizeErrorRedirectPolicy{}.TrustAuthorizeErrorRedirectURI(ctx, r, err)
}

// protectedResource serves what RFC 9728 asks for, for mcpPath.
func (s *Server) protectedResource(w http.ResponseWriter, _ *http.Request, _ *request) {
	writeJSON(w, http.StatusOK, struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		Scopes               []string `json:"scopes_supported"`
		BearerMethods        []string `json:"bearer_methods_supported"`
		Name                 string   `json:"resource_name"`
	}{s.mcpResource(), []string{s.cfg.PublicURL}, []string{api.ScopePerson}, []string{"header"}, "HTC Fleet"})
}

// appRequest is an app's request that waits for a person's answer.
type appRequest struct {
	form      url.Values
	client    string
	name      string
	redirect  string // the host it goes back to
	peer      string
	created   time.Time
	answering bool // while a person's answer is recorded
}

// appRequests are the open requests, by the hash of their id.
type appRequests struct {
	mu   sync.Mutex
	open map[string]*appRequest
}

func (a *appRequests) add(r *appRequest) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.open == nil {
		a.open = map[string]*appRequest{}
	}
	var oldest string
	for k, o := range a.open {
		if time.Since(o.created) > appRequestLife {
			delete(a.open, k)
		} else if oldest == "" || o.created.Before(a.open[oldest].created) {
			oldest = k
		}
	}
	if len(a.open) >= maxAppRequests {
		delete(a.open, oldest)
	}
	id := secret.New()
	a.open[secret.Hash(id)] = r
	return id
}

// lookup is the open request with id, or nil. The caller holds mu.
func (a *appRequests) lookup(id string) *appRequest {
	k := secret.Hash(id)
	r := a.open[k]
	if r != nil && time.Since(r.created) > appRequestLife {
		delete(a.open, k)
		return nil
	}
	return r
}

// get returns the open request with id, or nil.
func (a *appRequests) get(id string) *appRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lookup(id)
}

// claim returns the open request with id for one answer at a time, or busy
// if another answer is being recorded. settle ends the claim.
func (a *appRequests) claim(id string) (r *appRequest, busy bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r = a.lookup(id); r == nil || r.answering {
		return nil, r != nil
	}
	r.answering = true
	return r, false
}

// settle ends a claim. An answered request is removed; one whose answer
// could not be recorded stays open.
func (a *appRequests) settle(id string, answered bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := secret.Hash(id)
	if answered {
		delete(a.open, k)
	} else if r := a.open[k]; r != nil {
		r.answering = false
	}
}

// headerOnly records where the library sends a browser.
type headerOnly struct {
	h      http.Header
	status int
}

func newHeaderOnly() *headerOnly                  { return &headerOnly{h: http.Header{}} }
func (h *headerOnly) Header() http.Header         { return h.h }
func (h *headerOnly) Write(b []byte) (int, error) { return len(b), nil }
func (h *headerOnly) WriteHeader(status int)      { h.status = status }
func (h *headerOnly) location() string            { return h.h.Get("Location") }
func (h *headerOnly) redirects() bool             { return h.location() != "" && h.status/100 == 3 }

// Errors that connectPage explains. It shows a fixed text for each.
const (
	connectUnavailable = "unavailable" // the service could not check the request
	connectPKCE        = "pkce"        // no PKCE, or not S256
	connectApp         = "app"         // the app's description could not be used
	connectRequest     = "request"     // anything else, such as a return address not in the description
)

func connectError(code string) string {
	return connectPage + "?" + url.Values{"error": {code}}.Encode()
}

// connectCode is the code of connectPage for an error.
func connectCode(r *http.Request, known *oauth2.RFC6749Error) string {
	q := r.URL.Query()
	switch {
	case known.StatusCode() >= http.StatusInternalServerError:
		return connectUnavailable
	case q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256":
		return connectPKCE
	case known.ErrorField == errInvalidClient:
		return connectApp
	}
	return connectRequest
}

func requestedOffline(ar oauth2.Requester) bool { return ar.GetRequestedScopes().Has(offlineScope) }

func isApp(c oauth2.Client) bool { return c != nil && store.IsApp(c.GetID()) }

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// clientName is the name in an app's metadata, or the host of its URL.
func clientName(c oauth2.Client) string {
	if a, ok := c.(*app); ok && strings.TrimSpace(a.ClientName) != "" {
		return strings.TrimSpace(a.ClientName)
	}
	return hostOf(c.GetID())
}

// oauthAuthorize is the authorization endpoint. A request that the library
// accepts waits on connectPage for the person's answer.
func (s *Server) oauthAuthorize(w http.ResponseWriter, r *http.Request, _ *request) {
	ip := s.clientIP(r)
	if s.failLimit.blocked(ip) || !s.loginLimit.allow(ip) {
		tooFast(w, "too many requests from this network")
		return
	}
	ctx := r.Context()
	ar, err := s.oauth.NewAuthorizeRequest(ctx, r)
	if err == nil {
		err = appRequestProblem(ar)
	}
	if err != nil {
		s.authorizeFail(w, r, ar, err)
		return
	}
	id := s.apps.add(&appRequest{form: ar.GetRequestForm(), client: ar.GetClient().GetID(), name: clientName(ar.GetClient()),
		redirect: hostOf(ar.GetRedirectURI().String()), peer: ip, created: time.Now()})
	http.Redirect(w, r, connectPage+"?"+url.Values{"request": {id}}.Encode(), http.StatusFound)
}

// appRequestProblem is what the service refuses in a request that the
// library accepts.
func appRequestProblem(ar oauth2.AuthorizeRequester) error {
	f := ar.GetRequestForm()
	switch {
	case !isApp(ar.GetClient()):
		return oauth2.ErrInvalidClient.WithHint("Only apps named by the URL of their metadata may ask here.")
	case !ar.GetResponseTypes().ExactOne("code"):
		return oauth2.ErrUnsupportedResponseType.WithHint("The response_type must be 'code'.")
	case f.Get("code_challenge") == "" || f.Get("code_challenge_method") != "S256":
		return oauth2.ErrInvalidRequest.WithHint("PKCE with the S256 method is required.")
	}
	return nil
}

// authorizeFail sends the browser back to the app with the error if the
// library trusts where that is, or else to connectPage.
func (s *Server) authorizeFail(w http.ResponseWriter, r *http.Request, ar oauth2.AuthorizeRequester, err error) {
	known := oauth2.ErrorToRFC6749Error(err)
	client := ""
	if ar != nil && ar.GetClient() != nil {
		client = ar.GetClient().GetID()
	} else {
		client = r.URL.Query().Get("client_id")
	}
	if known.StatusCode() >= http.StatusInternalServerError {
		s.log.Warn("an app's request could not be handled", "client", client, "error", oauth2.ErrorToDebugRFC6749Error(err))
		http.Redirect(w, r, connectError(connectUnavailable), http.StatusFound)
		return
	}
	s.failLimit.allow(s.clientIP(r))
	s.log.Info("refused an app's request", "client", client, "error", known.ErrorField, "detail", oauth2.ErrorToDebugRFC6749Error(err))
	if ar != nil {
		h := newHeaderOnly()
		s.oauth.WriteAuthorizeError(r.Context(), h, ar, err)
		if h.redirects() {
			http.Redirect(w, r, h.location(), http.StatusSeeOther)
			return
		}
	}
	http.Redirect(w, r, connectError(connectCode(r, known)), http.StatusFound)
}

// webAppInfo is an app's request, for the person who may allow it.
type webAppInfo struct {
	Name         string    `json:"name"`
	ClientID     string    `json:"client_id"`
	ClientHost   string    `json:"client_host"`
	RedirectHost string    `json:"redirect_host"`
	SourceIP     string    `json:"source_ip"`
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	// Staff says that the app would see every machine.
	Staff bool `json:"staff"`
	// The app's access would end this long after its last use, or after the
	// approval, in seconds.
	IdleSeconds     int64 `json:"idle_seconds"`
	LifetimeSeconds int64 `json:"lifetime_seconds"`
}

// appLimit limits how often a person and an address look for requests, or
// answers and returns false.
func (s *Server) appLimit(w http.ResponseWriter, r *http.Request, q *request) bool {
	if !s.codeLimit.allow(q.session.Principal) || !s.codeLimit.allow(s.clientIP(r)) {
		s.refused(r, q.actor(), store.AccessRefused, "", "too_many_codes", "Too many codes were tried.")
		webError(w, http.StatusTooManyRequests, "busy", "Too many requests. Wait a minute.")
		return false
	}
	return true
}

func noAppRequest(w http.ResponseWriter) {
	webError(w, http.StatusNotFound, "not_found", "This request has expired or was answered. Connect again from the app.")
}

func (s *Server) webAppLogin(w http.ResponseWriter, r *http.Request, q *request) {
	if !s.appLimit(w, r, q) {
		return
	}
	a := s.apps.get(r.PathValue("id"))
	if a == nil {
		noAppRequest(w)
		return
	}
	writeJSON(w, http.StatusOK, webAppInfo{Name: a.name, ClientID: a.client, ClientHost: hostOf(a.client), RedirectHost: a.redirect,
		SourceIP: a.peer, CreatedAt: a.created, ExpiresAt: a.created.Add(appRequestLife), Staff: q.staff,
		IdleSeconds: int64(s.cfg.MCP.AppIdle.D() / time.Second), LifetimeSeconds: int64(s.cfg.MCP.AppLifetime.D() / time.Second)})
}

func (s *Server) webDecideAppLogin(w http.ResponseWriter, r *http.Request, q *request) {
	var in struct {
		Accept bool `json:"accept"`
	}
	if !webRead(w, r, &in) || !s.appLimit(w, r, q) {
		return
	}
	id := r.PathValue("id")
	a, busy := s.apps.claim(id)
	switch {
	case busy:
		webError(w, http.StatusConflict, "busy", "This request is being answered.")
		return
	case a == nil:
		noAppRequest(w)
		return
	}
	location, err := s.answerApp(r.Context(), q, a, in.Accept)
	// A request whose answer could not be recorded stays open until it
	// expires, to be answered again.
	s.apps.settle(id, err == nil)
	switch {
	case err != nil && oauth2.ErrorToRFC6749Error(err).StatusCode() >= http.StatusInternalServerError:
		s.webFail(w, r, err)
		return
	case err != nil:
		s.log.Info("an app's request could not be answered", "client", a.client, "detail", oauth2.ErrorToDebugRFC6749Error(err))
		webError(w, http.StatusConflict, "closed", "The app's request could not be checked. Try again, or connect again from the app.")
		return
	}
	state := "refused"
	if in.Accept {
		state = "approved"
		s.log.Info("an app was allowed", "by", q.session.Principal, "client", a.client)
	}
	writeJSON(w, http.StatusOK, map[string]string{"state": state, "redirect": location})
}

// answerApp records a person's answer to an app's request, with the audit
// entry, and returns where the browser goes next. An approval records the
// grant, with the groups that the person's session had.
func (s *Server) answerApp(ctx context.Context, q *request, a *appRequest, accept bool) (string, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.PublicURL+authorizePath+"?"+a.form.Encode(), nil)
	if err != nil {
		return "", err
	}
	ar, err := s.oauth.NewAuthorizeRequest(ctx, r)
	if err == nil {
		err = appRequestProblem(ar)
	}
	if err == nil && ar.GetClient().GetID() != a.client {
		err = oauth2.ErrInvalidClient // never: the form names it
	}
	if err != nil {
		return "", err
	}
	actor := q.actor()
	text := a.name + " (" + a.client + ") asked from " + a.peer + "."
	fields := store.Fields{"Client": a.client, "Address": a.peer, "Staff": q.staff}
	h := newHeaderOnly()
	if !accept {
		if err := s.store.Audit(ctx, actor, store.AppRefused, "", text, fields); err != nil {
			return "", err
		}
		s.oauth.WriteAuthorizeError(context.WithValue(ctx, answeredKey{}, true), h, ar, oauth2.ErrAccessDenied.WithHint("The person did not allow the app."))
		return h.location(), nil
	}
	session := &oauth2.DefaultSession{Subject: actor.Principal}
	ar.GrantScope(api.ScopePerson)
	if requestedOffline(ar) {
		ar.GrantScope(offlineScope)
	}
	ar.GrantResource(s.mcpResource())
	var resp oauth2.AuthorizeResponder
	err = s.store.InTx(ctx, func(ctx context.Context) error {
		var err error
		if resp, err = s.oauth.NewAuthorizeResponse(ctx, ar, session); err != nil {
			return err
		}
		g := &store.AppGrant{RequestID: ar.GetID(), Principal: actor.Principal, Name: q.session.Name, ClientID: a.client, AppName: a.name,
			Groups: q.session.Groups, GroupsAt: q.session.CreatedAt}
		if err := s.store.AddAppGrant(ctx, g, s.cfg.MCP.AppLifetime.D()); err != nil {
			return err
		}
		return s.store.Audit(ctx, actor, store.AppApproved, "", text, fields)
	})
	if err != nil {
		return "", err
	}
	s.oauth.WriteAuthorizeResponse(ctx, h, ar, resp)
	return h.location(), nil
}

// fromApp reports whether a request to the token endpoint names an app.
func (s *Server) fromApp(r *http.Request) bool {
	return s.cfg.MCP.Enabled && store.IsApp(r.PostForm.Get("client_id")) && r.PostForm.Get("client_assertion") == ""
}

// appToken is the token endpoint for apps.
func (s *Server) appToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	req, err := s.oauth.NewAccessRequest(ctx, r, &oauth2.DefaultSession{})
	code := false
	if err == nil {
		code = req.GetGrantTypes().ExactOne(api.GrantAuthorizationCode)
		if !isApp(req.GetClient()) || !code && !req.GetGrantTypes().ExactOne(api.GrantRefreshToken) {
			err = refuse(http.StatusBadRequest, errUnauthorizedClient, "an app may use the authorization code and refresh token grants only")
		}
	}
	var g *store.AppGrant
	if err == nil {
		// The library holds an app to the one resource it may have, mcpPath,
		// which it grants once the token is made.
		g, err = s.appGrant(ctx, req)
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, errNotTool) {
			err = refuse(http.StatusBadRequest, errInvalidGrant, "the app's access has ended; connect again")
		}
	}
	var resp oauth2.AccessResponder
	if err == nil {
		err = s.store.InTx(ctx, func(ctx context.Context) error {
			var err error
			if resp, err = s.oauth.NewAccessResponse(ctx, req); err != nil || !code {
				return err
			}
			a := store.Actor{Principal: g.Principal, Name: g.Name, Peer: s.clientIP(r)}
			return s.store.Audit(ctx, a, store.AppToken, "", "", store.Fields{"Client": req.GetClient().GetID(),
				"Expires": req.GetSession().GetExpiresAt(oauth2.AccessToken)})
		})
	}
	if err != nil {
		s.toolFail(w, r, err)
		return
	}
	s.oauth.WriteAccessResponse(ctx, w, req, resp)
}

// appGrant returns the live grant of an app's request or token, and notes
// its use.
func (s *Server) appGrant(ctx context.Context, req oauth2.Requester) (*store.AppGrant, error) {
	ds, ok := req.GetSession().(*oauth2.DefaultSession)
	if !isApp(req.GetClient()) || !ok || ds.Subject == "" {
		return nil, errNotTool
	}
	g, err := s.store.UseAppGrant(ctx, req.GetID(), s.cfg.MCP.AppIdle.D())
	if err == nil && (g.Principal != ds.Subject || g.ClientID != req.GetClient().GetID()) {
		err = errNotTool
	}
	return g, err
}

// appSession is the person whose grant a token for mcpPath is of, as a
// session: the name and groups of their approval or later sign-in. Staff
// rights last at most FLEETD_SESSION_LIFETIME after that sign-in, as in the
// browser.
func (s *Server) appSession(ctx context.Context, req oauth2.Requester) (*store.Session, bool, error) {
	if !req.GetGrantedResource().Has(s.mcpResource()) {
		return nil, false, errNotTool
	}
	g, err := s.appGrant(ctx, req)
	if err != nil {
		return nil, false, err
	}
	sess := &store.Session{Principal: g.Principal, Name: g.Name, Groups: g.Groups, CreatedAt: g.GroupsAt}
	return sess, s.grantStaff(g), nil
}

// grantStaff reports whether a grant reads as staff: its groups say so, and
// they are no older than a session may be.
func (s *Server) grantStaff(g *store.AppGrant) bool {
	return time.Since(g.GroupsAt) <= s.cfg.OIDC.SessionLifetime.D() &&
		slices.ContainsFunc(g.Groups, func(x string) bool { return slices.Contains(s.cfg.OIDC.StaffGroups, x) })
}

// mcpChallenge answers a request to mcpPath without a good token, saying
// where to get one (RFC 9728).
func (s *Server) mcpChallenge(w http.ResponseWriter, presented bool) {
	v := `Bearer resource_metadata="` + s.cfg.PublicURL + resourceMetaPath + `", scope="` + api.ScopePerson + `"`
	if presented {
		v += `, error="invalid_token"`
	}
	w.Header().Set("WWW-Authenticate", v)
	apiError(w, http.StatusUnauthorized, errInvalidToken, "connect the app to this service again")
}

// appFromToken finds the person whose app sent a request, or answers the
// request and returns false. A host's or a tool's token is not an app's.
func (s *Server) appFromToken(w http.ResponseWriter, r *http.Request, q *request) bool {
	scheme, tok, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	presented := strings.EqualFold(scheme, "Bearer") && tok != ""
	if !presented {
		s.mcpChallenge(w, false)
		return false
	}
	req, err := s.accessToken(r.Context(), tok, api.ScopePerson)
	var sess *store.Session
	var staff bool
	if err == nil {
		sess, staff, err = s.appSession(r.Context(), req)
	}
	known, isKnown := errors.AsType[*oauth2.RFC6749Error](err)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, errNotTool), isKnown && known.StatusCode() < http.StatusInternalServerError:
		s.mcpChallenge(w, true)
		return false
	case err != nil:
		s.apiFail(w, r, err)
		return false
	}
	q.session, q.staff, q.app = sess, staff, req.GetClient().GetID()
	return true
}

// mcpGuard is guard for mcpPath.
func (s *Server) mcpGuard(rt route) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := &request{peer: s.clientIP(r)}
		if !s.appFromToken(w, r, q) {
			return
		}
		if !s.mcpLimit.allow(q.session.Principal) {
			tooFast(w, "too many requests; wait a minute")
			return
		}
		rt.handler(w, r, q)
	}
}

// webAppGrant is an app's access, as the person or staff see it.
type webAppGrant struct {
	ID         string    `json:"id"`
	App        string    `json:"app"`
	ClientID   string    `json:"client_id"`
	ClientHost string    `json:"client_host"`
	Person     webPerson `json:"person"`
	ApprovedAt time.Time `json:"approved_at"`
	UsedAt     time.Time `json:"used_at"`
	EndsAt     time.Time `json:"ends_at"` // unless it is used again sooner
	Staff      bool      `json:"staff"`   // it sees every machine
}

// webAppGrants lists the person's connected apps, or everybody's for staff
// who ask with everyone=true.
func (s *Server) webAppGrants(w http.ResponseWriter, r *http.Request, q *request) {
	owner := q.session.Principal
	if r.URL.Query().Get("everyone") == "true" {
		if !q.staff {
			webError(w, http.StatusForbidden, "staff_only", "Only staff can see everyone's apps.")
			return
		}
		owner = ""
	}
	idle := s.cfg.MCP.AppIdle.D()
	grants, err := s.store.AppGrants(r.Context(), owner, idle)
	var who people
	if err == nil {
		principals := []string{}
		for _, g := range grants {
			principals = append(principals, g.Principal)
		}
		who, err = s.people(r.Context(), principals...)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	out := []webAppGrant{}
	for _, g := range grants {
		out = append(out, webAppGrant{ID: g.ID, App: g.AppName, ClientID: g.ClientID, ClientHost: hostOf(g.ClientID),
			Person: who.show(q, g.Principal, g.Name), ApprovedAt: g.CreatedAt, UsedAt: g.UsedAt, EndsAt: g.Ends(idle), Staff: s.grantStaff(g)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"apps": out})
}

// webRevokeAppGrant ends an app's access at once: the person's own, or
// anybody's for staff.
func (s *Server) webRevokeAppGrant(w http.ResponseWriter, r *http.Request, q *request) {
	owner := q.session.Principal
	if q.staff {
		owner = ""
	}
	g, err := s.store.RevokeAppGrant(r.Context(), q.actor(), r.PathValue("id"), owner)
	if errors.Is(err, store.ErrNotFound) {
		webError(w, http.StatusNotFound, "not_found", "That app is no longer connected. Reload the page.")
		return
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	s.log.Info("an app's access was ended", "client", g.ClientID, "of", g.Principal, "by", q.session.Principal)
	writeJSON(w, http.StatusOK, struct{}{})
}
