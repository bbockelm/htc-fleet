package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/sync/singleflight"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

const (
	maxProviderResponse = 1 << 20
	discoveryRetry      = 10 * time.Second // between two failed discoveries
	discoveryTimeout    = 30 * time.Second
	loginLife           = 10 * time.Minute // at the identity provider
	maxLogins           = 10000            // in flight
	maxGroups           = 1000
	maxClaims           = 100 // names kept to show the person
)

type oidcEndpoints struct {
	Issuer      string `json:"issuer"`
	AuthURL     string `json:"authorization_endpoint"`
	TokenURL    string `json:"token_endpoint"`
	UserInfoURL string `json:"userinfo_endpoint"`
}

// oidcProvider signs people in with the authorization-code flow and PKCE, and
// reads who they are from the userinfo endpoint. Groups that userinfo lacks are
// taken from the ID token, where some providers put them.
type oidcProvider struct {
	cfg           config.OIDC
	secretSetting string // names cfg.ClientSecretFile in errors
	client        *http.Client
	discovery     singleflight.Group

	mu       sync.Mutex
	ep       *oidcEndpoints
	failedAt time.Time
	lastErr  error
}

// endpoints returns the provider's endpoints, discovering them on first use.
// Discovery serves every browser, so one that goes away does not end it.
func (p *oidcProvider) endpoints(ctx context.Context) (*oidcEndpoints, error) {
	p.mu.Lock()
	ep, failedAt, lastErr := p.ep, p.failedAt, p.lastErr
	p.mu.Unlock()
	if ep != nil {
		return ep, nil
	}
	if !failedAt.IsZero() && time.Since(failedAt) < discoveryRetry {
		return nil, lastErr
	}
	ch := p.discovery.DoChan("discover", func() (any, error) {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discoveryTimeout)
		defer cancel()
		ep, err := p.discover(dctx)
		p.mu.Lock()
		defer p.mu.Unlock()
		if err != nil {
			p.failedAt, p.lastErr = time.Now(), err
			return nil, err
		}
		p.ep = ep
		return ep, nil
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*oidcEndpoints), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func trimSlash(s string) string { return strings.TrimRight(s, "/") }

func (p *oidcProvider) discover(ctx context.Context) (*oidcEndpoints, error) {
	u := trimSlash(p.cfg.Issuer) + "/.well-known/openid-configuration"
	var ep oidcEndpoints
	if err := p.getJSON(ctx, u, "", &ep); err != nil {
		return nil, fmt.Errorf("OIDC discovery: %w", err)
	}
	// OpenID Connect Discovery 1.0, section 4.3.
	if trimSlash(ep.Issuer) != trimSlash(p.cfg.Issuer) {
		return nil, fmt.Errorf("OIDC discovery: %s describes issuer %q, not %q", u, ep.Issuer, p.cfg.Issuer)
	}
	if ep.AuthURL == "" || ep.TokenURL == "" || ep.UserInfoURL == "" {
		return nil, fmt.Errorf("OIDC discovery: %s lacks an authorization, token or userinfo endpoint", u)
	}
	return &ep, nil
}

func (p *oidcProvider) getJSON(ctx context.Context, u, bearer string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned HTTP %d", u, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderResponse+1))
	if err != nil {
		return err
	}
	if len(body) > maxProviderResponse {
		return fmt.Errorf("%s returned more than %d bytes", u, maxProviderResponse)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%s: %w", u, err)
	}
	return nil
}

// client configuration for one login. The secret is read each time, so a
// replaced file takes effect at once.
func (p *oidcProvider) oauth2Config(ep *oidcEndpoints, redirect string) (*oauth2.Config, error) {
	c := &oauth2.Config{ClientID: p.cfg.ClientID, RedirectURL: redirect, Scopes: p.cfg.Scopes,
		Endpoint: oauth2.Endpoint{AuthURL: ep.AuthURL, TokenURL: ep.TokenURL}}
	if p.cfg.ClientSecretFile != "" {
		var err error
		if c.ClientSecret, err = config.ReadSecret(p.cfg.ClientSecretFile); err != nil {
			return nil, fmt.Errorf("%s: %w", cmp.Or(p.secretSetting, "oidc.client_secret_file"), err)
		}
	}
	return c, nil
}

// person is who signed in.
type person struct {
	Principal string
	Name      string
	Groups    []string
	// Labels to tell people apart by. They never identify anyone.
	Email, EPPN string
	// What the provider sent, to show the person: the names of the claims
	// in the userinfo response and in the ID token, sorted, whether the ID
	// token was read, and where the groups came from.
	Claims        []string
	IDToken       string // idTokenAbsent, idTokenRefused or idTokenRead
	IDTokenClaims []string
	GroupsFrom    string // groupsFromUserinfo, groupsFromIDToken or ""
}

// What became of the ID token, and where the groups came from.
const (
	idTokenAbsent      = "absent"
	idTokenRefused     = "refused"
	idTokenRead        = "read"
	groupsFromUserinfo = "userinfo"
	groupsFromIDToken  = "id_token"
)

// claimNames are the names of claims, to show, sorted and bounded.
func claimNames(claims map[string]any) []string {
	out := []string{}
	for c := range claims {
		if n := cleanText(c, maxField); n != "" {
			out = append(out, n)
		}
	}
	// Cleaning can make two names one. The first in order are kept, so
	// that the same claims show the same names.
	slices.Sort(out)
	out = slices.Compact(out)
	return out[:min(len(out), maxClaims)]
}

// finish redeems an authorization code and reads the person's claims.
func (p *oidcProvider) finish(ctx context.Context, ep *oidcEndpoints, redirect, code, verifier string) (*person, error) {
	conf, err := p.oauth2Config(ep, redirect)
	if err != nil {
		return nil, err
	}
	tok, err := conf.Exchange(context.WithValue(ctx, oauth2.HTTPClient, p.client), code, oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, err
	}
	if tok.AccessToken == "" {
		return nil, errors.New("the token response has no access token")
	}
	claims := map[string]any{}
	if err := p.getJSON(ctx, ep.UserInfoURL, tok.AccessToken, &claims); err != nil {
		return nil, fmt.Errorf("userinfo: %w", err)
	}
	names, from := claimNames(claims), ""
	if _, ok := claims[p.cfg.GroupsClaim]; ok {
		from = groupsFromUserinfo
	}
	raw, _ := tok.Extra("id_token").(string)
	state, idClaims := idTokenAbsent, map[string]any(nil)
	if raw != "" {
		state = idTokenRefused
		if idClaims = p.idTokenClaims(ep, raw, claims, time.Now()); idClaims != nil {
			state = idTokenRead
		}
	}
	if g, ok := idClaims[p.cfg.GroupsClaim]; ok && from == "" {
		claims[p.cfg.GroupsClaim], from = g, groupsFromIDToken
	}
	who, err := p.read(ep, claims)
	if err != nil {
		return nil, err
	}
	who.Claims, who.IDToken, who.GroupsFrom = names, state, from
	if idClaims != nil {
		who.IDTokenClaims = claimNames(idClaims)
	}
	return who, nil
}

// idTokenClaims returns the claims of an ID token from the token endpoint, or
// nil if it is not for this client and the person userinfo describes. It came
// straight from the token endpoint over TLS, so its signature need not be
// checked (OpenID Connect Core 1.0, section 3.1.3.7).
func (p *oidcProvider) idTokenClaims(ep *oidcEndpoints, raw string, userinfo map[string]any, now time.Time) map[string]any {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 || len(parts[1]) > 1<<20 {
		return nil
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	claims := map[string]any{}
	if json.Unmarshal(body, &claims) != nil {
		return nil
	}
	iss, _ := claims["iss"].(string)
	sub, _ := claims["sub"].(string)
	want, _ := userinfo["sub"].(string)
	exp, _ := claims["exp"].(float64)
	if iss != ep.Issuer || sub == "" || sub != want || now.After(time.Unix(int64(exp), 0)) {
		return nil
	}
	switch aud := claims["aud"].(type) {
	case string:
		if aud != p.cfg.ClientID {
			return nil
		}
	case []any:
		for _, a := range aud {
			if a == p.cfg.ClientID {
				return claims
			}
		}
		return nil
	default:
		return nil
	}
	return claims
}

func (p *oidcProvider) read(ep *oidcEndpoints, claims map[string]any) (*person, error) {
	id, _ := claims[p.cfg.IdentityClaim].(string)
	if id = strings.TrimSpace(id); id == "" || id != cleanText(id, 500) {
		return nil, fmt.Errorf("the identity provider returned no usable %q claim", p.cfg.IdentityClaim)
	}
	who := &person{Principal: id}
	if p.cfg.IdentityClaim == "sub" {
		// A subject is unique only within its issuer.
		who.Principal = ep.Issuer + "," + id
	}
	for _, c := range []string{"name", "email", "preferred_username"} {
		if s, _ := claims[c].(string); cleanText(s, maxField) != "" {
			who.Name = cleanText(s, maxField)
			break
		}
	}
	who.Email, _ = claims["email"].(string)
	who.EPPN, _ = claims["eppn"].(string)
	who.Email, who.EPPN = cleanText(who.Email, maxField), cleanText(who.EPPN, maxField)
	switch g := claims[p.cfg.GroupsClaim].(type) {
	case string:
		// CILogon's userinfo sends the groups as one string, comma-separated.
		for _, s := range strings.Split(g, ",") {
			if s = strings.TrimSpace(s); s != "" && len(who.Groups) < maxGroups {
				who.Groups = append(who.Groups, s)
			}
		}
	case []any:
		for _, v := range g {
			if s, ok := v.(string); ok && len(who.Groups) < maxGroups {
				who.Groups = append(who.Groups, s)
			}
		}
	}
	return who, nil
}

func (s *Server) redirectURL() string { return s.cfg.PublicURL + "/login/callback" }

// onPublicHost reports whether r was sent to the public URL's host.
func (s *Server) onPublicHost(r *http.Request) bool {
	scheme, _, _ := strings.Cut(s.cfg.PublicURL, "://")
	o, err := config.Origin(scheme + "://" + r.Host)
	return err == nil && o == s.cfg.PublicURL
}

// startLogin sends the browser to the identity provider.
func (s *Server) startLogin(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.loginLimit.allow(s.clientIP(r)) {
		s.loginFailed(w, r, "busy", "")
		return
	}
	next := r.URL.Query().Get("return_to")
	if !safeNext(next) {
		next = "/"
	}
	if !s.onPublicHost(r) && r.URL.Query().Get("public") == "" {
		// The provider returns the browser to the public URL, and the cookie
		// set below goes back only to this host, so a sign-in under another
		// name for this server could not finish. The marker stops a second
		// redirect when a proxy rewrites the Host header.
		http.Redirect(w, r, s.cfg.PublicURL+"/login?"+url.Values{"return_to": {next}, "public": {"1"}}.Encode(), http.StatusSeeOther)
		return
	}
	ep, err := s.oidc.endpoints(r.Context())
	var conf *oauth2.Config
	if err == nil {
		conf, err = s.oidc.oauth2Config(ep, s.redirectURL())
	}
	if err != nil {
		s.log.Error("signing in is unavailable", "err", err)
		s.loginFailed(w, r, "unavailable", next)
		return
	}
	state, verifier := secret.New(), oauth2.GenerateVerifier()
	if err := s.store.SaveLogin(r.Context(), state, store.Login{Verifier: verifier, Next: next}, loginLife, maxLogins); err != nil {
		s.log.Error("saving a sign-in", "err", err)
		s.loginFailed(w, r, "unavailable", next)
		return
	}
	// The callback must bring the state both in the URL and in this cookie,
	// so it finishes only in the browser that began.
	s.setCookie(w, loginCookie, state, int(loginLife/time.Second))
	http.Redirect(w, r, conf.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier)), http.StatusFound)
}

// signInRefused records a sign-in that did not finish, and explains it.
func (s *Server) signInRefused(w http.ResponseWriter, r *http.Request, reason, next, detail string) {
	s.refused(r, stranger(s.clientIP(r)), store.SignInRefused, "", reason, detail)
	s.loginFailed(w, r, reason, next)
}

// loginFailed sends the browser to a page that explains.
func (s *Server) loginFailed(w http.ResponseWriter, r *http.Request, reason, next string) {
	q := url.Values{"reason": {reason}}
	if safeNext(next) {
		q.Set("return_to", next)
	}
	http.Redirect(w, r, "/signin?"+q.Encode(), http.StatusSeeOther)
}

// finishLogin takes the browser back from the identity provider.
func (s *Server) finishLogin(w http.ResponseWriter, r *http.Request, req *request) {
	if !s.loginLimit.allow(s.clientIP(r)) {
		s.loginFailed(w, r, "busy", "")
		return
	}
	q := r.URL.Query()
	state, code := q.Get("state"), q.Get("code")
	bound := s.cookie(r, loginCookie)
	s.setCookie(w, loginCookie, "", -1)
	var in *store.Login
	if state != "" && secret.Equal(state, bound) {
		var err error
		if in, err = s.store.TakeLogin(r.Context(), state, loginLife); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.log.Error("reading a sign-in", "err", err)
			s.loginFailed(w, r, "unavailable", "")
			return
		}
	}
	if in == nil {
		s.signInRefused(w, r, "expired", "", "The sign-in had expired, or began in another browser.")
		return
	}
	// It was checked when the sign-in began, and is read back from the
	// database.
	next := "/"
	if safeNext(in.Next) {
		next = in.Next
	}
	if e := q.Get("error"); e != "" || code == "" {
		s.log.Warn("the identity provider refused a sign-in", "error", cleanText(e, maxField),
			"description", cleanText(q.Get("error_description"), maxField))
		reason, detail := "refused", "The identity provider answered: "+cleanText(e+" "+q.Get("error_description"), maxField)
		if e == "access_denied" {
			reason = "cancelled"
		}
		s.signInRefused(w, r, reason, next, detail)
		return
	}
	ep, err := s.oidc.endpoints(r.Context())
	if err != nil {
		s.loginFailed(w, r, "unavailable", next)
		return
	}
	who, err := s.oidc.finish(r.Context(), ep, s.redirectURL(), code, in.Verifier)
	if err != nil {
		s.log.Warn("a sign-in failed", "err", err)
		s.signInRefused(w, r, "refused", next, "The identity provider did not say who it is.")
		return
	}
	if req.sessionID != "" {
		_ = s.store.EndSession(r.Context(), req.sessionID)
	}
	sent := store.Sent{Claims: who.Claims, IDToken: who.IDToken, IDTokenClaims: who.IDTokenClaims, GroupsFrom: who.GroupsFrom,
		Email: who.Email, EPPN: who.EPPN}
	for _, g := range who.Groups {
		sent.Groups = append(sent.Groups, truncate(g, maxField))
	}
	id, err := s.store.CreateSession(r.Context(), store.Actor{Principal: who.Principal, Name: who.Name, Peer: s.clientIP(r)}, s.relevant(who.Groups), sent)
	if err != nil {
		s.log.Error("creating a session", "err", err)
		s.loginFailed(w, r, "unavailable", next)
		return
	}
	s.setSessionCookie(w, id, min(s.cfg.OIDC.SessionIdle.D(), s.cfg.OIDC.SessionLifetime.D()))
	s.log.Info("signed in", "who", who.Principal, "client", s.clientIP(r), "groups", len(who.Groups), "groups_from", who.GroupsFrom,
		"claims", who.Claims, "id_token", who.IDToken, "id_token_claims", who.IDTokenClaims)
	http.Redirect(w, r, next, http.StatusSeeOther) //nolint:gosec // a path on this host: safeNext checked it
}

// Cookies. With an https URL they are Secure and have the __Host- prefix,
// which pins them to this host.
const (
	sessionCookie = "fleet_session"
	loginCookie   = "fleet_login"
)

func (s *Server) cookieName(name string) string {
	if s.https {
		return "__Host-" + name
	}
	return name
}

// setCookie sets a cookie, or removes it with a negative maxAge. It replaces
// what the response would set before, so the last call wins.
func (s *Server) setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	//nolint:gosec // Secure whenever the public URL is https
	c := &http.Cookie{Name: s.cookieName(name), Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: s.https, SameSite: http.SameSiteLaxMode}
	h := w.Header()
	h["Set-Cookie"] = slices.DeleteFunc(h["Set-Cookie"], func(v string) bool { return strings.HasPrefix(v, c.Name+"=") })
	http.SetCookie(w, c)
}

// sessionEnd is when a session that began at created and was last used at
// seen ends, unless it is used again.
func (s *Server) sessionEnd(created, seen time.Time) time.Time {
	o := s.cfg.OIDC
	end := seen.Add(o.SessionIdle.D())
	if last := created.Add(o.SessionLifetime.D()); last.Before(end) {
		return last
	}
	return end
}

// setSessionCookie sets the cookie of a session, to end in left, when the
// session would.
func (s *Server) setSessionCookie(w http.ResponseWriter, id string, left time.Duration) {
	// A Max-Age of 0 would make it last until the browser quits.
	s.setCookie(w, sessionCookie, id, max(1, int(left/time.Second)))
}

func (s *Server) cookie(r *http.Request, name string) string {
	c, err := r.Cookie(s.cookieName(name))
	if err != nil {
		return ""
	}
	return c.Value
}
