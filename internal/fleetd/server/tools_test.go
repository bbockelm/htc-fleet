package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetclient"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/internal/fleetd/testhost"
	"github.com/htcondor/htc-fleet/policy"
)

// toolClient is a command-line tool's HTTP client, with connections of its
// own that are closed before the service stops.
func (f *fleet) toolClient() *http.Client {
	tr := f.net.transport("127.0.0.1", f.roots)
	f.t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

// device is a command-line tool's login that waits for nothing.
func (f *fleet) device() *fleetclient.Device {
	return &fleetclient.Device{HTTP: f.toolClient(), Wait: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }}
}

// toolLogin logs a tool in; somebody answers in the browser with answer. It
// returns what the tool got.
func (f *fleet) toolLogin(answer func(code string)) (*fleetclient.Login, error) {
	f.t.Helper()
	return f.device().LogIn(f.t.Context(), f.url, func(pr fleetclient.Prompt) {
		u, err := url.Parse(pr.URL)
		if err != nil || u.Path != toolPage || u.Query().Get("user_code") != pr.Code || pr.Page != f.url+toolPage {
			f.t.Errorf("the tool was sent to %+v", pr)
		}
		answer(pr.Code)
	})
}

// reader is a tool that p approved.
func (f *fleet) reader(p *browser) *fleetclient.Reader {
	f.t.Helper()
	l, err := f.toolLogin(func(code string) { p.post("/tool-logins/"+code, map[string]any{"accept": true}) })
	if err != nil {
		f.t.Fatal(err)
	}
	return &fleetclient.Reader{HTTP: f.toolClient(), Login: l}
}

func ids(list []api.MachineSummary) []string {
	out := []string{}
	for _, m := range list {
		out = append(out, m.ID)
	}
	slices.Sort(out)
	return out
}

func TestToolLogin(t *testing.T) { synctest.Test(t, testToolLogin) }

func testToolLogin(t *testing.T) {
	f := newFleet(t)
	olive, oscar := f.owner(), f.signIn("oscar", "members")
	h, other := f.joined(olive, "one"), f.joined(oscar, "two")
	l := testhost.NewLog("agent")
	l.Add(time.Now(), "first")
	l.Add(time.Now(), "second")
	must(t, l.Push(t.Context(), h))
	ctx := t.Context()

	var info webToolInfo
	login, err := f.toolLogin(func(code string) {
		olive.get("/tool-logins/"+code, &info)
		if info.State != "open" || !info.SameIP || info.Staff || info.Code != code {
			t.Errorf("the page shows %+v", info)
		}
		olive.post("/tool-logins/"+code, map[string]any{"accept": true})
	})
	must(t, err)
	if left := time.Until(login.Expires); left > api.PersonTokenLife || left < api.PersonTokenLife-time.Minute || login.Service != f.url {
		t.Errorf("%+v", login)
	}
	r := &fleetclient.Reader{HTTP: f.toolClient(), Login: login}

	// The owner sees their own machine, and not another's.
	list, err := r.Machines(ctx, false)
	must(t, err)
	if got := ids(list); !slices.Equal(got, []string{h.Token.HostID}) || list[0].Label != "one" || list[0].Owner != "olive" {
		t.Errorf("the owner sees %+v", list)
	}
	m, err := r.Find(ctx, "ONE")
	must(t, err)
	web := olive.machine(h.Token.HostID)
	if m.ID != h.Token.HostID || m.State.Key != web.State.Key || m.Profile != "default" || m.OwnerPrincipal != olive.who.Principal ||
		len(m.Logs) != 1 || m.Logs[0].Name != "agent" || len(m.Events) != len(web.Events) {
		t.Errorf("the owner's machine is %+v, and on the web %+v", m, web)
	}
	if _, err := r.Machine(ctx, other.Token.HostID); !isStatus(err, 404) {
		t.Errorf("another's machine: %v", err)
	}
	if _, err := r.Find(ctx, "two"); err == nil {
		t.Error("found another's machine by its name")
	}
	if len(f.audit(store.AuditFilter{Events: []string{store.AccessRefused.Name}, HostID: other.Token.HostID})) != 1 {
		t.Error("the refusal was not recorded")
	}

	checkToolLogs(t, r, h, other)

	// It was recorded who let which tool in, and that it got its token.
	for _, e := range []store.Event{store.ToolApproved, store.ToolToken} {
		log := f.audit(store.AuditFilter{Events: []string{e.Name}, Actor: olive.who.Principal})
		if len(log) != 1 || log[0].Actor.Principal != olive.who.Principal || log[0].Actor.Peer != "127.0.0.1" {
			t.Errorf("%s: %+v", e.Name, log)
		}
	}

	// The token lasts an hour.
	pass(api.PersonTokenLife + time.Second)
	if _, err := r.Machines(ctx, false); !errors.Is(err, fleetclient.ErrLoggedOut) {
		t.Errorf("an expired token: %v", err)
	}
}

// Staff see every machine.
func TestToolForStaff(t *testing.T) {
	f := newFleet(t)
	ctx := t.Context()
	h, other := f.joined(f.owner(), "one"), f.joined(f.signIn("oscar", "members"), "two")
	staff := f.reader(f.staff())
	list, err := staff.Machines(ctx, false)
	must(t, err)
	if got, want := ids(list), ids([]api.MachineSummary{{ID: h.Token.HostID}, {ID: other.Token.HostID}}); !slices.Equal(got, want) {
		t.Errorf("staff see %v, want %v", got, want)
	}
	if list, err := staff.Machines(ctx, true); err != nil || len(list) != 0 {
		t.Errorf("staff's own machines: %v %v", list, err)
	}
	if _, err := staff.Machine(ctx, other.Token.HostID); err != nil {
		t.Errorf("staff: %v", err)
	}
}

// checkToolLogs reads h's logs, and not other's.
func checkToolLogs(t *testing.T, r *fleetclient.Reader, h, other *testhost.Host) {
	t.Helper()
	ctx := t.Context()
	p, err := r.Logs(ctx, h.Token.HostID, fleetclient.LogQuery{Source: "agent", Tail: 1})
	must(t, err)
	if len(p.Lines) != 1 || p.Lines[0].Text != "second" {
		t.Errorf("the last line is %+v", p.Lines)
	}
	var all bytes.Buffer
	must(t, r.Download(ctx, h.Token.HostID, fleetclient.LogQuery{Source: "agent"}, &all))
	if !strings.Contains(all.String(), " first\n") || !strings.Contains(all.String(), " second\n") {
		t.Errorf("all lines: %q", all.String())
	}
	if _, err := r.Logs(ctx, other.Token.HostID, fleetclient.LogQuery{Source: "agent"}); !isStatus(err, 404) {
		t.Errorf("another's logs: %v", err)
	}
	if _, err := r.Logs(ctx, h.Token.HostID, fleetclient.LogQuery{Source: "agent", Tail: api.MaxLogTail + 1}); !isStatus(err, 400) {
		t.Errorf("too long a tail: %v", err)
	}
}

func isStatus(err error, status int) bool {
	e, ok := errors.AsType[*fleetclient.Error](err)
	return ok && e.Status == status
}

// A token works only while the session that approved it lasts.
func TestToolTokenEndsWithSession(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	f.joined(olive, "one")
	r := f.reader(olive)
	if _, err := r.Machines(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	olive.post("/logout", map[string]any{})
	if _, err := r.Machines(t.Context(), false); !errors.Is(err, fleetclient.ErrLoggedOut) {
		t.Errorf("after signing out: %v", err)
	}

	// Signing out before the tool polls refuses it its token.
	again := f.owner()
	_, err := f.toolLogin(func(code string) {
		again.post("/tool-logins/"+code, map[string]any{"accept": true})
		again.post("/logout", map[string]any{})
	})
	if !errors.Is(err, fleetclient.ErrDenied) {
		t.Errorf("a tool approved by a session that ended: %v", err)
	}
}

func TestToolRefused(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	var code string
	_, err := f.toolLogin(func(c string) {
		code = c
		olive.post("/tool-logins/"+c, map[string]any{"accept": false})
	})
	if !errors.Is(err, fleetclient.ErrDenied) {
		t.Errorf("a refused tool: %v", err)
	}
	var info webToolInfo
	olive.get("/tool-logins/"+code, &info)
	if info.State != "refused" {
		t.Errorf("%+v", info)
	}
	olive.expect(409, "POST", "/tool-logins/"+code, map[string]any{"accept": true}, nil)
	if log := f.audit(store.AuditFilter{Events: []string{store.ToolRefused.Name}}); len(log) != 1 || log[0].Actor.Principal != olive.who.Principal {
		t.Errorf("%+v", log)
	}
}

// A tool's code is not a machine's, nor the other way round.
func TestToolCodesAreNotMachines(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.host("x")
	olive.expect(404, "GET", "/tool-logins/"+h.Enrolled.UserCode, nil, nil)
	olive.expect(404, "POST", "/tool-logins/"+h.Enrolled.UserCode, map[string]any{"accept": true}, nil)
	_, err := f.toolLogin(func(code string) {
		olive.expect(404, "GET", "/enrollments/"+code, nil, nil)
		olive.expect(404, "POST", "/enrollments/"+code, map[string]any{"accept": true}, nil)
		olive.post("/tool-logins/"+code, map[string]any{"accept": false})
	})
	if !errors.Is(err, fleetclient.ErrDenied) {
		t.Error(err)
	}
	// The machine still waits for its answer.
	var e webEnrollmentInfo
	olive.get("/enrollments/"+h.Enrolled.UserCode, &e)
	if e.State != "open" {
		t.Errorf("%+v", e)
	}
}

// A host's token is no person's, and a person's no host's.
func TestToolTokensAreNotHosts(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.joined(olive, "one")
	r := f.reader(olive)
	for _, path := range []string{api.MachinesPath, api.MachinesPath + "/" + h.Token.HostID} {
		if got := f.statusAsHost("GET", path, h.Token.AccessToken); got != 401 {
			t.Errorf("%s with a host's token: %d", path, got)
		}
		if got := f.statusAsHost("GET", path, r.Login.AccessToken); got != 200 {
			t.Errorf("%s with a person's token: %d", path, got)
		}
	}
	for _, path := range []string{api.StatePath, api.DesiredPath} {
		if got := f.statusAsHost("GET", path, r.Login.AccessToken); got != 401 {
			t.Errorf("%s with a person's token: %d", path, got)
		}
	}
	// Nor is a session a token.
	if status, _ := olive.request("GET", api.MachinesPath, nil); status != 401 {
		t.Errorf("a session: %d", status)
	}
}

// The tools' client asks only for its own scope, and only with the device
// grant.
func TestToolRequestErrors(t *testing.T) {
	f := newFleet(t)
	for _, c := range []struct {
		path, body, want string
	}{
		{"/oauth/device", "client_id=htc-fleet-cli&scope=host", "invalid_scope"},
		{"/oauth/device", "client_id=htc-fleet-cli&scope=person+host", "invalid_scope"},
		{"/oauth/token", "client_id=htc-fleet-cli&grant_type=client_credentials&scope=person", "unauthorized_client"},
		{"/oauth/token", "client_id=htc-fleet-cli&grant_type=" + url.QueryEscape(api.GrantDevice) + "&device_code=x", "invalid_grant"},
	} {
		var out map[string]any
		err := f.post(c.path, formType, c.body, &out)
		if e, ok := err.(*testhost.Error); !ok || e.ErrorResponse.Error != c.want { //nolint:errorlint // returned unwrapped
			t.Errorf("%s %s: %v %v, want %s", c.path, c.body, err, out, c.want)
		}
	}
	if n := len(f.audit(store.AuditFilter{Events: []string{store.AssertionRefused.Name}})); n != 0 {
		t.Errorf("a tool's errors were taken for %d machines'", n)
	}
}

// Too many open requests are refused.
func TestToolLimits(t *testing.T) {
	f := newFleet(t, withEnrollLimits(enrollmentLimits{perMinute: 100, maxPerSource: 2, maxTotal: 3}))
	ask := func(f *fleet) error {
		var out map[string]any
		return f.post("/oauth/device", formType, "client_id=htc-fleet-cli&scope=person", &out)
	}
	must(t, ask(f))
	must(t, ask(f))
	wantCode(t, ask(f), 429, errSlowDown)
	must(t, ask(f.at("192.0.2.1")))
	wantCode(t, ask(f.at("192.0.2.2")), 429, errSlowDown)
	// Machines have limits of their own.
	if err := f.newHost("x").Enroll(t.Context()); err != nil {
		t.Error(err)
	}
}

// A tool's request that nobody answered goes like any other, unrecorded, and
// does not keep anything else from going.
func TestAbandonedToolLogin(t *testing.T) { synctest.Test(t, testAbandonedToolLogin) }

func testAbandonedToolLogin(t *testing.T) {
	f := newFleet(t)
	var out struct {
		UserCode string `json:"user_code"`
	}
	must(t, f.post("/oauth/device", formType, "client_id=htc-fleet-cli&scope=person", &out))
	f.host("x")                                           // a machine's request that nobody answers either
	pass(24*time.Hour + deviceCodeLifetime + time.Minute) // store.keepRequests after the codes expire
	must(t, f.srv.pruneOnce(t.Context()))
	signature, err := f.srv.oauth.codes.RFC8628UserCodeSignature(t.Context(), out.UserCode)
	must(t, err)
	if _, err := f.srv.store.ToolLoginByUserCode(t.Context(), signature); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the tool's request is still there: %v", err)
	}
	if log := f.audit(store.AuditFilter{Events: []string{store.EnrollmentLapsed.Name}}); len(log) != 1 || !strings.Contains(log[0].Detail, `"x"`) {
		t.Errorf("lapsed requests: %+v", log)
	}
}

// What a machine says of its components is cleaned before anybody reads it.
func TestToolReadsCleanStatus(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.joined(olive, "one")
	st, err := h.StatusFor(f.desired(h))
	must(t, err)
	st.Components = append(st.Components, api.ComponentStatus{Name: "x\x1b[2J", State: "running", Program: "\x1b]52;c;ZXZpbA==\x07evil\u009b", Since: time.Now()})
	must(t, h.Report(t.Context(), st))
	m, err := f.reader(olive).Machine(t.Context(), h.Token.HostID)
	must(t, err)
	c := m.Components[len(m.Components)-1]
	if c.Name != "x[2J" || c.Program != "]52;c;ZXZpbA==evil" {
		t.Errorf("%q %q", c.Name, c.Program)
	}
}

// A tool reads why a machine is held, and where its settings come from, but
// not its allow policy.
func TestToolReadsHeld(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	h := f.joined(stan, "held")
	reportAllow(t, h, f.desired(h), policy.Bind{Path: "/run/htc-ep"})
	f.commit(map[string]any{"releases/2.json": binding(),
		"profiles/default.json": profile{"release": "r/2", "values": profile{"a": "a1"}, "owner_may_set": []string{"b"}}})
	f.srv.Sync(t.Context())
	m, err := f.reader(stan).Machine(t.Context(), h.Token.HostID)
	must(t, err)
	want := []api.SettingOrigin{{Name: "allow", From: "from /etc/htc-zygote/config.json (replaces the built-in policy)"}}
	if m.Held != "r 2 because "+heldReason || !slices.Equal(m.Settings, want) {
		t.Errorf("held %q, settings %+v", m.Held, m.Settings)
	}
}
