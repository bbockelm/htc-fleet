package server

import (
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
)

// sessionCookies are the session's cookies that a response sets.
func sessionCookies(h http.Header) []*http.Cookie {
	var out []*http.Cookie
	for _, c := range (&http.Response{Header: h}).Cookies() {
		if c.Name == sessionCookie || c.Name == "__Host-"+sessionCookie {
			out = append(out, c)
		}
	}
	return out
}

// recording is a client's transport that keeps what the service set of the
// session's cookie.
type recording struct {
	http.RoundTripper
	set []*http.Cookie
}

func (r *recording) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.RoundTripper.RoundTrip(req)
	if err == nil {
		r.set = append(r.set, sessionCookies(resp.Header)...)
	}
	return resp, err
}

// withSessions sets oidc.session_idle and oidc.session_lifetime. A test that
// lets a lot of time pass is slow: the service does something every minute.
func withSessions(idle, lifetime time.Duration) func(*fleet) {
	return func(f *fleet) {
		f.cfg.OIDC.SessionIdle, f.cfg.OIDC.SessionLifetime = config.Duration(idle), config.Duration(lifetime)
	}
}

// With the defaults, a session unused for nearly two days goes on, and one
// unused for longer ends.
func TestSessionsEnd(t *testing.T) { synctest.Test(t, testSessionsEnd) }

func testSessionsEnd(t *testing.T) {
	f := newFleet(t)
	used, unused := f.staff(), f.staff()
	pass(48*time.Hour - time.Minute)
	used.get("/fleet", nil)
	pass(2 * time.Minute)
	unused.expect(401, "GET", "/fleet", nil, nil)
	used.get("/fleet", nil)
}

// A session that is used ends at its lifetime.
func TestSessionsEndAtLifetime(t *testing.T) { synctest.Test(t, testSessionsEndAtLifetime) }

func testSessionsEndAtLifetime(t *testing.T) {
	f := newFleet(t, withSessions(48*time.Hour, 6*time.Hour))
	b := f.staff()
	for range 3 {
		pass(2 * time.Hour)
		b.get("/fleet", nil)
	}
	pass(time.Second)
	b.expect(401, "GET", "/fleet", nil, nil)
}

// The cookie of a session ends when the session would. Each use sets it
// again, and a use that moves the end of the session moves it too.
func TestSessionCookieSlides(t *testing.T) { synctest.Test(t, testSessionCookieSlides) }

func testSessionCookieSlides(t *testing.T) {
	const idle, lifetime = 2 * time.Hour, 8 * time.Hour
	f := newFleet(t, withSessions(idle, lifetime))
	b, c := signInRecorded(t, f, "olive")
	if c.MaxAge != int(idle/time.Second) || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Value == "" {
		t.Errorf("at sign-in: %v", c)
	}
	var m webMeInfo
	b.get("/me", &m)
	signedIn := m.SignedInAt

	// use uses the session after d, and returns the cookie that the answer
	// sets.
	use := func(d time.Duration) *http.Cookie {
		t.Helper()
		pass(d)
		status, text, h := b.do("GET", webPrefix+"/me", nil)
		got := sessionCookies(h)
		if status != 200 || len(got) != 1 {
			t.Fatalf("after %v: %d %s %v", d, status, text, got)
		}
		if got[0].Value != b.cookie || !got[0].HttpOnly || got[0].SameSite != http.SameSiteLaxMode || got[0].Path != "/" {
			t.Errorf("after %v: %v", d, got[0])
		}
		return got[0]
	}
	// Within a minute the end of the session stays; the cookie's is the
	// same.
	if c := use(30 * time.Second); c.MaxAge != int((idle-30*time.Second)/time.Second) {
		t.Errorf("after 30s: %v", c)
	}
	// Unused for nearly idle, it lasts idle more.
	for range 2 {
		if c := use(idle - time.Minute); c.MaxAge != int(idle/time.Second) {
			t.Errorf("after nearly %v: %v", idle, c)
		}
	}
	// Near the end of its lifetime, the cookie ends with it, and so does
	// what the page shows.
	var last *http.Cookie
	for lifetime-time.Since(signedIn) >= idle {
		last = use(idle / 2)
	}
	left := lifetime - time.Since(signedIn)
	if last == nil || left <= 0 || last.MaxAge != int(left/time.Second) {
		t.Errorf("%v left: %v", left, last)
	}
	b.get("/me", &m)
	if !m.IdleEndsAt.Equal(m.EndsAt) || !m.EndsAt.Equal(signedIn.Add(lifetime)) {
		t.Errorf("shown: idle %v, ends %v, want %v", m.IdleEndsAt, m.EndsAt, signedIn.Add(lifetime))
	}
	// After it ends, the answer leaves the cookie alone: it expires.
	pass(left + time.Second)
	status, _, h := b.do("GET", webPrefix+"/me", nil)
	if got := sessionCookies(h); status != 401 || len(got) != 0 {
		t.Errorf("after the end: %d %v", status, got)
	}
}

// signInRecorded signs who in with the identity provider, and returns the
// browser and the cookie that the sign-in set.
func signInRecorded(t *testing.T, f *fleet, who string) (*browser, *http.Cookie) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := &recording{RoundTripper: f.web}
	f.signInWith(&http.Client{Transport: rec, Jar: jar}, who, "/")
	if len(rec.set) != 1 {
		t.Fatalf("set at sign-in: %v", rec.set)
	}
	return &browser{f: f, cookie: rec.set[0].Value}, rec.set[0]
}

// With a lifetime shorter than session_idle, the cookie ends with the
// lifetime, at sign-in and after.
func TestSessionCookieCappedAtLifetime(t *testing.T) {
	synctest.Test(t, testSessionCookieCappedAtLifetime)
}

func testSessionCookieCappedAtLifetime(t *testing.T) {
	f := newFleet(t, func(f *fleet) { f.cfg.OIDC.SessionLifetime = config.Duration(8 * time.Hour) })
	if f.srv.cfg.OIDC.SessionIdle.D() != 48*time.Hour {
		t.Fatalf("idle %v", f.srv.cfg.OIDC.SessionIdle.D())
	}
	b, c := signInRecorded(t, f, "olive")
	if c.MaxAge != int(8*time.Hour/time.Second) {
		t.Errorf("at sign-in: %v", c)
	}
	pass(2 * time.Hour)
	_, _, h := b.do("GET", webPrefix+"/me", nil)
	if got := sessionCookies(h); len(got) != 1 || got[0].MaxAge != int(6*time.Hour/time.Second) {
		t.Errorf("after 2h: %v", got)
	}
}

// Signing in again ends the session that the browser had. An answer about
// that session that arrives after the new sign-in, from a page left open,
// leaves the new cookie alone.
func TestSignInAgain(t *testing.T) {
	f := newFleet(t)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: f.web, Jar: jar}
	base, err := url.Parse(f.url)
	if err != nil {
		t.Fatal(err)
	}
	current := func() string {
		for _, k := range jar.Cookies(base) {
			if k.Name == sessionCookie {
				return k.Value
			}
		}
		return ""
	}
	f.signInWith(c, "olive", "/")
	old := current()
	f.signInWith(c, "olive", "/")
	if current() == old || current() == "" {
		t.Fatal("no new cookie")
	}
	if _, err := f.srv.store.Session(t.Context(), old, time.Hour, time.Hour); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the old session: %v", err)
	}
	stale := &browser{f: f, cookie: old}
	for _, path := range []string{webPrefix + "/session", webPrefix + "/machines"} {
		_, _, h := stale.do("GET", path, nil)
		jar.SetCookies(base, (&http.Response{Header: h}).Cookies())
	}
	now := &browser{f: f, cookie: current()}
	if now.cookie == "" {
		t.Fatal("the new cookie was removed")
	}
	now.get("/me", nil)
}

// A route for visitors is not checked for a forged change, so it may only
// read.
func TestVisitorsOnlyRead(t *testing.T) {
	h := func(http.ResponseWriter, *http.Request, *request) {}
	for method, ok := range map[string]bool{"GET": true, "HEAD": true, "POST": false, "": false, "DELETE": false} {
		if err := (route{method, "/x", visitor, h}).check(); (err == nil) != ok {
			t.Errorf("%q: %v", method, err)
		}
	}
	if err := (route{"POST", "/x", signedIn, h}).check(); err != nil {
		t.Error(err)
	}
}

// Signing out removes the cookie, also when the same request would have set
// it again.
func TestSignOutRemovesCookie(t *testing.T) { synctest.Test(t, testSignOutRemovesCookie) }

func testSignOutRemovesCookie(t *testing.T) {
	f := newFleet(t)
	b := f.owner()
	pass(time.Hour)
	status, text, h := b.do("POST", webPrefix+"/logout", map[string]any{})
	if got := sessionCookies(h); status != 200 || len(got) != 1 || got[0].MaxAge >= 0 {
		t.Errorf("%d %s %v", status, text, got)
	}
	b.expect(401, "GET", "/machines", nil, nil)
}

// Pages and downloads, which caches may keep, never set the cookie.
func TestPagesSetNoCookie(t *testing.T) { synctest.Test(t, testPagesSetNoCookie) }

func testPagesSetNoCookie(t *testing.T) {
	f := newFleet(t)
	b := f.owner()
	pass(time.Hour)
	for _, path := range []string{"/", "/machines", "/install.sh", "/healthz"} {
		if _, _, h := b.do("GET", path, nil); len(sessionCookies(h)) != 0 {
			t.Errorf("%s: %v", path, sessionCookies(h))
		}
	}
	// The next use of the web API does.
	if _, _, h := b.do("GET", webPrefix+"/session", nil); len(sessionCookies(h)) != 1 {
		t.Errorf("/session: %v", sessionCookies(h))
	}
}
