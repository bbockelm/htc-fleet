package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/internal/fleetd/testhost"
	"github.com/htcondor/htc-fleet/release"
)

// rules is who may use each route, written down a second time on purpose: a
// route that is added or changed must be added or changed here too.
var rules = map[string]access{
	"GET /healthz":                            anyone,
	"GET /login":                              anyone,
	"GET /login/callback":                     visitor,
	"GET /install.sh":                         anyone,
	"GET /install.ps1":                        anyone,
	"GET /download/{file}":                    anyone,
	"GET /download/packages/{file}":           anyone,
	"GET /release-keys":                       anyone,
	"GET /repo/{file}":                        anyone,
	"GET /repo/rpm/{rpm...}":                  anyone,
	"GET /repo/deb/{deb...}":                  anyone,
	"POST /webhook/git":                       anyone,
	"GET " + api.MetadataPath:                 anyone,
	"POST /oauth/register":                    anyone,
	"POST /oauth/device":                      anyone,
	"POST /oauth/token":                       anyone,
	" /oauth/":                                anyone,
	"GET /api/v1/host/state":                  anyMachine,
	"GET /api/v1/host/desired":                machine,
	"POST /api/v1/host/status":                machine,
	"POST /api/v1/host/pool-token":            machine,
	"POST /api/v1/host/audit":                 machine,
	"POST /api/v1/host/logs":                  machine,
	"POST /api/v1/distress":                   anyone,
	"POST /api/v1/host/activity":              machine,
	"GET /api/v1/machines":                    signedIn | byToken,
	"GET /api/v1/machines/{id}":               ownerOrStaff | byToken,
	"GET /api/v1/machines/{id}/logs":          ownerOrStaff | byToken,
	"GET /api/v1/machines/{id}/logs/download": ownerOrStaff | byToken,
	" /api/":                                  anyone,
	"GET /web/v1/session":                     visitor,
	"GET /web/v1/me":                          signedIn,
	"POST /web/v1/logout":                     signedIn,
	"GET /web/v1/machines":                    signedIn,
	"GET /web/v1/machines/activity":           signedIn,
	"GET /web/v1/enrollments/{code}":          signedIn,
	"POST /web/v1/enrollments/{code}":         signedIn,
	"GET /web/v1/tool-logins/{code}":          signedIn,
	"POST /web/v1/tool-logins/{code}":         signedIn,
	"GET /web/v1/machines/{id}":               ownerOrStaff,
	"GET /web/v1/machines/{id}/audit":         ownerOrStaff,
	"GET /web/v1/machines/{id}/activity":      ownerOrStaff,
	"GET /web/v1/machines/{id}/audit/export":  ownerOrStaff,
	"GET /web/v1/machines/{id}/logs":          ownerOrStaff,
	"GET /web/v1/machines/{id}/logs/download": ownerOrStaff,
	"POST /web/v1/machines/{id}/label":        ownerOrStaff,
	"POST /web/v1/machines/{id}/values":       ownerOrStaff,
	"POST /web/v1/machines/{id}/test":         ownerOrStaff,
	"POST /web/v1/machines/{id}/revoke":       ownerOrStaff,
	"POST /web/v1/machines/{id}/suspended":    staffOnly,
	"POST /web/v1/machines/{id}/auto-update":  ownerOrStaff,
	"POST /web/v1/machines/{id}/update-now":   ownerOrStaff,
	"GET /web/v1/machines/{id}/profile":       staffOnly,
	"POST /web/v1/machines/{id}/profile":      staffOnly,
	"GET /web/v1/fleet":                       staffOnly,
	"GET /web/v1/fleet/activity":              staffOnly,
	"POST /web/v1/fleet/activity":             staffOnly,
	"POST /web/v1/fleet/activity/days":        staffOnly,
	"GET /web/v1/approvals":                   signedIn,
	"POST /web/v1/approvals/{id}":             signedIn,
	"POST /web/v1/machines/{id}/unenroll":     signedIn,
	"POST /web/v1/machines/{id}/sponsor":      ownerOrStaff,
	"GET /web/v1/appointments":                signedIn,
	"GET /web/v1/appointments/people":         signedIn,
	"POST /web/v1/appointments":               signedIn,
	"POST /web/v1/appointments/end":           signedIn,
	"POST /web/v1/keys/check":                 staffOnly,
	"GET /web/v1/grants":                      staffOnly,
	"POST /web/v1/grants":                     staffOnly,
	"POST /web/v1/grants/withdraw":            staffOnly,
	"GET /web/v1/people":                      staffOnly,
	"GET /web/v1/teams":                       signedIn,
	"POST /web/v1/teams":                      signedIn,
	"GET /web/v1/teams/{team}":                signedIn,
	"POST /web/v1/teams/{team}/ask":           signedIn,
	"POST /web/v1/teams/{team}/decide":        signedIn,
	"POST /web/v1/teams/{team}/leave":         signedIn,
	"POST /web/v1/teams/{team}/remove":        signedIn,
	"POST /web/v1/teams/{team}/lead":          signedIn,
	"POST /web/v1/teams/{team}/visible":       staffOnly,
	"POST /web/v1/teams/{team}/rename":        staffOnly,
	"POST /web/v1/teams/{team}/delete":        staffOnly,
	"POST /web/v1/teams/{team}/institution":   signedIn,
	"POST /web/v1/teams/{team}/place":         staffOnly,
	"GET /web/v1/machines/{id}/team":          ownerOrStaff,
	"POST /web/v1/machines/{id}/team":         ownerOrStaff,
	"GET /web/v1/institutions":                signedIn,
	"POST /web/v1/institutions":               staffOnly,
	"GET /web/v1/institutions/{inst}":         signedIn,
	"POST /web/v1/institutions/{inst}/admins": staffOnly,
	"POST /web/v1/institutions/{inst}/rename": staffOnly,
	"POST /web/v1/institutions/{inst}/delete": staffOnly,
	"POST /web/v1/institutions/{inst}/decide": signedIn,
	"POST /web/v1/institutions/{inst}/remove": signedIn,
	"GET /web/v1/leaderboard":                 signedIn,
	"POST /web/v1/me/leaderboard":             signedIn,
	"GET /web/v1/leaderboard/teams":           signedIn,
	"GET /web/v1/leaderboard/hours":           signedIn,
	"GET /web/v1/public/leaderboard":          anyone,
	"GET /web/v1/public/leaderboard/hours":    anyone,
	"GET /web/v1/lists":                       staffOnly,
	"POST /web/v1/lists":                      staffOnly,
	"POST /web/v1/lists/check":                staffOnly,
	"GET /web/v1/lists/{list}":                staffOnly,
	"POST /web/v1/lists/{list}/withdraw":      staffOnly,
	"POST /web/v1/lists/{list}/withdraw-key":  staffOnly,
	"POST /web/v1/keys":                       staffOnly,
	"GET /web/v1/configuration":               staffOnly,
	"POST /web/v1/configuration/check":        staffOnly,
	"POST /web/v1/configuration/preview":      staffOnly,
	"POST /web/v1/notifications/test":         staffOnly,
	"GET /web/v1/updates":                     staffOnly,
	"POST /web/v1/updates/resume":             staffOnly,
	"GET /web/v1/audit":                       staffOnly,
	"GET /web/v1/audit/export":                staffOnly,
	" /web/":                                  anyone,
	" /public/":                               anyone,
	" /":                                      anyone,
}

// TestAccess sends a request to every route as everyone who might, and
// requires that the rule decides who gets past the check.
func TestAccess(t *testing.T) {
	f := newFleet(t)
	olive, otto, stan := f.owner(), f.signIn("otto"), f.staff()
	another := f.signIn("oscar", "members") // another owner
	h := f.joined(olive, "one")
	someone := f.joined(another, "two")
	waiting := f.joined(otto, "three") // waits for staff
	nobody := &browser{f: f}

	// refused reports whether the access check, not the handler, answered.
	refused := func(status int, body string) bool {
		switch status {
		case 401:
			return strings.Contains(body, `"signed_out"`) || strings.Contains(body, `"invalid_token"`)
		case 403:
			return strings.Contains(body, `"Only staff can do this."`) || strings.Contains(body, `"bad_origin"`)
		case 404:
			return strings.Contains(body, "it belongs to someone else")
		}
		return false
	}
	seen := map[string]bool{}
	for _, rt := range f.srv.routes() {
		name := rt.method + " " + rt.path
		rule, ok := rules[name]
		if !ok || seen[name] {
			t.Errorf("%s: no rule in this test, or listed twice", name)
			continue
		}
		seen[name] = true
		if rule != rt.access {
			t.Errorf("%s has rule %d, want %d", name, rt.access, rule)
		}
		method := rt.method
		if method == "" {
			method = "GET"
		}
		path := strings.NewReplacer("{id}", h.Token.HostID, "{code}", "BCDF-GHJK", "{file}", "x", "{list}", "x").Replace(rt.path)
		var body any
		if method == "POST" {
			body = map[string]any{"not a field": 1} // reaches the handler, changes nothing
		}
		open := rule == anyone || rule == visitor
		for _, who := range []struct {
			name string
			b    *browser
			may  bool
		}{
			{"nobody", nobody, open},
			{"the owner", olive, open || rule == signedIn || rule == ownerOrStaff},
			{"another owner", another, open || rule == signedIn},
			{"an outsider", otto, open || rule == signedIn},
			{"staff", stan, rule != machine && rule != anyMachine && rule&byToken == 0},
		} {
			if strings.HasSuffix(path, "/logout") && who.may {
				continue // TestSignIn signs out
			}
			status, text, h := who.b.do(method, path, body)
			if got := !refused(status, text); got != who.may {
				t.Errorf("%s as %s: %d %s; allowed %v, want %v", name, who.name, status, text, got, who.may)
			}
			checkCookie(t, name+" as "+who.name, rule, h)
		}
		if open {
			continue
		}
		forHosts := checkHosts(t, f, rule, method, path, someone, waiting)
		if method == "POST" && !forHosts {
			checkForgeries(t, f, path, stan, otto)
		}
	}
	for name := range rules {
		if !seen[name] {
			t.Errorf("there is no route %s", name)
		}
	}
	// None of it changed the machine.
	if m := stan.machine(h.Token.HostID); m.Label != "one" || m.State.Key == "revoked" {
		t.Errorf("%+v", m)
	}
}

// checkCookie requires that only answers that no cache keeps set the
// session's cookie, and at most once.
func checkCookie(t *testing.T, what string, rule access, h http.Header) {
	t.Helper()
	if c := sessionCookies(h); len(c) > 1 || len(c) == 1 && (rule == anyone || h.Get("Cache-Control") != "no-store") {
		t.Errorf("%s: %v, Cache-Control %q", what, c, h.Get("Cache-Control"))
	}
}

// checkHosts requires that a host's token gets past the access check only of
// a route for hosts, and a token of a host that waits for staff only of one
// for anyMachine. It reports whether the route is for hosts.
func checkHosts(t *testing.T, f *fleet, rule access, method, path string, active, waiting *testhost.Host) bool {
	t.Helper()
	forHosts := rule == machine || rule == anyMachine
	if got := f.statusAsHost(method, path, active.Token.AccessToken); (got != 401) != forHosts {
		t.Errorf("%s %s as a host: %d", method, path, got)
	}
	got := f.statusAsHost(method, path, waiting.Token.AccessToken)
	if passed := got != 401 && got != 403; passed != (rule == anyMachine) {
		t.Errorf("%s %s as a host that waits for staff: %d", method, path, got)
	}
	return forHosts
}

// statusAsHost sends a request with a host's token. It is good for the host
// API and nothing else, and a session is not good for that.
func (f *fleet) statusAsHost(method, path, token string) int {
	t := f.t
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, f.url+path, strings.NewReader("{"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := f.client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// checkForgeries requires that a change has the session's token and the right
// origin.
func checkForgeries(t *testing.T, f *fleet, path string, who, other *browser) {
	t.Helper()
	for what, header := range map[string][2]string{
		"no token":       {csrfHeader, ""},
		"a wrong token":  {csrfHeader, other.csrf},
		"another origin": {"Origin", "https://evil.example.org"},
		"a null origin":  {"Origin", "null"},
		"another site":   {"Sec-Fetch-Site", "cross-site"},
		"a sister site":  {"Sec-Fetch-Site", "same-site"},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.url+path, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: who.cookie}) //nolint:gosec // a request's cookie
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", f.url)
		req.Header.Set(csrfHeader, who.csrf)
		req.Header.Set(header[0], header[1])
		resp, err := f.client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Errorf("%s with %s: %d", path, what, resp.StatusCode)
		}
	}
}

func TestRouteWithoutRule(t *testing.T) {
	var zero route
	if zero.access != noRule {
		t.Error("a route without a rule has one")
	}
}

// A GET must not change anything, whoever sends it.
func TestGetChangesNothing(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	stan := f.staff()
	// What was refused is noted, and nothing else.
	changes := func() (n int) {
		for _, e := range f.audit(store.AuditFilter{}) {
			if e.Outcome == store.Success {
				n++
			}
		}
		return n
	}
	before := changes()
	for _, rt := range f.srv.routes() {
		path := strings.NewReplacer("{id}", h.Token.HostID, "{code}", h.Enrolled.UserCode, "{file}", "x").Replace(rt.path)
		stan.request("GET", path, nil)
	}
	if after := changes(); after != before {
		t.Errorf("%d audit entries, then %d", before, after)
	}
}

func TestHeaders(t *testing.T) {
	f := newFleet(t)
	for _, path := range []string{"/", "/machines/x", "/healthz", "/api/v1/x", "/web/v1/session", "/install.sh"} {
		resp, err := f.httpDo("GET", path, "")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		csp := resp.Header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "unsafe") || resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
			resp.Header.Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: %v", path, resp.Header)
		}
	}
	if status, _ := (&browser{f: f}).request("POST", "/", nil); status != 405 {
		t.Errorf("POST /: %d", status)
	}
}

// signInWith goes through the identity provider as a browser would, and
// returns the last address.
func (f *fleet) signInWith(c *http.Client, user, next string) *url.URL {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodGet, f.url+"/login?return_to="+url.QueryEscape(next), nil)
	if err != nil {
		f.t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	_ = resp.Body.Close()
	form := resp.Request.URL.Query()
	for _, n := range []string{"response_type", "code_challenge_method"} {
		form.Del(n)
	}
	if user == "" {
		form.Set("cancel", "1")
	} else {
		form.Set("user", user)
	}
	u := *resp.Request.URL
	u.RawQuery = ""
	if req, err = http.NewRequestWithContext(f.t.Context(), http.MethodPost, u.String(), strings.NewReader(form.Encode())); err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if resp, err = c.Do(req); err != nil {
		f.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.Request.URL
}

func TestSignIn(t *testing.T) {
	f := newFleet(t)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := &recording{RoundTripper: f.web}
	c := &http.Client{Transport: rec, Jar: jar}
	if u := f.signInWith(c, "olive", "/machines/h-x?a=b"); u.RequestURI() != "/machines/h-x?a=b" {
		t.Fatalf("ended at %s", u)
	}
	// The cookie lasts as long as the session would unused: past the end
	// of the browser's session.
	if len(rec.set) != 1 || rec.set[0].MaxAge != int(48*time.Hour/time.Second) {
		t.Errorf("set at sign-in: %v", rec.set)
	}
	base, _ := url.Parse(f.url)
	b := &browser{f: f}
	for _, k := range jar.Cookies(base) {
		if k.Name == sessionCookie {
			b.cookie = k.Value
		}
	}
	var s webSessionInfo
	b.get("/session", &s)
	if !s.SignedIn || !s.MayEnroll || s.Staff || s.Name != "Olive" || !strings.HasSuffix(s.Principal, ",olive") {
		t.Errorf("session = %+v", s)
	}
	sess, err := f.srv.store.Session(t.Context(), b.cookie, time.Hour, time.Hour)
	if err != nil || len(sess.Groups) != 1 {
		t.Errorf("groups kept: %v %v", sess, err)
	}
	b.csrf = s.CSRF
	b.post("/logout", map[string]any{})
	b.expect(401, "GET", "/machines", nil, nil)

	if u := f.signInWith(c, "", "/fleet"); u.Path != "/signin" || u.Query().Get("reason") != "cancelled" || u.Query().Get("return_to") != "/fleet" {
		t.Errorf("after cancelling: %s", u)
	}
	for _, next := range []string{"//evil.example.org", "https://evil.example.org", `/\evil.example.org`, "x"} {
		if u := f.signInWith(c, "olive", next); u.Host != base.Host || u.Path != "/" {
			t.Errorf("return_to %s: %s", next, u)
		}
	}
	// A callback that this browser did not start.
	resp, err := f.httpDo("GET", "/login/callback?state=x&code=y", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if q := resp.Request.URL.Query(); q.Get("reason") != "expired" {
		t.Errorf("a foreign callback: %s", resp.Request.URL)
	}
}

// With an https URL, the cookies are only for this host and for https.
func TestHTTPS(t *testing.T) {
	f := newFleet(t, withHTTPS)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.url+"/login", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := f.web.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.Header.Get("Strict-Transport-Security") == "" {
		t.Error("no Strict-Transport-Security")
	}
	cookies := resp.Cookies()
	if len(cookies) == 0 {
		t.Fatal("no cookie")
	}
	for _, c := range cookies {
		if !strings.HasPrefix(c.Name, "__Host-") || !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" {
			t.Errorf("%v", c)
		}
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	if u := f.signInWith(&http.Client{Transport: f.web, Jar: jar}, "olive", "/machines/h-x"); u.RequestURI() != "/machines/h-x" {
		t.Errorf("ended at %s", u)
	}
	u, err := url.Parse(f.url)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(jar.Cookies(u), func(c *http.Cookie) bool { return c.Name == "__Host-"+sessionCookie }) {
		t.Error("not signed in")
	}
}

func TestWebhook(t *testing.T) {
	f := newFleet(t)
	if status, _ := (&browser{f: f}).request("POST", "/webhook/git", map[string]any{}); status != 404 {
		t.Errorf("without a secret: %d", status)
	}
	if !bodySigned(strings.NewReader("hello"), "key", "sha256=9307b3b915efb5171ff14d8cb55fbcc798c6c0ef1456d66ded1a6aa723a58b7b") {
		t.Error("a good signature was refused")
	}
	for _, sig := range []string{"", "sha256=", "9307b3b915efb5171ff14d8cb55fbcc798c6c0ef1456d66ded1a6aa723a58b7b", "sha256=00"} {
		if bodySigned(strings.NewReader("hello"), "key", sig) {
			t.Errorf("%q was accepted", sig)
		}
	}
}

// A signed webhook makes the service read the repository at once; the poll in
// these tests is an hour away.
func TestWebhookPromptsSync(t *testing.T) {
	file := filepath.Join(t.TempDir(), "webhook-secret")
	if err := os.WriteFile(file, []byte("key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newFleet(t, func(f *fleet) { f.cfg.Git.WebhookSecretFile = file })
	const body = `{"ref":"refs/heads/main"}`
	mac := hmac.New(sha256.New, []byte("key"))
	mac.Write([]byte(body))
	post := func(header, value string) int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.url+"/webhook/git", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(header, value)
		resp, err := f.client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	for _, h := range [][2]string{{"X-Hub-Signature-256", "sha256=00"}, {"X-Gitlab-Token", "wrong"}, {"X-Other", ""}} {
		if got := post(h[0], h[1]); got != http.StatusUnauthorized {
			t.Errorf("%s: %d", h[0], got)
		}
	}
	for _, h := range [][2]string{{"X-Hub-Signature-256", "sha256=" + hex.EncodeToString(mac.Sum(nil))}, {"X-Gitlab-Token", "key"}} {
		commit := f.commit(nil)
		if got := post(h[0], h[1]); got != http.StatusAccepted {
			t.Fatalf("%s: %d", h[0], got)
		}
		eventually(t, "the commit to be in force", func() bool { return f.srv.snapshot().Commit == commit })
	}
}

func TestOutsiderLimit(t *testing.T) { synctest.Test(t, testOutsiderLimit) }

func testOutsiderLimit(t *testing.T) {
	f := newFleet(t)
	otto := f.signIn("otto")
	codes := make([]string, 0, 21)
	for range 21 {
		pass(5 * time.Second)
		h := f.host("x")
		codes = append(codes, h.Enrolled.UserCode)
	}
	for i, c := range codes {
		want := 200
		if i == 20 {
			want = 409
		}
		pass(3 * time.Second)
		otto.expect(want, "POST", "/enrollments/"+c, map[string]any{"accept": true}, nil)
	}
	if hosts, err := f.srv.store.HostsAwaiting(t.Context(), time.Hour); err != nil || len(hosts) != 20 {
		t.Errorf("%d %v", len(hosts), err)
	}
	// Guessing codes is limited.
	last := 0
	for range 40 {
		last, _ = otto.request("GET", webPrefix+"/enrollments/BBBB-BBBB", nil)
	}
	if last != 429 {
		t.Errorf("after many guesses: %d", last)
	}
}

func TestRegisterKey(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	h := f.newHost("lab")
	key := encodeKey(h)
	stan.expect(422, "POST", "/keys", map[string]any{"public_key": "x", "label": "lab", "profile": "default"}, nil)
	stan.expect(422, "POST", "/keys", map[string]any{"public_key": key, "label": " ", "profile": "default"}, nil)
	stan.expect(422, "POST", "/keys", map[string]any{"public_key": key, "label": "lab", "profile": "nope"}, nil)
	stan.expect(422, "POST", "/keys/check", map[string]any{"public_key": key[:len(key)-1]}, nil)
	var check struct{ Fingerprint string }
	stan.expect(200, "POST", "/keys/check", map[string]any{"public_key": key + "\n"}, &check)
	if check.Fingerprint != release.Fingerprint(h.Public()) {
		t.Errorf("fingerprint = %q", check.Fingerprint)
	}
	stan.post("/keys", map[string]any{"public_key": key, "label": "lab", "profile": "other"})
	stan.expect(409, "POST", "/keys", map[string]any{"public_key": key, "label": "lab", "profile": "other"}, nil)
	if err := h.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	if m := stan.machine(h.Token.HostID); m.Fingerprint != check.Fingerprint {
		t.Errorf("the machine's page shows %q", m.Fingerprint)
	}
	if d := f.desired(h); d.Values["a"] != "a2" {
		t.Errorf("desired = %+v", d)
	}
	// Enrolling with a key that is registered gives a token at once.
	if err := h.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := h.Poll(t.Context()); err != nil {
		t.Error(err)
	}
	// Somebody else cannot take it over with the code.
	f.owner().expect(409, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true}, nil)
	log := f.audit(store.AuditFilter{HostID: h.Token.HostID, Events: []string{"fleet.machine.registered"}})
	if len(log) != 1 || log[0].Actor != (store.Actor{Principal: stan.who.Principal, Name: "stan", Peer: "127.0.0.1"}) {
		t.Errorf("%+v", log)
	}
}
