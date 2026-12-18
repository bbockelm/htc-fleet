package server

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/fleetrepo"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
	"github.com/bbockelm/htc-fleet/release"
)

func TestHostLifecycle(t *testing.T) { synctest.Test(t, testHostLifecycle) }

func testHostLifecycle(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.host("spark")
	if got := h.Enrolled.VerificationURIComplete; got != f.url+"/authorize?user_code="+h.Enrolled.UserCode || h.Enrolled.Interval != 5 || h.Enrolled.ExpiresIn != 900 {
		t.Errorf("%+v", h.Enrolled)
	}
	wantCode(t, h.Poll(t.Context()), 400, "authorization_pending")
	// An enrolled host that has not been authorized has no other way in.
	wantCode(t, h.Login(t.Context()), 400, "unauthorized_client")

	var e webEnrollmentInfo
	olive.get("/enrollments/"+strings.ToLower(h.Enrolled.UserCode), &e)
	if e.State != "open" || e.Machine != h.Machine || !e.SameIP {
		t.Errorf("enrollment = %+v", e)
	}
	// The page shows the code as the machine does.
	if e.Code != h.Enrolled.UserCode || secret.NormalizeUserCode(e.Code) != e.Code {
		t.Errorf("the page shows %q, and the machine %q", e.Code, h.Enrolled.UserCode)
	}
	olive.post("/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true, "label": "My Spark"})
	pass(5 * time.Second)
	if err := h.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if h.Token.HostID == "" || !strings.EqualFold(h.Token.TokenType, "Bearer") || h.Token.ExpiresIn != 600 {
		t.Fatalf("token = %+v", h.Token)
	}
	// The answer may have been lost. The code works once, and then the host
	// has the other way in.
	id := h.Token.HostID
	wantCode(t, h.Poll(t.Context()), 400, "invalid_grant")
	if err := h.Login(t.Context()); err != nil || h.Token.HostID != id {
		t.Fatalf("login: %v, host %s, want %s", err, h.Token.HostID, id)
	}
	d := f.desired(h)
	r, err := release.Open(d.Release, f.srv.cfg.Keys())
	if err != nil || r.Version != "1" || d.Values["a"] != "a1" || d.Suspended {
		t.Fatalf("desired = %+v, %v", d, err)
	}
	if m := olive.machine(id); m.Label != "My Spark" || m.State.Key != "updating" {
		t.Errorf("before the report: %s %+v", m.Label, m.State)
	}
	s, err := h.StatusFor(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	m := olive.machine(id)
	if m.State.Key != "running" || m.Running != "r 1" || len(m.Components) != 1 {
		t.Errorf("after the report: %+v", m)
	}
	if len(m.Rendered) != 1 || m.Rendered[0].Files[0].Text != "A=a1 B=1 C=true\n" {
		t.Errorf("rendered = %+v", m.Rendered)
	}
	pass(offlineAfter + time.Minute)
	if m := olive.machine(id); m.State.Key != "offline" {
		t.Errorf("after a silence: %+v", m.State)
	}
}

func TestRevocation(t *testing.T) {
	f := newFleet(t, withPoolTokens)
	olive := f.owner()
	h := f.joined(olive, "one")
	if _, err := h.PoolToken(t.Context()); err != nil {
		t.Fatal(err)
	}
	olive.post("/machines/"+h.Token.HostID+"/revoke", map[string]any{})
	_, err := h.Desired(t.Context(), "", 0)
	wantCode(t, err, 403, api.ErrHostRevoked)
	wantCode(t, h.Report(t.Context(), &api.Status{}), 403, api.ErrHostRevoked)
	_, err = h.PoolToken(t.Context())
	wantCode(t, err, 403, api.ErrHostRevoked)
	wantCode(t, h.Login(t.Context()), 403, api.ErrHostRevoked)
	wantCode(t, h.Poll(t.Context()), 403, api.ErrHostRevoked)
	wantCode(t, h.Ask(t.Context(), h.AskForm()), 403, api.ErrHostRevoked)
	// Only the holder of the key learns that.
	forged := h.ClientForm()
	forged.Set("client_assertion", f.newHost("x").Sign(map[string]any{"alg": api.AssertionAlg}, h.Claims()))
	wantCode(t, h.PostToken(t.Context(), forged), 401, "invalid_client")
	m := olive.machine(h.Token.HostID)
	if m.State.Key != "revoked" || len(m.PoolTokens) != 1 {
		t.Errorf("%+v %+v", m.State, m.PoolTokens)
	}
	olive.expect(409, "POST", "/machines/"+h.Token.HostID+"/values", map[string]any{"changes": map[string]any{"b": "2"}}, nil)
}

func TestAccessTokens(t *testing.T) { synctest.Test(t, testAccessTokens) }

func testAccessTokens(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	good := h.Token.AccessToken
	for name, tok := range map[string]string{"none": "", "unknown": "guess"} {
		h.Token.AccessToken = tok
		_, err := h.Desired(t.Context(), "", 0)
		if testhost.Code(err) != "invalid_token" {
			t.Errorf("%s: %v", name, err)
		}
		wantCode(t, h.Report(t.Context(), &api.Status{}), 401, "invalid_token")
		_, err = h.PoolToken(t.Context())
		wantCode(t, err, 401, "invalid_token")
	}
	h.Token.AccessToken = good
	pass(accessLife + time.Second)
	_, err := h.Desired(t.Context(), "", 0)
	wantCode(t, err, 401, "invalid_token")
}

type answer struct {
	d   *api.Desired
	err error
}

// wait starts a long poll in a bubble, and returns once the service has it
// waiting.
func (f *fleet) wait(h *testhost.Host, generation string) <-chan answer {
	f.t.Helper()
	before := f.waiting(h)
	out := make(chan answer, 1)
	go func() {
		d, err := h.Desired(f.t.Context(), generation, 60)
		out <- answer{d, err}
	}()
	synctest.Wait()
	if n := f.waiting(h); n != min(before+1, maxWaits) {
		f.t.Fatalf("%d requests wait", n)
	}
	return out
}

func (f *fleet) waiting(h *testhost.Host) int {
	f.srv.hub.mu.Lock()
	defer f.srv.hub.mu.Unlock()
	return len(f.srv.hub.waits[h.Token.HostID])
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); {
		if time.Now().After(deadline) {
			t.Fatalf("waited too long for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// get returns the answer to a long poll that something has ended just now.
func get(t *testing.T, c <-chan answer) answer {
	t.Helper()
	synctest.Wait()
	select {
	case a := <-c:
		return a
	default:
		t.Fatal("the long poll did not end")
		return answer{}
	}
}

// polling is a fleet with one host that knows its configuration.
type polling struct {
	*fleet
	olive, stan *browser
	h           *testhost.Host
	id          string
	d           *api.Desired
}

func newPolling(t *testing.T, change ...func(*fleet)) *polling {
	f := newFleet(t, change...)
	p := &polling{fleet: f, olive: f.owner(), stan: f.staff()}
	p.h = f.joined(p.olive, "one")
	p.id, p.d = p.h.Token.HostID, f.desired(p.h)
	return p
}

func testUnchanged(t *testing.T, p *polling) {
	for _, wait := range []int{0, 1, 60} {
		start := time.Now()
		if got, err := p.h.Desired(t.Context(), p.d.Generation, wait); got != nil || err != nil {
			t.Errorf("wait %d: %v %v", wait, got, err)
		}
		if took := time.Since(start); took != time.Duration(wait)*time.Second {
			t.Errorf("wait %d took %v", wait, took)
		}
	}
	start := time.Now()
	if _, err := p.h.Desired(t.Context(), p.d.Generation, 3600); err != nil || time.Since(start) != api.MaxWaitSeconds*time.Second {
		t.Errorf("%v after %v", err, time.Since(start))
	}
}

func TestLongPoll(t *testing.T) {
	for name, test := range map[string]func(*testing.T, *polling){
		"no change": testUnchanged,
		"bad wait": func(t *testing.T, p *polling) {
			_, err := p.h.Desired(t.Context(), p.d.Generation, -1)
			wantCode(t, err, 400, "invalid_request")
		},
		"a value": func(t *testing.T, p *polling) {
			c := p.wait(p.h, p.d.Generation)
			p.olive.post("/machines/"+p.id+"/values", map[string]any{"changes": map[string]any{"b": "7"}})
			if a := get(t, c); a.err != nil || a.d == nil || a.d.Values["b"] != "7" {
				t.Fatalf("%+v %v", a.d, a.err)
			}
		},
		"suspension": func(t *testing.T, p *polling) {
			c := p.wait(p.h, p.d.Generation)
			p.stan.post("/machines/"+p.id+"/suspended", map[string]any{"suspended": true})
			if a := get(t, c); a.err != nil || a.d == nil || !a.d.Suspended || a.d.Release == nil {
				t.Fatalf("%+v %v", a.d, a.err)
			}
			p.stan.post("/machines/"+p.id+"/suspended", map[string]any{"suspended": false})
			if got := p.desired(p.h); got.Generation != p.d.Generation {
				t.Error("resuming did not restore the generation")
			}
		},
		"a commit": func(t *testing.T, p *polling) {
			c := p.wait(p.h, p.d.Generation)
			p.commit(map[string]any{"profiles/default.json": profile{"release": "r/1", "values": profile{"a": "new"}, "owner_may_set": []string{"b"}}})
			p.srv.Sync(t.Context())
			if a := get(t, c); a.err != nil || a.d == nil || a.d.Values["a"] != "new" {
				t.Fatalf("%+v %v", a.d, a.err)
			}
		},
		"an unrelated commit": func(t *testing.T, p *polling) {
			c := p.wait(p.h, p.d.Generation)
			p.commit(map[string]any{"profiles/other.json": profile{"release": "r/1", "values": profile{"a": "x"}}})
			p.srv.Sync(t.Context())
			synctest.Wait()
			if len(c) > 0 || p.waiting(p.h) != 1 {
				t.Fatal("woke for nothing")
			}
			p.olive.post("/machines/"+p.id+"/values", map[string]any{"changes": map[string]any{"b": "3"}})
			if a := get(t, c); a.err != nil || a.d == nil {
				t.Fatal(a.err)
			}
		},
		"the oldest gives way": func(t *testing.T, p *polling) {
			first := p.wait(p.h, p.d.Generation)
			var rest []<-chan answer
			for range maxWaits {
				rest = append(rest, p.wait(p.h, p.d.Generation))
			}
			if a := get(t, first); a.d != nil || a.err != nil {
				t.Errorf("%+v %v", a.d, a.err)
			}
			// Revoking ends all the others.
			p.stan.post("/machines/"+p.id+"/revoke", map[string]any{})
			for _, c := range rest {
				wantCode(t, get(t, c).err, 403, api.ErrHostRevoked)
			}
		},
		// The server's time limits are for ordinary requests; a long poll
		// outlasts them.
		"longer than other requests": func(t *testing.T, p *polling) {
			p.stop()
			p.timeout = 300 * time.Millisecond
			p.start()
			if d, err := p.h.Desired(t.Context(), p.d.Generation, 60); d != nil || err != nil {
				t.Errorf("%v %v", d, err)
			}
		},
		"shutdown": func(t *testing.T, p *polling) {
			c := p.wait(p.h, p.d.Generation)
			start := time.Now()
			p.stop()
			if a := get(t, c); a.d != nil || a.err != nil {
				t.Errorf("%+v %v", a.d, a.err)
			}
			if d := time.Since(start); d > time.Second {
				t.Errorf("stopping took %v", d)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(t, newPolling(t)) })
		})
	}
}

// A change that comes after the service has looked and before it waits must
// still be answered.
func TestChangeRacingLongPoll(t *testing.T) {
	for name, change := range map[string]func(p *polling){
		"value": func(p *polling) {
			p.olive.post("/machines/"+p.id+"/values", map[string]any{"changes": map[string]any{"b": "3"}})
		},
		"revocation": func(p *polling) { p.olive.post("/machines/"+p.id+"/revoke", map[string]any{}) },
		"commit": func(p *polling) {
			p.commit(map[string]any{"profiles/default.json": profile{"release": "r/1", "values": profile{"a": "new"}}})
			p.srv.Sync(p.t.Context())
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var once sync.Once
				var p *polling
				p = newPolling(t, func(f *fleet) {
					f.hook = func() { once.Do(func() { change(p) }) }
				})
				start := time.Now()
				got, err := p.h.Desired(t.Context(), p.d.Generation, 60)
				if name == "revocation" {
					wantCode(t, err, 403, api.ErrHostRevoked)
				} else if err != nil || got == nil || got.Generation == p.d.Generation {
					t.Fatalf("%+v %v", got, err)
				}
				if took := time.Since(start); took != 0 {
					t.Errorf("answered after %v", took)
				}
			})
		})
	}
}

func TestStatusIsCleanedAndBounded(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.joined(olive, "one")
	d := f.desired(h)
	s, err := h.StatusFor(d)
	if err != nil {
		t.Fatal(err)
	}
	s.Machine.Hostname = "evil\u202egnp.exe\x1b[31m\n" + strings.Repeat("é", 500)
	s.Refused = "no\x00 room"
	s.OwnerPaused, s.RolledBack = true, true
	s.Components = append(s.Components, api.ComponentStatus{Name: "bad", State: "failed", Error: "it broke"})
	s.Time = time.Now().Add(time.Hour)
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	m := olive.machine(h.Token.HostID)
	if !strings.HasPrefix(m.Hostname, "evilgnp.exe[31m; é") || len(m.Hostname) > maxField+len("…") {
		t.Errorf("hostname = %q", m.Hostname)
	}
	if m.State.Key != "refused" || !strings.HasSuffix(m.State.Text, "no room") || !m.Paused || m.ClockOff < 3500 {
		t.Errorf("%+v paused %v clock %d", m.State, m.Paused, m.ClockOff)
	}
	var texts []string
	for _, e := range m.Events {
		texts = append(texts, e.Text)
	}
	for _, want := range []string{"First report", "Refused its configuration: no room", "previous release", "Paused by the owner", "bad failed: it broke"} {
		if !strings.Contains(strings.Join(texts, "\n"), want) {
			t.Errorf("no event with %q in %q", want, texts)
		}
	}
	// Saying the same again is not news.
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if again := olive.machine(h.Token.HostID); len(again.Events) != len(m.Events) {
		t.Errorf("%d events, then %d", len(m.Events), len(again.Events))
	}
	s.Components = make([]api.ComponentStatus, maxComponents+1)
	wantCode(t, h.Report(t.Context(), s), 400, "invalid_request")
	s.Components = nil
	s.Refused = strings.Repeat("x", maxStatusBody)
	wantCode(t, h.Report(t.Context(), s), 413, "invalid_request")
	s.Refused = ""
	for range 40 {
		err = h.Report(t.Context(), s)
	}
	wantCode(t, err, 429, "slow_down")
}

// A host's own problems are kept and shown. An older host sends none of them.
func TestStatusProblems(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.joined(olive, "one")
	s, err := h.StatusFor(f.desired(h))
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"docker_problem", "send_problem", "audit_waiting", "logs_waiting"} {
		if strings.Contains(string(body), name) {
			t.Fatalf("a report without problems has %s: %s", name, body)
		}
	}
	if err := h.ReportJSON(t.Context(), body); err != nil {
		t.Fatal(err)
	}
	id := h.Token.HostID
	if m := olive.machine(id); m.State.Key != "running" || m.DockerProblem != "" || m.SendProblem != "" {
		t.Errorf("an older host's report: %+v", m)
	}

	s.DockerProblem = "cannot reach\x1b[31m Docker"
	s.SendProblem = "the service answered: " + strings.Repeat("x", 2*maxMessage)
	s.AuditWaiting, s.LogsWaiting = 7, -3
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	m := olive.machine(id)
	if m.DockerProblem != "cannot reach[31m Docker" || !strings.HasPrefix(m.SendProblem, "the service answered: x") ||
		len(m.SendProblem) > maxMessage+len("…") {
		t.Errorf("docker %q, sending %q", m.DockerProblem, m.SendProblem)
	}
	stored, err := f.srv.store.Host(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if st := stored.Status; st.AuditWaiting != 7 || st.LogsWaiting != 0 || st.DockerProblem != m.DockerProblem {
		t.Errorf("stored %+v", st)
	}

	s.DockerProblem, s.SendProblem = "", ""
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if m := olive.machine(id); m.DockerProblem != "" || m.SendProblem != "" {
		t.Errorf("after the problems went: %q %q", m.DockerProblem, m.SendProblem)
	}
}

func TestPoolToken(t *testing.T) {
	off := newFleet(t)
	_, err := off.joined(off.owner(), "one").PoolToken(t.Context())
	wantCode(t, err, 404, "not_found")

	f := newFleet(t, withPoolTokens)
	olive := f.owner()
	h := f.joined(olive, "../../admin@pool")
	tok, err := h.PoolToken(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var c struct{ Sub, Iss, Scope, Jti string }
	body, err := base64.RawURLEncoding.DecodeString(strings.Split(tok.Token, ".")[1])
	if err != nil || json.Unmarshal(body, &c) != nil {
		t.Fatalf("%v %s", err, body)
	}
	if c.Sub != h.Token.HostID+"@pool.example.org" || c.Iss != "pool.example.org" || c.Scope != "condor:/ADVERTISE_STARTD" {
		t.Errorf("claims = %+v", c)
	}
	if d := time.Until(tok.Expires); d > 24*time.Hour || d < 23*time.Hour {
		t.Errorf("lifetime %v", d)
	}
	if m := olive.machine(h.Token.HostID); len(m.PoolTokens) != 1 || m.PoolTokens[0].ID != c.Jti {
		t.Errorf("recorded %+v, want %s", m.PoolTokens, c.Jti)
	}
	for range 12 {
		_, err = h.PoolToken(t.Context())
	}
	wantCode(t, err, 429, "slow_down")
}

func TestUnknownAPIPath(t *testing.T) {
	f := newFleet(t)
	for _, m := range []string{"GET", "POST", "PUT"} {
		status, body := (&browser{f: f}).request(m, "/api/v1/x", nil)
		if status != 404 || !strings.Contains(body, `"error":"not_found"`) {
			t.Errorf("%s: %d %s", m, status, body)
		}
	}
}

// Problems must be empty exactly when Render succeeds.
func TestProblemsAgreeWithRender(t *testing.T) {
	r := needy()
	values := []string{"", "a", "1", "0", "10", "true", "x y", "line\nbreak"}
	n := 0
	for _, a := range values {
		for _, b := range values {
			for _, site := range append(values, "unset") {
				for _, extra := range []bool{false, true} {
					v := map[string]string{"a": a, "b": b, "site": site}
					if site == "unset" {
						delete(v, "site")
					}
					if extra {
						v["nope"] = "1"
					}
					_, err := r.Render(v)
					if p := fleetrepo.Problems(r, v); (err == nil) != (len(p) == 0) {
						t.Fatalf("%v: Render says %v, Problems %v", v, err, p)
					}
					n++
				}
			}
		}
	}
	if n < 1000 {
		t.Fatalf("only %d cases", n)
	}
}
