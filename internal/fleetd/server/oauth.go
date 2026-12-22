package server

import (
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"authelia.com/provider/jose"
	"authelia.com/provider/jose/jwt"
	"authelia.com/provider/oauth2"
	"authelia.com/provider/oauth2/compose"
	hoauth2 "authelia.com/provider/oauth2/handler/oauth2"
	libjwt "authelia.com/provider/oauth2/token/jwt"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secfile"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// The service is an OAuth 2.0 authorization server whose clients are hosts.
// The device and client credentials grants are theirs, and a signature with
// the host's key is the only way to authenticate. People's command-line tools
// use the device grant too (see tools.go), and apps that read over MCP the
// authorization code grant (see useApps).

// OAuth's endpoints. Hosts learn them from the metadata.
const (
	registerPath = "/oauth/register"
	devicePath   = "/oauth/device"
	tokenPath    = "/oauth/token" //nolint:gosec // a path, not a credential
)

const (
	accessLife       = 10 * time.Minute
	pollInterval     = 5 * time.Second
	maxAssertionLife = 5 * time.Minute
	clockSkew        = 30 * time.Second

	maxRegisterBody = 16 << 10 // a public key is 3.5 kB in base64
	maxTokenBody    = 10 << 10 // an assertion is about 6.5 kB
	maxDeviceBody   = 24 << 10 // an assertion and what a machine says of itself
)

// authServer is the OAuth library as it is set up here.
type authServer struct {
	oauth2.Provider
	codes *hoauth2.HMACCoreStrategy
}

// userCodes gives hosts codes in the form the web pages show and people
// type, BCDF-GHJK, rather than the library's BCDFGHJK. A signature ignores
// the dash.
type userCodes struct{ *hoauth2.HMACCoreStrategy }

func (s userCodes) GenerateRFC8628UserCode(ctx context.Context) (code, signature string, err error) {
	code = secret.UserCode()
	signature, err = s.RFC8628UserCodeSignature(ctx, code)
	return code, signature, err
}

// onlyMLDSA accepts JWTs with the one algorithm that hosts sign with, which
// the library does not accept unless it is told to.
type onlyMLDSA struct{ libjwt.Strategy }

func (s onlyMLDSA) Decode(ctx context.Context, token string, opts ...libjwt.StrategyOpt) (*libjwt.Token, error) {
	return s.Strategy.Decode(ctx, token, append(slices.Clip(opts), libjwt.WithSigAlgorithm(jose.ML_DSA_87))...)
}

// noFetch keeps the library from fetching keys: every client's is stored.
type noFetch struct{}

func (noFetch) Resolve(context.Context, string, bool) (*jose.JSONWebKeySet, error) {
	return nil, errors.New("keys are not fetched")
}

// oauthStore adds the limits on a client that has shown its key.
type oauthStore struct {
	*store.OAuth
	s *Server
}

// SetClientAssertionJWT is called once an assertion's signature and claims are
// right, and before anything is stored for the request.
func (o oauthStore) SetClientAssertionJWT(ctx context.Context, clientID, jti string, exp time.Time) error {
	if time.Until(exp) > maxAssertionLife+clockSkew {
		return refuse(http.StatusUnauthorized, errInvalidClient, "exp must be at most five minutes away; check the machine's clock")
	}
	if !o.s.clientLimit.allow(clientID) {
		return errTooFast
	}
	h, err := o.s.store.HostByThumbprint(ctx, clientID)
	if err == nil && h.State == store.StateRevoked {
		return revokedError{h}
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return o.OAuth.SetClientAssertionJWT(ctx, clientID, jti, exp)
}

func newAuthServer(s *Server, key []byte) (*authServer, error) {
	issuer := s.cfg.PublicURL
	cfg := &oauth2.Config{
		Issuer: issuer, GlobalSecret: key,
		EndpointURLs:                         oauth2.EndpointURLs{Token: issuer + tokenPath, DeviceAuthorization: issuer + devicePath},
		ClientAssertionSigningAlgValues:      []string{api.AssertionAlg},
		JWKSFetcherStrategy:                  noFetch{},
		ScopeStrategy:                        oauth2.ExactScopeStrategy,
		AccessTokenLifespan:                  accessLife,
		RFC8628CodeLifespan:                  deviceCodeLifetime,
		RFC8628TokenPollingInterval:          pollInterval,
		RFC8628UserVerificationURL:           issuer + "/authorize",
		RFC8628EnableVerificationURIComplete: true,
	}
	cfg.JWTStrategy = onlyMLDSA{&libjwt.DefaultStrategy{Config: cfg}}
	codes := compose.NewOAuth2HMACStrategy(cfg)
	factories := []compose.Factory{compose.OAuth2ClientCredentialsGrantFactory, compose.RFC8628DeviceAuthorizeFactory,
		compose.RFC8628UserAuthorizeFactory, compose.RFC8628DeviceAuthorizeTokenFactory, compose.OAuth2TokenIntrospectionFactory}
	if s.cfg.MCP.Enabled {
		if err := s.useApps(cfg); err != nil {
			return nil, err
		}
		factories = append(factories, compose.OAuth2AuthorizeExplicitFactory, compose.OAuth2PKCEFactory, compose.OAuth2RefreshTokenGrantFactory)
	}
	return &authServer{
		Provider: compose.Compose(cfg, oauthStore{s.store.OAuth(), s}, &compose.CommonStrategy{CoreStrategy: userCodes{codes}}, factories...),
		codes:    codes,
	}, nil
}

// oauthKeySize is the length of the key that codes and access tokens are made
// with.
const oauthKeySize = 32

// oauthKeyName is the key in the database, and oauthKeyFile where it was kept
// before, or is kept while the database has no key of its own.
const (
	oauthKeyName = "oauth_hmac"
	oauthKeyFile = "oauth.key"
)

// oauthKey reads the key that codes and access tokens are made with, or makes
// it. Without it nobody who is in the middle of something can go on, and
// nothing else is lost. It is kept in the database, encrypted; a file left by
// an earlier version is taken in once and removed. Without a database key it
// is kept in a file in data_dir.
func (s *Server) oauthKey(ctx context.Context) ([]byte, error) {
	file := filepath.Join(s.cfg.DataDir, oauthKeyFile)
	// Left by a write or a removal that was cut short.
	for _, left := range []string{file + ".new", file + ".dead"} {
		if err := os.Remove(left); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	key, err := s.store.Secret(ctx, oauthKeyName, oauthKeySize, func() ([]byte, error) {
		key, err := readOAuthKeyFile(file)
		if key != nil {
			s.log.Info("the OAuth key is moved into the database", "file", file)
		}
		return key, err
	})
	if errors.Is(err, store.ErrNoKey) {
		s.log.Warn("the OAuth key is kept unencrypted, in a file: there is neither a signing key nor "+s.cfg.Setting("database.kek_file"), "file", file)
		return oauthKeyInFile(file)
	}
	if err != nil {
		return nil, err
	}
	return key, removeKeyFile(file)
}

// readOAuthKeyFile returns the key in a file, or nil if there is none. The
// file must be a file, not a link, and the service's own, as
// secfile.CheckWritten checks.
func readOAuthKeyFile(name string) ([]byte, error) {
	li, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file; remove it", name)
	}
	f, err := os.Open(name) //nolint:gosec // in the configured data directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !os.SameFile(li, fi) {
		return nil, errors.Join(fmt.Errorf("%s changed while it was read", name), err)
	}
	if err := secfile.CheckWritten(f, "the OAuth key file"); err != nil {
		return nil, err
	}
	key, err := io.ReadAll(io.LimitReader(f, oauthKeySize+1))
	if err != nil {
		return nil, err
	}
	if len(key) != oauthKeySize || subtle.ConstantTimeCompare(key, make([]byte, oauthKeySize)) == 1 {
		return nil, fmt.Errorf("%s is damaged; remove it to have it made again", name)
	}
	return key, nil
}

// oauthKeyInFile reads the key from a file, or makes the file.
func oauthKeyInFile(name string) ([]byte, error) {
	key, err := readOAuthKeyFile(name)
	if key != nil || err != nil {
		return key, err
	}
	key = make([]byte, oauthKeySize)
	_, _ = rand.Read(key) // never fails
	// A half-written file must not be taken for the key.
	tmp := name + ".new"
	if err := os.WriteFile(tmp, key, 0o600); err != nil {
		return nil, err
	}
	return key, os.Rename(tmp, name)
}

// removeKeyFile removes the file of a key that the database now holds.
// It is renamed first, so that no part of it is ever read as a key; a link is
// removed, not what it names.
func removeKeyFile(name string) error {
	dead := name + ".dead"
	if err := os.Rename(name, dead); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return os.Remove(dead)
}

// refusal is an answer other than the library's.
type refusal struct {
	status int
	api.ErrorResponse
}

func (e *refusal) Error() string { return e.ErrorResponse.Error + ": " + e.Description }

func refuse(status int, code, description string) *refusal {
	return &refusal{status, api.ErrorResponse{Error: code, Description: description}}
}

var errTooFast = errors.New("too many requests from one client")

// revokedError is the answer to a client whose host was revoked.
type revokedError struct{ host *store.Host }

func (revokedError) Error() string { return "the host was revoked" }

// oauthFail answers a request that failed. client is the one it named, which
// it may not be.
func (s *Server) oauthFail(w http.ResponseWriter, r *http.Request, client string, err error) {
	if e, ok := errors.AsType[revokedError](err); ok {
		s.refusedRevoked(r, e.host)
		revoked(w)
		return
	}
	if errors.Is(err, errTooFast) || errors.Is(err, store.ErrTooMany) {
		tooFast(w, "too many requests")
		return
	}
	e, ok := errors.AsType[*refusal](err)
	if !ok {
		known := oauth2.ErrorToRFC6749Error(err)
		if known.StatusCode() >= http.StatusInternalServerError {
			s.apiFail(w, r, err)
			return
		}
		e = refuse(known.StatusCode(), known.ErrorField, s.explain(err, known))
	}
	code := e.ErrorResponse.Error
	s.log.Debug("refused an OAuth request", "path", r.URL.Path, "key", client, "error", code, "description", e.Description)
	switch code {
	case errInvalidClient, errInvalidRequest:
		s.failLimit.allow(s.clientIP(r))
	case "access_denied":
		e.status = http.StatusBadRequest // as RFC 6749 has it at the token endpoint
	}
	if code == errInvalidClient || code == errInvalidGrant {
		host := ""
		if h, err := s.store.HostByThumbprint(r.Context(), client); err == nil {
			host = h.ID
		}
		s.refused(r, stranger(s.clientIP(r)), store.AssertionRefused, host, code, e.Description)
	}
	writeJSON(w, e.status, e.ErrorResponse)
}

// explain says what a host's operator can do about an error. The library
// keeps the details of a failed authentication to itself.
func (s *Server) explain(err error, known *oauth2.RFC6749Error) string {
	if errors.Is(err, oauth2.ErrJTIKnown) {
		return "this assertion was already used"
	}
	if v, ok := errors.AsType[*libjwt.ValidationError](err); ok {
		switch {
		case v.Has(libjwt.ValidationErrorHeaderAlgorithmInvalid):
			return "the assertion's alg must be " + api.AssertionAlg
		case v.Has(libjwt.ValidationErrorSignatureInvalid):
			return "the assertion's signature is wrong"
		case v.Has(libjwt.ValidationErrorExpired):
			return "the assertion has expired or has no exp; check the machine's clock"
		case v.Has(libjwt.ValidationErrorIssuedAt | libjwt.ValidationErrorNotValidYet):
			return "the assertion is not valid yet; check the machine's clock"
		case v.Has(libjwt.ValidationErrorAudience):
			return "the assertion's aud must be " + s.cfg.PublicURL
		}
	}
	if known.ErrorField == errInvalidClient && errors.Is(err, oauth2.ErrNotFound) {
		return "this key is not registered"
	}
	return known.GetDescription()
}

// claimedClient is the client that a request says it comes from. Nothing is
// known to be true of it.
func claimedClient(r *http.Request) string {
	tok, err := jwt.ParseSigned(r.PostForm.Get("client_assertion"), []jose.SignatureAlgorithm{jose.ML_DSA_87})
	if err != nil {
		return ""
	}
	var c jwt.Claims
	if tok.UnsafeClaimsWithoutVerification(&c) != nil {
		return ""
	}
	return c.Subject
}

// admit limits the requests of a network before any signature is checked. It
// returns the client that the request names. The hosts of the fleet are not
// kept out by what others in their network do.
func (s *Server) admit(w http.ResponseWriter, r *http.Request, limit int64) (client string, ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if err := r.ParseForm(); err != nil {
		s.failLimit.allow(s.clientIP(r))
		apiError(w, http.StatusBadRequest, errInvalidRequest, "the form could not be read")
		return "", false
	}
	client = claimedClient(r)
	ip := s.clientIP(r)
	if !s.failLimit.blocked(ip) && s.networkLimit.allow(ip) {
		return client, true
	}
	if client != "" {
		h, err := s.store.HostByThumbprint(r.Context(), client)
		if err == nil && h.State == store.StateActive && s.knownLimit.allow(client+" "+limiterKey(ip)) {
			return client, true
		}
	}
	tooFast(w, "too many requests from this network")
	return "", false
}

// oauthMetadata serves what RFC 8414 asks for. The library builds it only for
// servers that have an authorization endpoint.
func (s *Server) oauthMetadata(w http.ResponseWriter, _ *http.Request, _ *request) {
	issuer := s.cfg.PublicURL
	m := struct {
		oauth2.OAuth2AuthorizationServerMetadata
		ResponseTypes []string `json:"response_types_supported"` // required, and there are none without apps
	}{oauth2.OAuth2AuthorizationServerMetadata{
		Issuer:                            issuer,
		TokenEndpoint:                     issuer + tokenPath,
		RegistrationEndpoint:              issuer + registerPath,
		ScopesSupported:                   []string{api.ScopeHost, api.ScopePerson},
		GrantTypesSupported:               store.GrantTypes,
		TokenEndpointAuthMethodsSupported: []string{store.AuthMethod, "none"},
		TokenEndpointAuthSigningAlgValuesSupported: []string{api.AssertionAlg},
		RFC8628DeviceAuthorizationMetadata:         &oauth2.RFC8628DeviceAuthorizationMetadata{DeviceAuthorizationEndpoint: issuer + devicePath},
	}, []string{}}
	if s.cfg.MCP.Enabled {
		m.AuthorizationEndpoint = issuer + authorizePath
		m.ResponseTypes = []string{"code"}
		m.GrantTypesSupported = append(slices.Clone(m.GrantTypesSupported), api.GrantAuthorizationCode, api.GrantRefreshToken)
		m.CodeChallengeMethodsSupported = []string{"S256"}
		m.RFC9207AuthorizationServerIssuerIdentificationMetadata = &oauth2.RFC9207AuthorizationServerIssuerIdentificationMetadata{
			AuthorizationResponseISSParameterSupported: true}
		m.DraftClientIDMetadataDocumentMetadata = &oauth2.DraftClientIDMetadataDocumentMetadata{ClientIDMetadataDocumentSupported: true}
	}
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) source(r *http.Request) store.Source {
	ip := s.clientIP(r)
	return store.Source{Address: ip, Networks: networks(ip)}
}

func (s *Server) enrollLimits() store.EnrollLimits {
	return store.EnrollLimits{MaxPerSource: s.enroll.maxPerSource, MaxTotal: s.enroll.maxTotal}
}

// oauthRegister records a host's public key as a client (RFC 7591). The
// client's id is the key's thumbprint and there is no secret, so doing it
// again changes nothing.
func (s *Server) oauthRegister(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.registerLimit.allow(s.clientIP(r)) {
		tooFast(w, "too many requests from this network")
		return
	}
	var in oauth2.ClientRegistrationMetadata
	if !readJSON(w, r, maxRegisterBody, &in) {
		return
	}
	pub, why := registeredKey(&in)
	if why != "" {
		apiError(w, http.StatusBadRequest, "invalid_client_metadata", why)
		return
	}
	at, err := s.store.RegisterClient(r.Context(), pub, s.source(r), s.enrollLimits())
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
	writeJSON(w, http.StatusCreated, struct {
		oauth2.ClientRegistrationMetadata
		ID string `json:"client_id"`
		At int64  `json:"client_id_issued_at"`
	}{oauth2.ClientRegistrationMetadata{
		TokenEndpointAuthMethod: store.AuthMethod, TokenEndpointAuthSigningAlg: api.AssertionAlg,
		GrantTypes: store.GrantTypes, Scope: api.ScopeHost,
		JSONWebKeys: &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{store.PublicJWK(pub)}},
	}, api.KeyThumbprint(pub), at.Unix()})
}

// registeredKey returns the key in a client's metadata, or what is wrong.
func registeredKey(in *oauth2.ClientRegistrationMetadata) (pub *mldsa.PublicKey, why string) {
	if in.TokenEndpointAuthMethod != store.AuthMethod {
		return nil, "token_endpoint_auth_method must be " + store.AuthMethod
	}
	for _, g := range in.GrantTypes {
		if !slices.Contains(store.GrantTypes, g) {
			return nil, "grant_types may hold only " + strings.Join(store.GrantTypes, " and ")
		}
	}
	if a := in.TokenEndpointAuthSigningAlg; a != "" && a != api.AssertionAlg {
		return nil, "token_endpoint_auth_signing_alg must be " + api.AssertionAlg
	}
	if in.JSONWebKeys == nil || len(in.JSONWebKeys.Keys) != 1 {
		return nil, "jwks must hold one key"
	}
	k := in.JSONWebKeys.Keys[0]
	pub, ok := k.Key.(*mldsa.PublicKey)
	if !ok || pub.Parameters() != mldsa.MLDSA87() || k.Algorithm != api.AssertionAlg || (k.Use != "" && k.Use != "sig") {
		return nil, "the key in jwks must be a public " + api.AssertionAlg + " key"
	}
	return pub, ""
}

// oauthDevice takes a client's request to be authorized (RFC 8628).
func (s *Server) oauthDevice(w http.ResponseWriter, r *http.Request, _ *request) {
	client, ok := s.admit(w, r, maxDeviceBody)
	if !ok {
		return
	}
	if fromTool(r) {
		s.toolDevice(w, r)
		return
	}
	ctx := r.Context()
	req, err := s.oauth.NewRFC862DeviceAuthorizeRequest(ctx, r)
	if err == nil && !req.GetRequestedScopes().HasOneOf(api.ScopeHost) {
		err = oauth2.ErrInvalidScope.WithHintf("The scope must be '%s'.", api.ScopeHost)
	}
	if err != nil {
		s.oauthFail(w, r, client, err)
		return
	}
	var m api.Machine
	if json.Unmarshal([]byte(req.GetRequestForm().Get(api.MachineParam)), &m) != nil {
		apiError(w, http.StatusBadRequest, errInvalidRequest, api.MachineParam+" must be a JSON object that describes the machine")
		return
	}
	req.GetRequestForm().Del(api.MachineParam)
	if !s.enrollLimit.allow(s.clientIP(r)) {
		tooFast(w, "too many requests from this network")
		return
	}
	m = cleanMachine(m)
	client = req.GetClient().GetID()
	var resp oauth2.DeviceAuthorizeResponder
	h, err := s.store.Ask(ctx, client, m, s.source(r), s.enrollLimits(), func(ctx context.Context) (string, error) {
		var err error
		resp, err = s.oauth.NewRFC862DeviceAuthorizeResponse(ctx, req, &oauth2.DefaultSession{})
		return req.GetDeviceCodeSignature(), err
	})
	if err != nil {
		s.oauthFail(w, r, client, err)
		return
	}
	s.log.Info("a machine asks to be authorized", "client", s.clientIP(r), "key", client, "known", h != nil)
	s.oauth.WriteRFC862DeviceAuthorizeResponse(ctx, w, req, resp)
}

// oauthToken is the token endpoint.
func (s *Server) oauthToken(w http.ResponseWriter, r *http.Request, _ *request) {
	client, ok := s.admit(w, r, maxTokenBody)
	if !ok {
		return
	}
	if fromTool(r) {
		s.toolToken(w, r)
		return
	}
	if s.fromApp(r) {
		s.appToken(w, r)
		return
	}
	ctx, ip := r.Context(), s.clientIP(r)
	req, err := s.oauth.NewAccessRequest(ctx, r, &oauth2.DefaultSession{})
	if err == nil && !req.GetGrantTypes().Has(api.GrantDevice) && !req.GetRequestedScopes().HasOneOf(api.ScopeHost) {
		err = oauth2.ErrInvalidScope.WithHintf("The scope must be '%s'.", api.ScopeHost)
	}
	if err != nil {
		s.oauthFail(w, r, client, err)
		return
	}
	var resp oauth2.AccessResponder
	err = s.store.InTx(ctx, func(ctx context.Context) error {
		h, err := s.store.HostByThumbprint(ctx, req.GetClient().GetID())
		switch {
		case errors.Is(err, store.ErrNotFound):
			return refuse(http.StatusBadRequest, errUnauthorizedClient, "nobody has authorized this machine yet")
		case err != nil:
			return err
		case h.State == store.StateRevoked:
			return revokedError{h}
		case h.State == store.StateAwaiting && s.lapsed(h):
			return refuse(http.StatusBadRequest, errUnauthorizedClient, "staff did not approve this machine in time")
		case h.State != store.StateActive && h.State != store.StateAwaiting:
			return refuse(http.StatusBadRequest, errUnauthorizedClient, "this machine may not have a token")
		}
		if req.GetGrantTypes().Has(api.GrantClientCredentials) {
			req.GrantScope(api.ScopeHost)
		}
		if resp, err = s.oauth.NewAccessResponse(ctx, req); err != nil {
			return err
		}
		resp.SetExtra("host_id", h.ID)
		if h.State == store.StateAwaiting {
			// The token gets it StatePath and nothing else until staff
			// approve it.
			resp.SetExtra("host_state", api.HostAwaiting)
			if req.GetGrantTypes().Has(api.GrantDevice) {
				return s.store.Waiting(ctx, h, ip)
			}
			return nil
		}
		resp.SetExtra("host_state", api.HostActive)
		return s.store.Joined(ctx, h, ip)
	})
	if err != nil {
		s.oauthFail(w, r, client, err)
		return
	}
	s.oauth.WriteAccessResponse(ctx, w, req, resp)
}

// accessToken is the request of an access token with scope. Another kind of
// token, such as a refresh token, is refused.
func (s *Server) accessToken(ctx context.Context, tok, scope string) (oauth2.AccessRequester, error) {
	use, req, err := s.oauth.IntrospectToken(ctx, tok, oauth2.AccessToken, &oauth2.DefaultSession{}, scope)
	if err == nil && use != oauth2.AccessToken {
		return nil, oauth2.ErrRequestUnauthorized
	}
	return req, err
}

// hostFromToken finds the host that a request's access token belongs to, or
// answers the request and returns nil.
func (s *Server) hostFromToken(w http.ResponseWriter, r *http.Request) *store.Host {
	scheme, tok, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	err := error(oauth2.ErrRequestUnauthorized)
	var req oauth2.AccessRequester
	if strings.EqualFold(scheme, "Bearer") && tok != "" {
		req, err = s.accessToken(r.Context(), tok, api.ScopeHost)
	}
	var h *store.Host
	if err == nil {
		h, err = s.store.HostByThumbprint(r.Context(), req.GetClient().GetID())
	}
	known, isKnown := errors.AsType[*oauth2.RFC6749Error](err)
	switch {
	case errors.Is(err, store.ErrNotFound), isKnown && known.StatusCode() < http.StatusInternalServerError:
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		apiError(w, http.StatusUnauthorized, errInvalidToken, "get a new access token")
		return nil
	case err == nil && h.State == store.StateRevoked:
		s.refusedRevoked(r, h)
		revoked(w)
		return nil
	case err == nil:
		err = s.store.Seen(r.Context(), h, s.clientIP(r))
	}
	if err != nil {
		s.apiFail(w, r, err)
		return nil
	}
	return h
}

// lapsed reports whether staff have let the time to approve a host pass.
func (s *Server) lapsed(h *store.Host) bool {
	ends := h.ApprovalEnds(s.cfg.Enrollment.ApprovalLifetime.D())
	return !ends.IsZero() && !time.Now().Before(ends)
}

// answer records a person's answer to the request that shows code, and makes
// the host if they accept it. An error that the library returns means that
// the request is no longer open.
func (s *Server) answer(ctx context.Context, a store.Actor, code string, e *store.Enrollment, accept func(context.Context) (*store.Host, error)) (h *store.Host, err error) {
	form := url.Values{"user_code": {code}}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.PublicURL+"/authorize", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	err = s.store.InTx(ctx, func(ctx context.Context) error {
		who := &oauth2.DefaultSession{Subject: a.Principal, UserCodeBindingSubject: a.Principal}
		req, err := s.oauth.NewRFC8628UserAuthorizeRequest(ctx, r, who)
		if err != nil {
			return err
		}
		answered := &oauth2.DefaultSession{Subject: a.Principal, UserCodeBindingSubject: a.Principal}
		for _, t := range []oauth2.TokenType{oauth2.DeviceCode, oauth2.UserCode} {
			answered.SetExpiresAt(t, req.GetSession().GetExpiresAt(t))
		}
		if accept == nil {
			req.SetStatus(oauth2.DeviceAuthorizeStatusDenied)
			err = s.store.RefuseEnrollment(ctx, a, e)
		} else if h, err = accept(ctx); err == nil {
			req.SetSession(answered)
			// A host that waits for staff gets its tokens all the same, and
			// signs in with them if it misses this answer.
			store.ApproveRequest(req)
		}
		if err != nil {
			return err
		}
		_, err = s.oauth.NewRFC8628UserAuthorizeResponse(ctx, req, answered)
		return err
	})
	return h, err
}

// notOpen reports whether an error from answer means that the request was
// answered, has expired or never was.
func notOpen(err error) bool {
	known, ok := errors.AsType[*oauth2.RFC6749Error](err)
	return errors.Is(err, store.ErrTaken) || ok && known.StatusCode() < http.StatusInternalServerError
}
