package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"authelia.com/provider/oauth2"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

const (
	appID       = "https://app.example.org/app"
	appRedirect = "http://127.0.0.1/callback"
)

// appSite serves apps' metadata at app.example.org.
type appSite struct {
	mu    sync.Mutex
	pages map[string]func(http.ResponseWriter)
	asked map[string]int
}

func (a *appSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	page := a.pages[r.URL.Path]
	a.asked[r.URL.Path]++
	a.mu.Unlock()
	if page == nil {
		http.NotFound(w, r)
		return
	}
	page(w)
}

func (a *appSite) set(path string, page func(http.ResponseWriter)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pages[path] = page
}

func (a *appSite) times(path string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.asked[path]
}

func appDocument(id string, change ...func(map[string]any)) map[string]any {
	d := map[string]any{"client_id": id, "client_name": "Test App", "redirect_uris": []string{appRedirect, "https://app.example.org/back"},
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": "none", "application_type": "native"}
	for _, c := range change {
		c(d)
	}
	return d
}

func jsonPage(v any) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
}

// newAppFleet is a fleet with apps, and the site of their metadata, which
// serves appID.
func newAppFleet(t *testing.T, change ...func(*fleet)) (*fleet, *appSite) {
	t.Helper()
	site := &appSite{pages: map[string]func(http.ResponseWriter){}, asked: map[string]int{}}
	site.set("/app", jsonPage(appDocument(appID)))
	f := newFleet(t, append([]func(*fleet){withHTTPS, func(f *fleet) {
		f.cfg.MCP.Enabled = true
		cert, key, roots := testCert(t, "app.example.org")
		ln := f.net.listen("app.example.org:443")
		srv := &http.Server{Handler: site, ReadHeaderTimeout: time.Minute}
		go func() { _ = srv.ServeTLS(ln, cert, key) }()
		t.Cleanup(func() { _ = srv.Close() })
		tr := f.net.transport("192.0.2.80", roots)
		t.Cleanup(tr.CloseIdleConnections)
		f.opts.appFetch = &http.Client{Transport: tr, Timeout: 10 * time.Second}
	}}, change...)...)
	return f, site
}

// noRedirects is a client of the fleet's that stops at a redirect.
func (f *fleet) noRedirects() *http.Client {
	c := f.toolClient()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

type pkce struct{ verifier, challenge string }

func newPKCE() pkce {
	v := secret.New() + secret.New()
	sum := sha256.Sum256([]byte(v))
	return pkce{v, base64.RawURLEncoding.EncodeToString(sum[:])}
}

// authorizeQuery is what an app sends to the authorization endpoint.
func authorizeQuery(client, redirect string, p pkce) url.Values {
	return url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {redirect}, "state": {"state-" + secret.New()[:8]},
		"code_challenge": {p.challenge}, "code_challenge_method": {"S256"}, "scope": {api.ScopePerson}}
}

// startApp sends a browser to the authorization endpoint and returns where it
// was sent.
func (f *fleet) startApp(q url.Values) *url.URL {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), "GET", f.url+authorizePath+"?"+q.Encode(), nil)
	if err != nil {
		f.t.Fatal(err)
	}
	resp, err := f.noRedirects().Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 3 {
		f.t.Fatalf("authorize: %d", resp.StatusCode)
	}
	u, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		f.t.Fatal(err)
	}
	return u
}

// appRequestOf is the request that a browser was sent to connectPage with.
func appRequestOf(t *testing.T, u *url.URL) string {
	t.Helper()
	if u.Path != connectPage || u.Query().Get("request") == "" {
		t.Fatalf("sent to %s", u)
	}
	return u.Query().Get("request")
}

type appDecision struct {
	State    string `json:"state"`
	Redirect string `json:"redirect"`
}

type appTokens struct {
	Access    string `json:"access_token"`
	Refresh   string `json:"refresh_token"`
	ExpiresIn int    `json:"expires_in"`
	Scope     string `json:"scope"`
	Error     string `json:"error"`
}

// postToken sends a form to the token endpoint.
func (f *fleet) postToken(form url.Values) (int, appTokens) {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), "POST", f.url+tokenPath, strings.NewReader(form.Encode()))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := f.toolClient().Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out appTokens
	body, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(body, &out); err != nil {
		f.t.Fatalf("%d %s", resp.StatusCode, body)
	}
	return resp.StatusCode, out
}

// connectApp goes through the whole flow, with p allowing the app.
func (f *fleet) connectApp(p *browser) appTokens {
	f.t.Helper()
	ch := newPKCE()
	q := authorizeQuery(appID, appRedirect, ch)
	id := appRequestOf(f.t, f.startApp(q))
	var d appDecision
	p.expect(200, "POST", "/app-logins/"+id, map[string]any{"accept": true}, &d)
	back, err := url.Parse(d.Redirect)
	if err != nil || d.State != "approved" || !strings.HasPrefix(d.Redirect, appRedirect+"?") || back.Query().Get("state") != q.Get("state") ||
		back.Query().Get("iss") != f.url {
		f.t.Fatalf("%+v %v", d, err)
	}
	status, tok := f.postToken(url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "redirect_uri": {appRedirect},
		"client_id": {appID}, "code_verifier": {ch.verifier}})
	if status != 200 || tok.Access == "" || tok.Refresh == "" {
		f.t.Fatalf("%d %+v", status, tok)
	}
	return tok
}

// bearer adds a token to each request.
type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

// mcpSession is an app's session with the token.
func (f *fleet) mcpSession(token string) *mcp.ClientSession {
	f.t.Helper()
	c := f.toolClient()
	c.Transport = bearer{token, c.Transport}
	s, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(f.t.Context(),
		&mcp.StreamableClientTransport{Endpoint: f.url + mcpPath, HTTPClient: c, DisableStandaloneSSE: true}, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = s.Close() })
	return s
}

// call calls a tool, and decodes what it returns into out. It returns the
// tool's error text.
func call(t *testing.T, s *mcp.ClientSession, name string, args map[string]any, out any) string {
	t.Helper()
	res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return err.Error()
	}
	if res.IsError {
		var text []string
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text = append(text, tc.Text)
			}
		}
		return strings.Join(text, " ")
	}
	if out != nil {
		b, err := json.Marshal(res.StructuredContent)
		if err == nil {
			err = json.Unmarshal(b, out)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return ""
}

func toolNames(t *testing.T, s *mcp.ClientSession) []string {
	t.Helper()
	res, err := s.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, tl := range res.Tools {
		if tl.Annotations == nil || !tl.Annotations.ReadOnlyHint {
			t.Errorf("%s is not marked as only reading", tl.Name)
		}
		out = append(out, tl.Name)
	}
	sort.Strings(out)
	return out
}

// With FLEETD_MCP = False.
func TestAppsOff(t *testing.T) {
	f := newFleet(t, withHTTPS, func(f *fleet) { f.cfg.MCP.Enabled = false })
	for _, path := range []string{authorizePath, resourceMetaPath} {
		resp, err := f.httpDo("GET", path, "")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
	resp, err := f.httpDo("POST", mcpPath, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.Header.Get("WWW-Authenticate") != "" {
		t.Errorf("/mcp: %d %v", resp.StatusCode, resp.Header)
	}
	status, tok := f.postToken(url.Values{"grant_type": {"authorization_code"}, "code": {"x"}, "client_id": {appID}, "code_verifier": {"v"}})
	if status == 200 || tok.Access != "" {
		t.Errorf("%d %+v", status, tok)
	}
	// The pages are told, so that they offer no connected apps.
	olive := f.owner()
	var session webSessionInfo
	olive.get("/session", &session)
	if session.Apps {
		t.Errorf("%+v", session)
	}
	if _, text := olive.request("GET", webPrefix+"/session", nil); strings.Contains(text, `"apps"`) {
		t.Errorf("the session tells of apps that are off: %s", text)
	}
	olive.expect(http.StatusNotFound, "GET", "/apps", nil, nil)
	olive.expect(http.StatusNotFound, "POST", "/apps/x/revoke", nil, nil)
}

// With FLEETD_MCP = True, the pages are told of connected apps.
func TestAppsOn(t *testing.T) {
	f, _ := newAppFleet(t)
	olive := f.owner()
	var session webSessionInfo
	olive.get("/session", &session)
	if !session.Apps {
		t.Errorf("%+v", session)
	}
	var apps struct{ Apps []webAppGrant }
	olive.expect(http.StatusOK, "GET", "/apps", nil, &apps)
	if len(apps.Apps) != 0 {
		t.Errorf("%+v", apps)
	}
}

func TestAppMetadata(t *testing.T) {
	f, _ := newAppFleet(t)
	var as, pr map[string]any
	for path, out := range map[string]*map[string]any{api.MetadataPath: &as, resourceMetaPath: &pr} {
		resp, err := f.httpDo("GET", path, "")
		if err != nil {
			t.Fatal(err)
		}
		err = json.NewDecoder(resp.Body).Decode(out)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s: %d %v", path, resp.StatusCode, err)
		}
	}
	if as["authorization_endpoint"] != f.url+authorizePath || as["client_id_metadata_document_supported"] != true ||
		as["authorization_response_iss_parameter_supported"] != true || fmt.Sprint(as["code_challenge_methods_supported"]) != "[S256]" ||
		fmt.Sprint(as["response_types_supported"]) != "[code]" ||
		fmt.Sprint(as["grant_types_supported"]) != "["+api.GrantDevice+" "+api.GrantClientCredentials+" authorization_code refresh_token]" ||
		fmt.Sprint(as["scopes_supported"]) != "[host person]" {
		t.Errorf("%v", as)
	}
	if pr["resource"] != f.url+mcpPath || fmt.Sprint(pr["authorization_servers"]) != "["+f.url+"]" || fmt.Sprint(pr["scopes_supported"]) != "[person]" {
		t.Errorf("%v", pr)
	}
	// An app learns where to go from the answer to a request without a token.
	resp, err := f.httpDo("POST", mcpPath, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if want := `Bearer resource_metadata="` + f.url + resourceMetaPath + `", scope="person"`; resp.StatusCode != 401 || resp.Header.Get("WWW-Authenticate") != want {
		t.Errorf("%d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
}

// The SDK's client goes through discovery, the metadata document, PKCE, the
// person's consent and the code exchange.
func TestAppConnectsWithTheSDK(t *testing.T) {
	f, site := newAppFleet(t)
	olive := f.owner()
	h := f.joined(olive, "one")
	var asked *webAppInfo
	handler, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		ClientIDMetadataDocumentConfig: &auth.ClientIDMetadataDocumentConfig{URL: appID},
		// A native app listens on a port of its choosing.
		RedirectURL:         "http://127.0.0.1:43117/callback",
		RequestRefreshToken: true,
		Client:              f.toolClient(),
		AuthorizationCodeFetcher: func(_ context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			u, err := url.Parse(args.URL)
			if err != nil {
				return nil, err
			}
			id := appRequestOf(t, f.startApp(u.Query()))
			var info webAppInfo
			olive.get("/app-logins/"+id, &info)
			asked = &info
			var d appDecision
			olive.expect(200, "POST", "/app-logins/"+id, map[string]any{"accept": true}, &d)
			back, err := url.Parse(d.Redirect)
			if err != nil {
				return nil, err
			}
			if !strings.HasPrefix(d.Redirect, "http://127.0.0.1:43117/callback?") {
				return nil, errors.New("sent back to " + d.Redirect)
			}
			return &auth.AuthorizationResult{Code: back.Query().Get("code"), State: back.Query().Get("state"), Iss: back.Query().Get("iss")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(),
		&mcp.StreamableClientTransport{Endpoint: f.url + mcpPath, HTTPClient: f.toolClient(), OAuthHandler: handler, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if asked == nil || asked.Name != "Test App" || asked.ClientID != appID || asked.ClientHost != "app.example.org" ||
		asked.RedirectHost != "127.0.0.1:43117" || asked.Staff {
		t.Errorf("the page showed %+v", asked)
	}
	var who mcpWhoamiOut
	if e := call(t, s, "whoami", nil, &who); e != "" || who.Principal != olive.who.Principal || who.Staff || who.App != appID {
		t.Errorf("%s %+v", e, who)
	}
	var list mcpListOut
	if e := call(t, s, "list_machines", nil, &list); e != "" || list.Total != 1 || list.Machines[0].ID != h.Token.HostID ||
		list.Machines[0].URL != f.url+"/machines/"+h.Token.HostID {
		t.Errorf("%s %+v", e, list)
	}
	if site.times("/app") == 0 {
		t.Error("the metadata was not fetched")
	}
	for _, ev := range []store.Event{store.AppApproved, store.AppToken} {
		got := f.audit(store.AuditFilter{Events: []string{ev.Name}})
		if len(got) != 1 || got[0].Actor.Principal != olive.who.Principal {
			t.Errorf("%s: %+v", ev.Name, got)
		}
	}
}

func TestAppRequestsRefused(t *testing.T) {
	f, site := newAppFleet(t, func(f *fleet) { f.cfg.MCP.ClientDomains = []string{"example.org"} })
	big := appDocument("https://app.example.org/big", func(d map[string]any) { d["client_name"] = strings.Repeat("x", 6000) })
	site.set("/big", jsonPage(big))
	site.set("/text", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/html")
		_ = json.NewEncoder(w).Encode(appDocument("https://app.example.org/text"))
	})
	site.set("/moved", func(w http.ResponseWriter) {
		w.Header().Set("Location", "https://app.example.org/app")
		w.WriteHeader(http.StatusFound)
	})
	site.set("/other", jsonPage(appDocument("https://app.example.org/someone-else")))
	ch := newPKCE()
	for name, q := range map[string]url.Values{
		"not https":           authorizeQuery("http://app.example.org/app", appRedirect, ch),
		"no path":             authorizeQuery("https://app.example.org/", appRedirect, ch),
		"too big":             authorizeQuery("https://app.example.org/big", appRedirect, ch),
		"not JSON":            authorizeQuery("https://app.example.org/text", appRedirect, ch),
		"redirected":          authorizeQuery("https://app.example.org/moved", appRedirect, ch),
		"names another":       authorizeQuery("https://app.example.org/other", appRedirect, ch),
		"missing":             authorizeQuery("https://app.example.org/none", appRedirect, ch),
		"domain not allowed":  authorizeQuery("https://app.example.com/app", appRedirect, ch),
		"redirect not listed": authorizeQuery(appID, "https://elsewhere.example.org/back", ch),
		"host's client":       authorizeQuery(api.PersonClientID, appRedirect, ch),
	} {
		u := f.startApp(q)
		if code := u.Query().Get("error"); u.Path != connectPage || code != connectApp && code != connectRequest || u.Query().Get("request") != "" {
			t.Errorf("%s: sent to %s", name, u)
		}
	}
	if n := site.times("/none"); n != 1 {
		t.Errorf("fetched %d times", n)
	}
}

func TestAppFetchesOnlyPublicAddresses(t *testing.T) {
	f := newFleet(t, withHTTPS, func(f *fleet) { f.cfg.MCP.Enabled = true })
	c := f.srv.appFetcher()
	for _, addr := range []string{"127.0.0.1", "10.1.2.3", "169.254.169.254", "[::1]", "192.168.0.1", "100.64.0.1"} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		req, err := http.NewRequestWithContext(ctx, "GET", "https://"+addr+"/app", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.HTTPClient.Do(req)
		cancel()
		if err == nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, oauth2.ErrSpecialUseAddress) {
			t.Errorf("%s: %v", addr, err)
		}
	}
	if c.HTTPClient.CheckRedirect == nil {
		t.Error("the client follows redirects")
	}
	// A name that leads to such an address is refused at the authorization
	// endpoint.
	u := f.startApp(authorizeQuery("https://localhost/app", appRedirect, newPKCE()))
	if u.Path != connectPage || u.Query().Get("error") == "" {
		t.Errorf("sent to %s", u)
	}
}

func TestAppPKCE(t *testing.T) {
	f, _ := newAppFleet(t)
	olive := f.owner()
	ch := newPKCE()
	// Without PKCE, or with the plain method, the browser is told why. It is
	// not sent to the app before the person signs in.
	for name, change := range map[string]func(url.Values){
		"none":  func(q url.Values) { q.Del("code_challenge"); q.Del("code_challenge_method") },
		"plain": func(q url.Values) { q.Set("code_challenge_method", "plain"); q.Set("code_challenge", ch.verifier) },
	} {
		q := authorizeQuery(appID, appRedirect, ch)
		change(q)
		u := f.startApp(q)
		if u.Path != connectPage || u.Query().Get("error") != connectPKCE {
			t.Errorf("%s: sent to %s", name, u)
		}
	}
	// A code with the wrong verifier gets nothing. The right one gets tokens,
	// once.
	q := authorizeQuery(appID, appRedirect, ch)
	id := appRequestOf(t, f.startApp(q))
	var d appDecision
	olive.expect(200, "POST", "/app-logins/"+id, map[string]any{"accept": true}, &d)
	back, _ := url.Parse(d.Redirect)
	form := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "redirect_uri": {appRedirect}, "client_id": {appID}}
	for _, verifier := range []string{newPKCE().verifier, ""} {
		form.Set("code_verifier", verifier)
		if status, tok := f.postToken(form); status != 400 || tok.Access != "" {
			t.Errorf("%q: %d %+v", verifier, status, tok)
		}
	}
	form.Set("code_verifier", ch.verifier)
	if status, tok := f.postToken(form); status != 200 || tok.Access == "" {
		t.Errorf("%d %+v", status, tok)
	}
	if status, tok := f.postToken(form); status != 400 || tok.Error != "invalid_grant" {
		t.Errorf("again: %d %+v", status, tok)
	}
}

// A request whose answer could not be recorded can be answered again, and
// once answered, not again.
func TestAppAnsweredAgainAfterAFailure(t *testing.T) {
	f, site := newAppFleet(t)
	olive := f.owner()
	const id = "https://app.example.org/fresh"
	doc := jsonPage(appDocument(id))
	up := func(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store"); doc(w) }
	site.set("/fresh", up)
	req := appRequestOf(t, f.startApp(authorizeQuery(id, appRedirect, newPKCE())))
	site.set("/fresh", func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) })
	before := site.times("/fresh")
	if status, body := olive.request("POST", webPrefix+"/app-logins/"+req, map[string]any{"accept": true}); status == 200 || status == 404 ||
		site.times("/fresh") == before {
		t.Fatalf("while the app's description is unavailable: %d %s", status, body)
	}
	site.set("/fresh", up)
	var d appDecision
	olive.expect(200, "POST", "/app-logins/"+req, map[string]any{"accept": true}, &d)
	if d.State != "approved" || !strings.HasPrefix(d.Redirect, appRedirect+"?") {
		t.Errorf("%+v", d)
	}
	olive.expect(404, "POST", "/app-logins/"+req, map[string]any{"accept": true}, nil)
}

// One answer at a time is recorded for a request.
func TestAppRequestClaimedOnce(t *testing.T) {
	var a appRequests
	id := a.add(&appRequest{created: time.Now()})
	r, busy := a.claim(id)
	if r == nil || busy {
		t.Fatal(r, busy)
	}
	if r, busy := a.claim(id); r != nil || !busy {
		t.Error("claimed twice", r, busy)
	}
	a.settle(id, false)
	if r, busy := a.claim(id); r == nil || busy {
		t.Error("not claimed again after a failure", r, busy)
	}
	a.settle(id, true)
	if r, busy := a.claim(id); r != nil || busy || a.get(id) != nil {
		t.Error("claimed after it was answered", r, busy)
	}
}

func TestAppRefusedByThePerson(t *testing.T) {
	f, _ := newAppFleet(t)
	olive := f.owner()
	q := authorizeQuery(appID, appRedirect, newPKCE())
	id := appRequestOf(t, f.startApp(q))
	var d appDecision
	olive.expect(200, "POST", "/app-logins/"+id, map[string]any{"accept": false}, &d)
	back, err := url.Parse(d.Redirect)
	if err != nil || d.State != "refused" || back.Query().Get("error") != "access_denied" || back.Query().Get("code") != "" ||
		back.Query().Get("state") != q.Get("state") {
		t.Fatalf("%+v %v", d, err)
	}
	// It is answered once.
	olive.expect(404, "POST", "/app-logins/"+id, map[string]any{"accept": true}, nil)
	olive.expect(404, "GET", "/app-logins/"+id, nil, nil)
	if got := f.audit(store.AuditFilter{Events: []string{store.AppRefused.Name}}); len(got) != 1 || got[0].Actor.Principal != olive.who.Principal {
		t.Errorf("%+v", got)
	}
	if got := f.audit(store.AuditFilter{Events: []string{store.AppApproved.Name}}); len(got) != 0 {
		t.Errorf("%+v", got)
	}
}

func TestAppTokens(t *testing.T) {
	f, _ := newAppFleet(t)
	olive := f.owner()
	tok := f.connectApp(olive)
	if tok.ExpiresIn <= 0 || tok.ExpiresIn > int(api.PersonTokenLife/time.Second) || tok.Scope != api.ScopePerson {
		t.Errorf("%+v", tok)
	}
	s := f.mcpSession(tok.Access)
	if e := call(t, s, "whoami", nil, nil); e != "" {
		t.Fatal(e)
	}
	// The token is for /mcp only, and only an app's access token is good
	// there. A refresh token is good at neither.
	for name, token := range map[string]string{"access": tok.Access, "refresh": tok.Refresh} {
		req, _ := http.NewRequestWithContext(t.Context(), "GET", f.url+api.MachinesPath, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := f.toolClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Errorf("the API with the %s token: %d", name, resp.StatusCode)
		}
	}
	tool := f.reader(olive)
	h := f.joined(olive, "one")
	for name, token := range map[string]string{"a tool's": tool.Login.AccessToken, "a host's": h.Token.AccessToken, "an app's refresh": tok.Refresh,
		"none at all": "x"} {
		req, _ := http.NewRequestWithContext(t.Context(), "POST", f.url+mcpPath, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := f.toolClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 401 || !strings.Contains(resp.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
			t.Errorf("%s: %d %q", name, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}
	// Refreshing rotates the refresh token. The old one, used again soon
	// after, is refused; the new one still works.
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh}, "client_id": {appID}}
	status, again := f.postToken(refresh)
	if status != 200 || again.Access == "" || again.Refresh == "" || again.Refresh == tok.Refresh {
		t.Fatalf("%d %+v", status, again)
	}
	if e := call(t, f.mcpSession(again.Access), "whoami", nil, nil); e != "" {
		t.Fatal(e)
	}
	if status, out := f.postToken(refresh); status != 400 || out.Error != "invalid_grant" {
		t.Errorf("the old refresh token: %d %+v", status, out)
	}
	refresh.Set("refresh_token", again.Refresh)
	status, third := f.postToken(refresh)
	if status != 200 || third.Refresh == "" {
		t.Fatalf("after a reuse soon after: %d %+v", status, third)
	}
	if e := call(t, f.mcpSession(third.Access), "whoami", nil, nil); e != "" {
		t.Fatal(e)
	}
	// Used again later, it ends the grant.
	f.ageRotated(store.RefreshReuseGrace)
	if status, _ := f.postToken(refresh); status != 400 {
		t.Errorf("the old refresh token later: %d", status)
	}
	refresh.Set("refresh_token", third.Refresh)
	if status, _ := f.postToken(refresh); status != 400 {
		t.Errorf("after reuse: %d", status)
	}
	if f.mcpWorks(third.Access) {
		t.Error("the access token works after reuse")
	}
}

// mcpWorks reports whether an MCP client can connect with token.
func (f *fleet) mcpWorks(token string) bool {
	c := f.toolClient()
	c.Transport = bearer{token, c.Transport}
	s, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(f.t.Context(),
		&mcp.StreamableClientTransport{Endpoint: f.url + mcpPath, HTTPClient: c, DisableStandaloneSSE: true}, nil)
	if err == nil {
		_ = s.Close()
	}
	return err == nil
}

// ageRotated moves the rotation of every rotated refresh token back by d.
func (f *fleet) ageRotated(d time.Duration) {
	f.t.Helper()
	f.exec(`UPDATE app_tokens SET rotated_at = rotated_at - ? WHERE rotated_at != 0`, d.Milliseconds())
}

// exec changes the database as the service could not.
func (f *fleet) exec(query string, args ...any) {
	f.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.cfg.DataDir, store.FileName)+"?_pragma=busy_timeout(10000)")
	if err != nil {
		f.t.Fatal(err)
	}
	_, err = db.ExecContext(f.t.Context(), query, args...)
	if err := errors.Join(err, db.Close()); err != nil {
		f.t.Fatal(err)
	}
}

// seenAt is when a browser's session was last used, in milliseconds.
func (f *fleet) seenAt(p *browser) int64 {
	f.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.cfg.DataDir, store.FileName)+"?mode=ro")
	if err != nil {
		f.t.Fatal(err)
	}
	var at int64
	err = db.QueryRowContext(f.t.Context(), `SELECT seen_at FROM sessions WHERE id_hash = ?`, store.SessionHash(p.cookie)).Scan(&at)
	if err := errors.Join(err, db.Close()); err != nil {
		f.t.Fatal(err)
	}
	return at
}

// refreshes reports whether an app's refresh token gets new tokens.
func (f *fleet) refreshes(refresh string) (appTokens, bool) {
	f.t.Helper()
	status, out := f.postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {appID}})
	if status != 200 && (status != 400 || out.Error != "invalid_grant") {
		f.t.Errorf("refreshing: %d %+v", status, out)
	}
	return out, status == 200
}

// An app's access does not depend on the browser session that allowed it,
// and does not keep that session in use.
func TestAppOutlivesTheSession(t *testing.T) {
	f, _ := newAppFleet(t)
	olive := f.owner()
	tok := f.connectApp(olive)
	f.exec(`UPDATE sessions SET seen_at = seen_at - 600000`)
	seen := f.seenAt(olive)
	if e := call(t, f.mcpSession(tok.Access), "whoami", nil, nil); e != "" {
		t.Fatal(e)
	}
	again, ok := f.refreshes(tok.Refresh)
	if !ok {
		t.Fatal("refreshing failed")
	}
	if got := f.seenAt(olive); got != seen {
		t.Errorf("the session was last used at %d, not %d", got, seen)
	}
	// Signing out, or the session ending, leaves the app as it was.
	olive.post("/logout", nil)
	if !f.mcpWorks(again.Access) {
		t.Error("the access token stopped working at sign-out")
	}
	other := f.connectApp(f.owner())
	f.exec(`UPDATE sessions SET created_at = created_at - ?, seen_at = seen_at - ?`, (31 * 24 * time.Hour).Milliseconds(),
		(31 * 24 * time.Hour).Milliseconds())
	if status, _ := f.owner().request("GET", webPrefix+"/session", nil); status != 200 {
		t.Fatal(status)
	}
	for _, tok := range []appTokens{again, other} {
		if !f.mcpWorks(tok.Access) {
			t.Error("an access token stopped working with its session")
		}
		if _, ok := f.refreshes(tok.Refresh); !ok {
			t.Error("a refresh token stopped working with its session")
		}
	}
}

// An app's access ends when it is idle for too long, and at the latest a
// fixed time after the person allowed it.
func TestAppAccessEnds(t *testing.T) {
	f, _ := newAppFleet(t)
	olive := f.owner()
	idle, lifetime := f.connectApp(olive), f.connectApp(olive)
	var apps struct{ Apps []webAppGrant }
	olive.expect(200, "GET", "/apps", nil, &apps)
	if len(apps.Apps) != 2 {
		t.Fatalf("%+v", apps)
	}
	for _, a := range apps.Apps {
		if want := a.ApprovedAt.Add(f.srv.cfg.MCP.AppIdle.D()); a.EndsAt.Sub(want).Abs() > time.Minute || a.Person.Principal != olive.who.Principal ||
			a.ClientHost != "app.example.org" || a.App == "" {
			t.Errorf("%+v", a)
		}
	}
	f.exec(`UPDATE app_grants SET used_at = used_at - ? WHERE request_id = (SELECT request_id FROM app_tokens WHERE kind = 'refresh' LIMIT 1)`,
		(f.srv.cfg.MCP.AppIdle.D() + time.Minute).Milliseconds())
	f.exec(`UPDATE app_grants SET used_at = ?, expires_at = ? WHERE used_at > ?`, time.Now().UnixMilli(), time.Now().Add(-time.Second).UnixMilli(),
		time.Now().Add(-time.Hour).UnixMilli())
	for name, tok := range map[string]appTokens{"idle": idle, "past its lifetime": lifetime} {
		if f.mcpWorks(tok.Access) {
			t.Errorf("%s: the access token works", name)
		}
		if _, ok := f.refreshes(tok.Refresh); ok {
			t.Errorf("%s: the refresh token works", name)
		}
	}
	olive.expect(200, "GET", "/apps", nil, &apps)
	if len(apps.Apps) != 0 {
		t.Errorf("%+v", apps)
	}
	reasons := appRevokedReasons(f)
	slices.Sort(reasons)
	if want := []string{"it reached the end of its lifetime", "it was not used for too long"}; !slices.Equal(reasons, want) {
		t.Errorf("audited %q, want %q", reasons, want)
	}
}

// appRevokedReasons returns the reasons of the audited ends of grants.
func appRevokedReasons(f *fleet) []string {
	var out []string
	for _, e := range f.audit(store.AuditFilter{Events: []string{store.AppRevoked.Name}}) {
		var fields struct{ Reason string }
		if err := json.Unmarshal(e.Fields, &fields); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, fields.Reason)
	}
	return out
}

// Using an app moves the end of its grant for being idle.
func TestAppUseKeepsTheGrant(t *testing.T) {
	f, _ := newAppFleet(t)
	olive := f.owner()
	tok := f.connectApp(olive)
	idle := f.srv.cfg.MCP.AppIdle.D()
	f.exec(`UPDATE app_grants SET used_at = used_at - ?`, (idle - time.Minute).Milliseconds())
	if !f.mcpWorks(tok.Access) {
		t.Fatal("the access token does not work")
	}
	var apps struct{ Apps []webAppGrant }
	olive.expect(200, "GET", "/apps", nil, &apps)
	if len(apps.Apps) != 1 || time.Until(apps.Apps[0].EndsAt) < idle-time.Hour {
		t.Fatalf("after its use, %+v", apps)
	}
	f.exec(`UPDATE app_grants SET used_at = used_at - ?`, (idle - time.Minute).Milliseconds())
	if _, ok := f.refreshes(tok.Refresh); !ok {
		t.Fatal("the refresh token does not work")
	}
	olive.expect(200, "GET", "/apps", nil, &apps)
	if len(apps.Apps) != 1 || time.Until(apps.Apps[0].EndsAt) < idle-time.Hour {
		t.Fatalf("after a refresh, %+v", apps)
	}
}

// A rotated refresh token that comes back after the grace ends the grant, as
// people see it too, and the end is audited.
func TestAppRefreshReuseEndsTheGrant(t *testing.T) {
	f, _ := newAppFleet(t)
	olive := f.owner()
	tok := f.connectApp(olive)
	again, ok := f.refreshes(tok.Refresh)
	if !ok {
		t.Fatal("the refresh token does not work")
	}
	f.ageRotated(time.Minute)
	if _, ok := f.refreshes(tok.Refresh); ok {
		t.Fatal("the rotated refresh token works")
	}
	if f.mcpWorks(again.Access) {
		t.Error("the newest access token works")
	}
	if _, ok := f.refreshes(again.Refresh); ok {
		t.Error("the newest refresh token works")
	}
	var apps struct{ Apps []webAppGrant }
	olive.expect(200, "GET", "/apps", nil, &apps)
	if len(apps.Apps) != 0 {
		t.Errorf("still listed: %+v", apps)
	}
	if r := appRevokedReasons(f); len(r) != 1 || !strings.Contains(r[0], "used again") {
		t.Errorf("audited %q", r)
	}
}

// A grant approved in a browser signed in before the person's last sign-in
// has the groups of the last sign-in.
func TestAppApprovedFromAnOlderSignIn(t *testing.T) {
	f, _ := newAppFleet(t)
	old := f.staff()
	f.signIn("stan", "members")
	tok := f.connectApp(old)
	var who mcpWhoamiOut
	if e := call(t, f.mcpSession(tok.Access), "whoami", nil, &who); e != "" {
		t.Fatal(e)
	}
	if who.Staff {
		t.Error("the app has staff powers, which the last sign-in did not give")
	}
	// The other way round: the last sign-in gave staff, and a grant from it
	// carries that, so an app approved in the older browser has it too.
	member := f.signIn("sam", "members")
	f.connectApp(f.signIn("sam", "staff"))
	tok = f.connectApp(member)
	if e := call(t, f.mcpSession(tok.Access), "whoami", nil, &who); e != "" {
		t.Fatal(e)
	}
	if !who.Staff {
		t.Error("the app lacks the staff powers of the last sign-in")
	}
}

// A person sees and revokes their own apps; staff see and revoke anyone's.
// Revoking ends the app's tokens at once.
func TestAppRevoked(t *testing.T) {
	f, _ := newAppFleet(t)
	olive, otto, stan := f.owner(), f.signIn("otto", "members"), f.staff()
	mine, theirs, other := f.connectApp(olive), f.connectApp(otto), f.connectApp(olive)
	var apps struct{ Apps []webAppGrant }
	otto.expect(200, "GET", "/apps", nil, &apps)
	if len(apps.Apps) != 1 || apps.Apps[0].Person.Principal != otto.who.Principal {
		t.Fatalf("%+v", apps)
	}
	ottos := apps.Apps[0].ID
	otto.expect(403, "GET", "/apps?everyone=true", nil, nil)
	olive.expect(200, "GET", "/apps", nil, &apps)
	if len(apps.Apps) != 2 || slices.ContainsFunc(apps.Apps, func(a webAppGrant) bool { return a.ID == ottos }) {
		t.Fatalf("%+v", apps)
	}
	olive.expect(404, "POST", "/apps/"+ottos+"/revoke", nil, nil)
	if !f.mcpWorks(theirs.Access) {
		t.Fatal("another's revoke ended it")
	}
	// The newest first: other, then mine.
	olive.expect(200, "POST", "/apps/"+apps.Apps[1].ID+"/revoke", nil, nil)
	if f.mcpWorks(mine.Access) {
		t.Error("the access token works after it was revoked")
	}
	if _, ok := f.refreshes(mine.Refresh); ok {
		t.Error("the refresh token works after it was revoked")
	}
	if !f.mcpWorks(other.Access) {
		t.Error("revoking one app ended another")
	}
	stan.expect(200, "GET", "/apps?everyone=true", nil, &apps)
	if len(apps.Apps) != 2 {
		t.Fatalf("%+v", apps)
	}
	stan.expect(200, "POST", "/apps/"+ottos+"/revoke", nil, nil)
	if f.mcpWorks(theirs.Access) {
		t.Error("the access token works after staff revoked it")
	}
	if _, ok := f.refreshes(theirs.Refresh); ok {
		t.Error("the refresh token works after staff revoked it")
	}
	got := f.audit(store.AuditFilter{Events: []string{store.AppRevoked.Name}})
	if len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	for _, e := range got {
		if e.Actor.Principal != olive.who.Principal && e.Actor.Principal != stan.who.Principal {
			t.Errorf("%+v", e)
		}
	}
}

// Staff rights of an app's access follow the person's latest sign-in, and
// last no longer than a session may.
func TestAppStaffRights(t *testing.T) {
	f, _ := newAppFleet(t)
	tok := f.connectApp(f.staff())
	staffNow := func() bool {
		t.Helper()
		var who mcpWhoamiOut
		if e := call(t, f.mcpSession(tok.Access), "whoami", nil, &who); e != "" {
			t.Fatal(e)
		}
		return who.Staff
	}
	if !staffNow() {
		t.Fatal("not staff")
	}
	f.exec(`UPDATE app_grants SET groups_at = groups_at - ?`, (f.srv.cfg.OIDC.SessionLifetime.D() + time.Minute).Milliseconds())
	if staffNow() {
		t.Error("staff after a session's lifetime")
	}
	f.staff()
	if !staffNow() {
		t.Error("not staff after signing in again")
	}
	f.signIn("stan", "members")
	if staffNow() {
		t.Error("staff after signing in without the group")
	}
}

// Refreshes at the same moment with the same refresh token: one gets tokens,
// and the others are refused without ending its grant.
func TestAppRefreshesAtOnce(t *testing.T) {
	f, _ := newAppFleet(t)
	tok := f.connectApp(f.owner())
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.Refresh}, "client_id": {appID}}
	const n = 6
	type result struct {
		status int
		tok    appTokens
		err    error
	}
	results := make(chan result, n)
	start := make(chan struct{})
	for range n {
		go func() {
			<-start
			var r result
			req, err := http.NewRequestWithContext(t.Context(), "POST", f.url+tokenPath, strings.NewReader(form.Encode()))
			if err == nil {
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				var resp *http.Response
				if resp, err = f.toolClient().Do(req); err == nil {
					r.status = resp.StatusCode
					err = errors.Join(json.NewDecoder(resp.Body).Decode(&r.tok), resp.Body.Close())
				}
			}
			r.err = err
			results <- r
		}()
	}
	close(start)
	var won []appTokens
	for range n {
		r := <-results
		switch {
		case r.err != nil:
			t.Error(r.err)
		case r.status == 200:
			won = append(won, r.tok)
		case r.status != 400:
			t.Errorf("%d %+v", r.status, r.tok)
		}
	}
	if len(won) != 1 {
		t.Fatalf("%d got tokens", len(won))
	}
	if e := call(t, f.mcpSession(won[0].Access), "whoami", nil, nil); e != "" {
		t.Error(e)
	}
	form.Set("refresh_token", won[0].Refresh)
	if status, out := f.postToken(form); status != 200 || out.Access == "" {
		t.Errorf("the new refresh token: %d %+v", status, out)
	}
}

func TestAppTokenExpires(t *testing.T) {
	f, _ := newAppFleet(t)
	tok := f.connectApp(f.owner())
	// The stored expiry is what the library enforces.
	_, req, err := f.srv.oauth.IntrospectToken(t.Context(), tok.Access, oauth2.AccessToken, &oauth2.DefaultSession{}, api.ScopePerson)
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(req.GetSession().GetExpiresAt(oauth2.AccessToken)); left <= 0 || left > api.PersonTokenLife {
		t.Errorf("%v left", left)
	}
	if !slices.Equal(req.GetGrantedResource(), oauth2.Arguments{f.url + mcpPath}) {
		t.Errorf("for %v", req.GetGrantedResource())
	}
	if got := req.GetSession().GetExpiresAt(oauth2.RefreshToken); !got.IsZero() && time.Until(got) > f.srv.cfg.MCP.AppIdle.D() {
		t.Errorf("refresh until %v", got)
	}
}

var personTools = []string{"get_machine", "list_machines", "machine_audit", "machine_logs", "whoami"}
var staffTools = []string{"configuration_status", "fleet_activity", "get_machine", "list_machines", "machine_audit", "machine_logs",
	"pending_approvals", "update_rollouts", "whoami"}

// visible is a fleet with a machine of Olive's, one of Stan's, who is staff,
// and one that waits for staff, each with an app connected.
type visible struct {
	f                     *fleet
	olive, stan           *browser
	mine, theirs, waiting string
	asOlive, asStan       *mcp.ClientSession
}

func newVisible(t *testing.T) *visible {
	f, _ := newAppFleet(t)
	v := &visible{f: f, olive: f.owner(), stan: f.staff()}
	mine, theirs := f.joined(v.olive, "mine"), f.joined(v.stan, "theirs")
	v.mine, v.theirs, v.waiting = mine.Token.HostID, theirs.Token.HostID, f.awaiting("waiting").Token.HostID
	if _, err := mine.SendLogs(t.Context(), api.LogBatch{StreamID: "s", Source: "agent", First: 1,
		Lines: []api.LogLine{{Time: time.Now(), Text: "started"}, {Time: time.Now(), Text: "Remote owner is alice@example.org"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := theirs.SendLogs(t.Context(), api.LogBatch{StreamID: "s", Source: "agent", First: 1, Lines: []api.LogLine{{Time: time.Now(), Text: "x"}}}); err != nil {
		t.Fatal(err)
	}
	v.asOlive, v.asStan = f.mcpSession(f.connectApp(v.olive).Access), f.mcpSession(f.connectApp(v.stan).Access)
	return v
}

func TestMCPOwnerSeesOwnMachines(t *testing.T) {
	v := newVisible(t)
	if got := toolNames(t, v.asOlive); !slices.Equal(got, personTools) {
		t.Errorf("olive's tools %v", got)
	}
	var list mcpListOut
	if e := call(t, v.asOlive, "list_machines", nil, &list); e != "" || list.Total != 1 || list.Machines[0].ID != v.mine {
		t.Errorf("%s %+v", e, list)
	}
	if e := call(t, v.asOlive, "list_machines", map[string]any{"owner": "stan"}, nil); !strings.Contains(e, "Only staff") {
		t.Errorf("%q", e)
	}
	var m mcpMachineOut
	if e := call(t, v.asOlive, "get_machine", map[string]any{"id": v.mine}, &m); e != "" || m.ID != v.mine || m.URL == "" {
		t.Errorf("%s %+v", e, m)
	}
	// Job owners' names are hidden from the machine's owner, as on the page.
	var logs mcpLogsOut
	if e := call(t, v.asOlive, "machine_logs", map[string]any{"id": v.mine}, &logs); e != "" || logs.Source != "agent" ||
		len(logs.Lines) != 2 || logs.Lines[1].Text != "Remote owner is a user" {
		t.Errorf("%s %+v", e, logs)
	}
	var audit mcpAuditOut
	if e := call(t, v.asOlive, "machine_audit", map[string]any{"id": v.mine}, &audit); e != "" || audit.Total == 0 || len(audit.Entries) == 0 {
		t.Errorf("%s %+v", e, audit)
	}
}

func TestMCPPages(t *testing.T) {
	v := newVisible(t)
	for _, offset := range []int64{1, 2, 1 << 40, 9223372036854775800, 9223372036854775807} {
		var list mcpListOut
		if e := call(t, v.asStan, "list_machines", map[string]any{"offset": offset, "limit": 200}, &list); e != "" || list.Total != 3 ||
			len(list.Machines) != max(0, 3-int(min(offset, 3))) || list.NextOffset != 0 {
			t.Errorf("offset %d: %s %+v", offset, e, list)
		}
	}
	var list mcpListOut
	if e := call(t, v.asStan, "list_machines", map[string]any{"limit": 2}, &list); e != "" || len(list.Machines) != 2 || list.NextOffset != 2 {
		t.Errorf("%s %+v", e, list)
	}
	if e := call(t, v.asStan, "list_machines", map[string]any{"offset": -1}, nil); !strings.Contains(e, "negative") {
		t.Errorf("%q", e)
	}
	for _, c := range []struct{ offset, limit, n, start, end int }{
		{0, 50, 3, 0, 3}, {2, 50, 3, 2, 3}, {3, 50, 3, 3, 3}, {9223372036854775800, 200, 3, 3, 3}, {1, 9223372036854775807, 3, 1, 3}, {-5, 2, 3, 0, 2},
	} {
		if start, end := pageOf(c.offset, c.limit, c.n); start != c.start || end != c.end {
			t.Errorf("%+v: %d %d", c, start, end)
		}
	}
}

// A tool that stops with a panic returns an error, and the service goes on.
func TestMCPToolPanics(t *testing.T) {
	f, _ := newAppFleet(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	tool(f.srv, srv, false, &mcp.Tool{Name: "stops"}, func(context.Context, *mcpCall, mcpNone) (mcpWhoamiOut, error) { panic("stopped") })
	tool(f.srv, srv, false, &mcp.Tool{Name: "whoami"}, f.srv.mcpWhoami)
	f.srv.mcp = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, DisableLocalhostProtection: true})
	s := f.mcpSession(f.connectApp(f.owner()).Access)
	for range 2 {
		if e := call(t, s, "stops", nil, nil); !strings.Contains(e, "could not answer") {
			t.Errorf("%q", e)
		}
		if e := call(t, s, "whoami", nil, nil); e != "" {
			t.Error(e)
		}
	}
}

func TestMCPOwnerSeesNoOtherMachines(t *testing.T) {
	v := newVisible(t)
	for _, id := range []string{v.theirs, v.waiting, "h-nothere"} {
		for _, name := range []string{"get_machine", "machine_logs", "machine_audit"} {
			if e := call(t, v.asOlive, name, map[string]any{"id": id}, nil); e != errNoMachine.Error() {
				t.Errorf("%s %s: %q", name, id, e)
			}
		}
	}
	for _, name := range []string{"pending_approvals", "update_rollouts", "fleet_activity", "configuration_status"} {
		if e := call(t, v.asOlive, name, nil, nil); e == "" {
			t.Errorf("olive called %s", name)
		}
	}
	// The attempts at Stan's machine are in the audit log.
	if got := v.f.audit(store.AuditFilter{Events: []string{store.AccessRefused.Name}, HostID: v.theirs}); len(got) == 0 {
		t.Error("no refusal noted")
	}
}

func TestMCPStaffSeeEveryMachine(t *testing.T) {
	v := newVisible(t)
	if got := toolNames(t, v.asStan); !slices.Equal(got, staffTools) {
		t.Errorf("staff's tools %v", got)
	}
	for _, c := range []struct {
		args map[string]any
		want []string
	}{
		{nil, []string{v.mine, v.theirs, v.waiting}},
		{map[string]any{"owner": "olive"}, []string{v.mine}},
		{map[string]any{"needs_approval": true}, []string{v.waiting}},
		{map[string]any{"mine": true}, []string{v.theirs}},
		{map[string]any{"state": "awaiting"}, []string{v.waiting}},
	} {
		var list mcpListOut
		e := call(t, v.asStan, "list_machines", c.args, &list)
		var got []string
		for _, m := range list.Machines {
			got = append(got, m.ID)
		}
		sort.Strings(got)
		sort.Strings(c.want)
		if e != "" || !slices.Equal(got, c.want) {
			t.Errorf("%v: %s %v", c.args, e, got)
		}
	}
	var list mcpListOut
	if e := call(t, v.asStan, "list_machines", map[string]any{"limit": 1}, &list); e != "" || len(list.Machines) != 1 || list.NextOffset != 1 || list.Total != 3 {
		t.Errorf("%s %+v", e, list)
	}
	var m mcpMachineOut
	if e := call(t, v.asStan, "get_machine", map[string]any{"id": v.mine}, &m); e != "" || m.OwnerPrincipal != v.olive.who.Principal {
		t.Errorf("%s %+v", e, m)
	}
	var logs mcpLogsOut
	if e := call(t, v.asStan, "machine_logs", map[string]any{"id": v.mine, "tail": 1}, &logs); e != "" || len(logs.Lines) != 1 ||
		logs.Lines[0].Text != "Remote owner is alice@example.org" {
		t.Errorf("%s %+v", e, logs)
	}
	var audit mcpAuditOut
	if e := call(t, v.asStan, "machine_audit", map[string]any{"id": v.mine, "limit": 1}, &audit); e != "" || len(audit.Entries) != 1 {
		t.Errorf("%s %+v", e, audit)
	}
}

func TestMCPStaffTools(t *testing.T) {
	v := newVisible(t)
	url := v.f.url
	var approvals mcpApprovalsOut
	if e := call(t, v.asStan, "pending_approvals", nil, &approvals); e != "" || approvals.Total != 1 || approvals.Machines[0].ID != v.waiting ||
		approvals.URL != url+"/approvals" {
		t.Errorf("%s %+v", e, approvals)
	}
	var updates mcpUpdatesOut
	if e := call(t, v.asStan, "update_rollouts", nil, &updates); e != "" || updates.URL == "" {
		t.Errorf("%s %+v", e, updates)
	}
	var activity mcpActivityOut
	if e := call(t, v.asStan, "fleet_activity", map[string]any{"period": "7d"}, &activity); e != "" || activity.Machines < 2 ||
		len(activity.Busiest) != activity.Machines {
		t.Errorf("%s %+v", e, activity)
	}
	if e := call(t, v.asStan, "fleet_activity", map[string]any{"period": "1y"}, nil); e == "" {
		t.Error("a year of activity")
	}
	var conf mcpConfigurationOut
	if e := call(t, v.asStan, "configuration_status", nil, &conf); e != "" || conf.Commit == "" || conf.Counts.Profiles != 2 || len(conf.Profiles) != 2 {
		t.Errorf("%s %+v", e, conf)
	}
}

// dump is every row of the database but the sessions', which note when each
// was used, and how far the journal has copied the audit log, which it does
// in the background.
func dump(t *testing.T, f *fleet) map[string][]string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+f.cfg.DataDir+"/"+store.FileName+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(t.Context(), `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT IN ('sessions', 'journaled')`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	_ = rows.Close()
	out := map[string][]string{}
	for _, table := range tables {
		rows, err := db.QueryContext(t.Context(), `SELECT * FROM "`+table+`"`) //nolint:gosec // the database's own table names
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			out[table] = append(out[table], fmt.Sprint(vals...))
		}
		_ = rows.Close()
		sort.Strings(out[table])
	}
	return out
}

func TestMCPToolsOnlyRead(t *testing.T) {
	f, _ := newAppFleet(t)
	stan := f.staff()
	h := f.joined(stan, "one")
	f.awaiting("waiting")
	s := f.mcpSession(f.connectApp(stan).Access)
	if got := toolNames(t, s); !slices.Equal(got, staffTools) {
		t.Fatalf("tools %v", got)
	}
	before := dump(t, f)
	args := map[string]map[string]any{"get_machine": {"id": h.Token.HostID}, "machine_logs": {"id": h.Token.HostID, "source": "agent"},
		"machine_audit": {"id": h.Token.HostID}}
	for _, name := range staffTools {
		call(t, s, name, args[name], nil)
	}
	after := dump(t, f)
	for table, rows := range before {
		if !slices.Equal(rows, after[table]) {
			t.Errorf("%s changed:\n%v\n%v", table, rows, after[table])
		}
	}
	for table := range after {
		if _, ok := before[table]; !ok {
			t.Errorf("%s appeared", table)
		}
	}
}

func TestMCPRoutesKeepToTheRules(t *testing.T) {
	for _, rt := range []route{
		{"", "/api/v1/other", mcpReader, func(http.ResponseWriter, *http.Request, *request) {}},
		{"", mcpPath, signedIn, func(http.ResponseWriter, *http.Request, *request) {}},
		{"GET", mcpPath, mcpReader | byToken, func(http.ResponseWriter, *http.Request, *request) {}},
	} {
		if rt.check() == nil {
			t.Errorf("%s %s %d was let through", rt.method, rt.path, rt.access)
		}
	}
	f, _ := newAppFleet(t)
	n := 0
	for _, rt := range f.srv.routes() {
		if rt.path == mcpPath {
			n++
		}
		if err := rt.check(); err != nil {
			t.Error(err)
		}
	}
	if n != 1 {
		t.Errorf("%d routes of %s", n, mcpPath)
	}
}
