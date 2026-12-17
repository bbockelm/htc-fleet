package fleettest

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"time"

	"authelia.com/provider/jose"
	"authelia.com/provider/oauth2"
	"authelia.com/provider/oauth2/compose"
	"authelia.com/provider/oauth2/storage"
	"authelia.com/provider/oauth2/token/jwt"

	"github.com/bbockelm/htc-fleet/api"
)

// The endpoints, below a prefix that a host must take from the metadata.
const (
	tokenPath    = "/token"
	registerPath = "/register"
	devicePath   = "/device_authorization"
)

var errRevoked = &oauth2.RFC6749Error{ErrorField: api.ErrHostRevoked, DescriptionField: "This machine was revoked.", CodeField: http.StatusForbidden}

// provider is an OAuth 2.0 server whose clients are the hosts.
type provider struct {
	oauth2.Provider
	cfg      *oauth2.Config
	store    *storage.MemoryStore
	strategy *compose.CommonStrategy
}

// assertions makes the library take signatures of ML-DSA-87, and no others.
type assertions struct{ jwt.Strategy }

func (a assertions) Decode(ctx context.Context, token string, opts ...jwt.StrategyOpt) (*jwt.Token, error) {
	return a.Strategy.Decode(ctx, token, append(slices.Clone(opts), jwt.WithSigAlgorithm(jose.ML_DSA_87))...)
}

// noFetcher stands in for what gets keys from a client's jwks_uri. The
// library's own has goroutines that do not end.
type noFetcher struct{}

func (noFetcher) Resolve(context.Context, string, bool) (*jose.JSONWebKeySet, error) {
	return nil, errors.New("hosts have no jwks_uri")
}

func newProvider(issuer string) *provider {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	p := &provider{store: storage.NewMemoryStore(), cfg: &oauth2.Config{
		Issuer: issuer, GlobalSecret: secret,
		EndpointURLs:                         oauth2.EndpointURLs{Token: issuer + "/oauth" + tokenPath, DeviceAuthorization: issuer + "/oauth" + devicePath},
		ClientAssertionSigningAlgValues:      []string{api.AssertionAlg},
		JWKSFetcherStrategy:                  noFetcher{},
		AccessTokenLifespan:                  10 * time.Minute,
		RFC8628UserVerificationURL:           issuer + "/authorize",
		RFC8628EnableVerificationURIComplete: true,
	}}
	p.cfg.JWTStrategy = assertions{&jwt.DefaultStrategy{Config: p.cfg}}
	p.strategy = &compose.CommonStrategy{CoreStrategy: compose.NewOAuth2HMACStrategy(p.cfg)}
	p.Provider = compose.Compose(p.cfg, p.store, p.strategy,
		compose.OAuth2ClientCredentialsGrantFactory, compose.OAuth2TokenIntrospectionFactory,
		compose.RFC8628DeviceAuthorizeFactory, compose.RFC8628UserAuthorizeFactory, compose.RFC8628DeviceAuthorizeTokenFactory)
	return p
}

// add makes a key a client.
func (p *provider) add(key jose.JSONWebKey) {
	p.store.Clients[key.KeyID] = &oauth2.DefaultJARClient{ //nolint:gosec // only a public key is in it
		DefaultClient: &oauth2.DefaultClient{
			ID: key.KeyID, GrantTypes: []string{api.GrantDevice, api.GrantClientCredentials}, Scopes: []string{api.ScopeHost},
		},
		TokenEndpointAuthMethod: "private_key_jwt", TokenEndpointAuthSigningAlg: api.AssertionAlg,
		JSONWebKeys: &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{key}},
	}
}

// Register admits a key beforehand.
func (s *Server) Register(pub *mldsa.PublicKey) {
	s.change(func() {
		id := api.KeyThumbprint(pub)
		s.oauth.add(jose.JSONWebKey{Key: pub, KeyID: id, Use: "sig", Algorithm: api.AssertionAlg})
		s.enrolled[id] = true
	})
}

// LoseHosts forgets every client, and who was authorized if all is set.
func (s *Server) LoseHosts(all bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.oauth.store.Clients)
	clear(s.oauth.store.AccessTokens)
	if all {
		clear(s.enrolled)
	}
}

// Move puts the OAuth endpoints below another prefix, and makes every access
// token invalid.
func (s *Server) Move(prefix string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prefix = prefix
	clear(s.oauth.store.AccessTokens)
}

// Unknown has the service act for a while as if it knew no key, though it
// keeps them: it refuses every token request as from an unknown client, and
// every access token it gave out until then.
func (s *Server) Unknown(yes bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unknown = yes
	clear(s.oauth.store.AccessTokens)
}

// Amnesia is LoseHosts now and after every registration.
func (s *Server) Amnesia() {
	s.LoseHosts(true)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.amnesia = true
}

// Requests returns how often an endpoint was used: "register", "device",
// "token" or "state", or how often a host that waits for staff asked for
// something else: "held back".
func (s *Server) Requests(endpoint string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[endpoint]
}

// AlterMetadata changes what the service says about itself.
func (s *Server) AlterMetadata(f func(map[string]any)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.alter = f
}

// Decide approves or denies the code that a host shows, as a person does who
// has signed in.
func (s *Server) Decide(userCode string, approve bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := context.Background()
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, s.URL+"/authorize", strings.NewReader(url.Values{"user_code": {userCode}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	person := &oauth2.DefaultSession{Subject: "owner", UserCodeBindingSubject: "owner"}
	req, err := s.oauth.NewRFC8628UserAuthorizeRequest(ctx, r, person)
	if err != nil {
		return err
	}
	var m api.Machine
	if err := json.Unmarshal([]byte(req.GetRequestForm().Get(api.MachineParam)), &m); err != nil || m.Hostname == "" {
		return fmt.Errorf("nothing to show about the machine: %w", err)
	}
	req.SetStatus(oauth2.DeviceAuthorizeStatusDenied)
	if approve {
		req.SetStatus(oauth2.DeviceAuthorizeStatusApproved)
		for _, scope := range req.GetRequestedScopes() {
			req.GrantScope(scope)
		}
		// The service has a host for the key from now on, as a real one does.
		id := req.GetClient().GetID()
		s.enrolled[id] = true
		delete(s.ended, id)
		if s.staff {
			s.waiting[id] = time.Now().Add(s.ApprovalLife)
		}
	}
	session := &oauth2.DefaultSession{Subject: "owner", UserCodeBindingSubject: "owner", ExpiresAt: person.ExpiresAt}
	_, err = s.oauth.NewRFC8628UserAuthorizeResponse(ctx, req, session)
	return err
}

// Polled makes it seem that the last poll with a code arrived only now, so that
// the next one is too early.
func (s *Server) Polled(userCode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := context.Background()
	signature, err := s.oauth.strategy.RFC8628UserCodeSignature(ctx, userCode)
	if err != nil {
		return err
	}
	req, err := s.oauth.store.GetDeviceCodeSessionByUserCode(ctx, signature, nil)
	if err != nil {
		return err
	}
	req.SetLastChecked(time.Now())
	return s.oauth.store.UpdateDeviceCodeSessionPolling(ctx, req.GetDeviceCodeSignature(), req)
}

// SlowDowns returns how often a host polled too soon.
func (s *Server) SlowDowns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.slowed
}

func (s *Server) metadata(w http.ResponseWriter) {
	at := s.URL + s.prefix
	m := map[string]any{
		"issuer": s.URL, "token_endpoint": at + tokenPath, "registration_endpoint": at + registerPath,
		"device_authorization_endpoint":                    at + devicePath,
		"grant_types_supported":                            []string{api.GrantDevice, api.GrantClientCredentials},
		"scopes_supported":                                 []string{api.ScopeHost},
		"response_types_supported":                         []string{},
		"token_endpoint_auth_methods_supported":            []string{"private_key_jwt"},
		"token_endpoint_auth_signing_alg_values_supported": []string{api.AssertionAlg},
	}
	if s.alter != nil {
		s.alter(m)
	}
	answer(w, m)
}

// register is RFC 7591, except that the key decides the client_id.
func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	s.requests["register"]++
	var m oauth2.ClientRegistrationMetadata
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil || r.Header.Get("Content-Type") != "application/json" {
		s.problem(w, "registration is not JSON")
		return
	}
	if m.JSONWebKeys == nil || len(m.JSONWebKeys.Keys) != 1 {
		s.problem(w, "registration without one key")
		return
	}
	key := m.JSONWebKeys.Keys[0]
	pub, ok := key.Key.(*mldsa.PublicKey)
	if !ok || pub.Parameters() != mldsa.MLDSA87() || key.KeyID != api.KeyThumbprint(pub) || key.Use != "sig" || key.Algorithm != api.AssertionAlg ||
		m.TokenEndpointAuthMethod != "private_key_jwt" || !slices.Equal(m.GrantTypes, []string{api.GrantDevice, api.GrantClientCredentials}) ||
		len(m.ResponseTypes) != 0 || m.Scope != api.ScopeHost {
		s.problem(w, fmt.Sprintf("registration of %+v", m))
		return
	}
	if !s.amnesia {
		s.oauth.add(key)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"client_id": key.KeyID, "jwks": m.JSONWebKeys, "token_endpoint_auth_method": m.TokenEndpointAuthMethod,
		"grant_types": m.GrantTypes, "scope": m.Scope,
	})
}

func (s *Server) authorizeDevice(w http.ResponseWriter, r *http.Request) {
	s.requests["device"]++
	s.oauth.cfg.RFC8628CodeLifespan = s.CodeLife
	s.oauth.cfg.RFC8628TokenPollingInterval = time.Duration(s.Interval) * time.Second
	ctx := r.Context()
	req, err := s.oauth.NewRFC862DeviceAuthorizeRequest(ctx, r)
	if _, bad := claimed(r); err == nil && bad != nil {
		err = oauth2.ErrInvalidClient.WithDebugError(bad)
	}
	if err != nil {
		s.refuse(w, r, nil, err)
		return
	}
	var m api.Machine
	if err := json.Unmarshal([]byte(req.GetRequestForm().Get(api.MachineParam)), &m); err != nil || m.Hostname == "" || m.Arch == "" || m.CPUs == 0 {
		s.problem(w, "device authorization without the machine's details")
		return
	}
	if !req.GetRequestedScopes().Has(api.ScopeHost) {
		s.problem(w, "device authorization without the scope")
		return
	}
	resp, err := s.oauth.NewRFC862DeviceAuthorizeResponse(ctx, req, &oauth2.DefaultSession{})
	if err != nil {
		s.refuse(w, r, nil, err)
		return
	}
	s.oauth.WriteRFC862DeviceAuthorizeResponse(ctx, w, req, resp)
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	s.requests["token"]++
	if s.unknown {
		fail(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	ctx := r.Context()
	req, err := s.oauth.NewAccessRequest(ctx, r, &oauth2.DefaultSession{})
	if _, bad := claimed(r); err == nil && bad != nil {
		err = oauth2.ErrInvalidClient.WithDebugError(bad)
	}
	err = s.decide(req, err)
	var resp oauth2.AccessResponder
	if err == nil {
		resp, err = s.oauth.NewAccessResponse(ctx, req)
	}
	if err != nil {
		s.refuse(w, r, req, err)
		return
	}
	id := req.GetClient().GetID()
	resp.SetExtra("host_id", hostID(id))
	resp.SetExtra("host_state", api.HostActive)
	if _, ok := s.waiting[id]; ok {
		resp.SetExtra("host_state", api.HostAwaiting)
	}
	s.oauth.WriteAccessResponse(ctx, w, req, resp)
}

// decide is what the service has to say about a token request beyond the rules
// of OAuth. err is what those say.
func (s *Server) decide(req oauth2.AccessRequester, err error) error {
	switch {
	case errors.Is(err, oauth2.ErrInvalidClient):
		return err
	case s.revoked:
		return errRevoked
	case err != nil:
		return err
	}
	id := req.GetClient().GetID()
	if req.GetGrantTypes().ExactOne(api.GrantDevice) {
		s.enrolled[id] = true
		return nil
	}
	if !s.enrolled[id] {
		return oauth2.ErrUnauthorizedClient
	}
	if !req.GetRequestedScopes().Has(api.ScopeHost) {
		return oauth2.ErrInvalidScope
	}
	req.GrantScope(api.ScopeHost)
	return nil
}

// refuse answers with an error, and notes it if a host that keeps to the rules
// never sees it.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, req oauth2.AccessRequester, err error) {
	e := oauth2.ErrorToRFC6749Error(err)
	client, _ := claimed(r)
	switch _, known := s.oauth.store.Clients[client]; e.ErrorField {
	case "slow_down":
		s.slowed++
	case "authorization_pending", "expired_token", "access_denied", "unauthorized_client", api.ErrHostRevoked:
	case "invalid_client":
		if client == "" || known {
			s.problems = append(s.problems, r.URL.Path+": "+e.DebugField+e.HintField)
		}
	default:
		s.problems = append(s.problems, r.URL.Path+": "+e.Error()+" "+e.HintField+" "+e.DebugField)
	}
	s.oauth.WriteAccessError(r.Context(), w, req, err)
}

// claimed returns the client that an assertion says it is from. It checks what
// the library does not: that the key is named, and the limit on the lifetime.
func claimed(r *http.Request) (string, error) {
	token, err := jose.ParseSignedCompact(r.PostForm.Get("client_assertion"), []jose.SignatureAlgorithm{jose.ML_DSA_87})
	if err != nil {
		return "", err
	}
	var claims struct {
		Iss, Sub, Aud, Jti string
		Exp                int64
	}
	if err := json.Unmarshal(token.UnsafePayloadWithoutVerification(), &claims); err != nil {
		return "", err
	}
	left := time.Until(time.Unix(claims.Exp, 0))
	if token.Signatures[0].Protected.KeyID != claims.Iss || claims.Jti == "" || left > 5*time.Minute {
		return claims.Iss, fmt.Errorf("assertion by %q with id %q, good for %s", token.Signatures[0].Protected.KeyID, claims.Jti, left)
	}
	return claims.Iss, nil
}

// admitted returns the client whose access token a request has, if the
// service has a host for it.
func (s *Server) admitted(r *http.Request) (string, bool) {
	_, req, err := s.oauth.IntrospectToken(r.Context(), oauth2.AccessTokenFromRequest(r), oauth2.AccessToken, &oauth2.DefaultSession{}, api.ScopeHost)
	if err != nil {
		return "", false
	}
	id := req.GetClient().GetID()
	return id, s.enrolled[id]
}
