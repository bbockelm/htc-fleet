package server

import (
	"context"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/internal/fleetd/fleetrepo"
	"github.com/bbockelm/htc-zygote/internal/fleetd/testhost"
	"github.com/bbockelm/htc-zygote/release"
)

func TestHostLifecycle(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.host("spark")
	if got := h.Enrolled.VerificationURIComplete; got != f.url+"/authorize?code="+h.Enrolled.UserCode {
		t.Errorf("verification_uri_complete = %s", got)
	}
	wantCode(t, h.Poll(t.Context()), 400, "authorization_pending")
	// An enrolled host that has not been authorized has no other way in.
	wantCode(t, h.Login(t.Context()), 401, "invalid_client")

	var e webEnrollmentInfo
	olive.get("/enrollments/"+strings.ToLower(h.Enrolled.UserCode), &e)
	if e.State != "open" || e.Machine != h.Machine || !e.SameIP {
		t.Errorf("enrollment = %+v", e)
	}
	olive.post("/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true, "label": "My Spark"})
	f.clock.advance(5 * time.Second)
	if err := h.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if h.Token.HostID == "" || h.Token.TokenType != "Bearer" {
		t.Fatalf("token = %+v", h.Token)
	}
	// The answer may have been lost, so the code works again for its holder.
	if err := h.Poll(t.Context()); err != nil {
		t.Errorf("second redemption: %v", err)
	}
	id := h.Token.HostID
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
	f.clock.advance(offlineAfter + time.Minute)
	if m := olive.machine(id); m.State.Key != "offline" {
		t.Errorf("after a silence: %+v", m.State)
	}
}

func TestEnrollErrors(t *testing.T) {
	f := newFleet(t, func(f *fleet) { f.cfg.Enrollment.MaxPerSource, f.cfg.Enrollment.PerMinute = 3, 12 })
	post := func(body string) error {
		resp, err := f.httpDo("POST", api.EnrollPath, body)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		e := &testhost.Error{Status: resp.StatusCode}
		if err := json.NewDecoder(resp.Body).Decode(&e.ErrorResponse); err != nil {
			t.Fatal(err)
		}
		return e
	}
	wantCode(t, post("{"), 400, "invalid_request")
	for _, size := range []int{0, 32, mldsa.MLDSA65PublicKeySize, mldsa.MLDSA87PublicKeySize - 1, mldsa.MLDSA87PublicKeySize + 1} {
		wantCode(t, post(`{"public_key":"`+base64.StdEncoding.EncodeToString(make([]byte, size))+`"}`), 400, "invalid_request")
	}
	wantCode(t, post(`{"machine":{"hostname":"`+strings.Repeat("x", maxEnrollBody)+`"}}`), 413, "invalid_request")

	h := f.joined(f.owner(), "revoked")
	f.staff().post("/machines/"+h.Token.HostID+"/revoke", map[string]any{})
	wantCode(t, h.Enroll(t.Context()), 403, api.ErrHostRevoked)

	for range 3 {
		f.host("x")
	}
	wantCode(t, f.newHost("x").Enroll(t.Context()), 429, "slow_down") // too many open
	f.clock.advance(16 * time.Minute)
	for range 3 {
		f.host("x") // the old ones have expired
	}
	var err error
	for range 20 {
		if err = f.newHost("x").Enroll(t.Context()); err != nil && strings.Contains(err.Error(), "too many requests") {
			break
		}
	}
	wantCode(t, err, 429, "slow_down")
	if !strings.Contains(err.Error(), "too many requests") {
		t.Errorf("not limited by rate: %v", err)
	}
}

func TestTokenErrors(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	other := f.host("two")
	good := map[string]any{"alg": api.AssertionAlg}
	with := func(change func(header, claims map[string]any)) url.Values {
		header, claims := map[string]any{"alg": api.AssertionAlg}, h.Claims()
		change(header, claims)
		v := h.ClientForm()
		v.Set("client_assertion", h.Sign(header, claims))
		return v
	}
	claim := func(name string, value any) url.Values {
		return with(func(_, c map[string]any) {
			if value == nil {
				delete(c, name)
			} else {
				c[name] = value
			}
		})
	}
	now := time.Now()
	set := func(v url.Values, name string, values ...string) url.Values { v[name] = values; return v }
	hs256 := func() url.Values {
		// The public key as an HMAC secret, the classic confusion.
		part := func(v any) string {
			b, _ := json.Marshal(v)
			return base64.RawURLEncoding.EncodeToString(b)
		}
		signed := part(map[string]any{"alg": "HS256"}) + "." + part(h.Claims())
		mac := hmac.New(sha256.New, h.Public().Bytes())
		mac.Write([]byte(signed))
		return set(h.ClientForm(), "client_assertion", signed+"."+base64.RawURLEncoding.EncodeToString(mac.Sum(nil)))
	}
	unsigned := func() url.Values {
		p := strings.Split(h.Sign(map[string]any{"alg": "none"}, h.Claims()), ".")
		return set(h.ClientForm(), "client_assertion", p[0]+"."+p[1]+".")
	}
	inContext := func() string {
		parts := strings.Split(h.Assertion(), ".")
		signature, err := h.Key.Sign(nil, []byte(parts[0]+"."+parts[1]), &mldsa.Options{Context: "htc-release-v1"})
		if err != nil {
			t.Fatal(err)
		}
		return parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString(signature)
	}
	replayed := h.ClientForm()
	if err := h.PostToken(t.Context(), replayed); err != nil {
		t.Fatal(err)
	}
	stranger := f.newHost("nobody")
	for name, tc := range map[string]struct {
		form   url.Values
		status int
		code   string
	}{
		"replay":                 {replayed, 401, "invalid_client"},
		"replay as another kind": {set(set(other.DeviceForm(), "client_assertion", replayed.Get("client_assertion")), "x", "y"), 400, "invalid_grant"},
		"wrong audience":         {claim("aud", "https://elsewhere.example.org"+api.TokenPath), 401, "invalid_client"},
		"audience is the origin": {claim("aud", f.url), 401, "invalid_client"},
		"audience list":          {claim("aud", []string{f.url + api.TokenPath, "https://elsewhere.example.org"}), 401, "invalid_client"},
		"no audience":            {claim("aud", nil), 401, "invalid_client"},
		"expired":                {claim("exp", now.Add(-time.Minute).Unix()), 401, "invalid_client"},
		"no expiry":              {claim("exp", nil), 401, "invalid_client"},
		"expires too late":       {claim("exp", now.Add(10*time.Minute).Unix()), 401, "invalid_client"},
		"not yet":                {claim("nbf", now.Add(2*time.Minute).Unix()), 401, "invalid_client"},
		"another issuer":         {claim("iss", "me"), 401, "invalid_client"},
		"no id":                  {claim("jti", nil), 401, "invalid_client"},
		"long id":                {claim("jti", strings.Repeat("x", maxJTI+1)), 401, "invalid_client"},
		"HS256":                  {hs256(), 401, "invalid_client"},
		"alg none":               {unsigned(), 401, "invalid_client"},
		"alg in lower case":      {with(func(hd, _ map[string]any) { hd["alg"] = "ml-dsa-87" }), 401, "invalid_client"},
		"a weaker alg":           {with(func(hd, _ map[string]any) { hd["alg"] = "ML-DSA-65" }), 401, "invalid_client"},
		"signed with a context":  {set(h.ClientForm(), "client_assertion", inContext()), 401, "invalid_client"},
		"critical header":        {with(func(hd, _ map[string]any) { hd["crit"] = []string{"b64"} }), 401, "invalid_client"},
		"signed by another":      {set(h.ClientForm(), "client_assertion", other.Sign(good, h.Claims())), 401, "invalid_client"},
		"not a JWT":              {set(h.ClientForm(), "client_assertion", "x.y"), 401, "invalid_client"},
		"no assertion type":      {set(h.ClientForm(), "client_assertion_type", ""), 401, "invalid_client"},
		"another client id":      {set(h.ClientForm(), "client_id", "me"), 401, "invalid_client"},
		"unknown key":            {stranger.ClientForm(), 401, "invalid_client"},
		"unknown grant":          {set(h.ClientForm(), "grant_type", "password"), 400, "unsupported_grant_type"},
		"repeated parameter":     {set(h.ClientForm(), "grant_type", api.GrantClientCredentials, api.GrantDevice), 400, "invalid_request"},
		"unknown device code":    {set(other.DeviceForm(), "device_code", "guess"), 400, "invalid_grant"},
		"another's device code":  {set(h.DeviceForm(), "device_code", other.Enrolled.DeviceCode), 400, "invalid_grant"},
		"stolen device code":     {set(stranger.DeviceForm(), "device_code", other.Enrolled.DeviceCode), 400, "invalid_grant"},
	} {
		t.Run(name, func(t *testing.T) {
			h.Token = api.TokenResponse{}
			wantCode(t, h.PostToken(t.Context(), tc.form), tc.status, tc.code)
			if h.Token.AccessToken != "" {
				t.Error("a token was issued")
			}
		})
	}
	resp, err := f.httpDo("POST", api.TokenPath, "{}")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("JSON body: %d", resp.StatusCode)
	}
	// None of that keeps the host out.
	if err := h.Login(t.Context()); err != nil {
		t.Error(err)
	}
	if err := h.PostToken(t.Context(), claim("aud", []string{f.url + api.TokenPath})); err != nil {
		t.Errorf("a list with the one audience: %v", err)
	}
}

// An assertion cannot be used again after a restart.
func TestReplayAcrossRestart(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	v := h.ClientForm()
	if err := h.PostToken(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	f.stop()
	f.start()
	wantCode(t, h.PostToken(t.Context(), v), 401, "invalid_client")
	if err := h.Login(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestTooManyFailures(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	bad := h.ClientForm()
	bad.Set("client_assertion", "x")
	var err error
	for range 61 {
		err = h.PostToken(t.Context(), bad)
	}
	wantCode(t, err, 429, "slow_down")
	f.clock.advance(time.Minute)
	if err := h.Login(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestDevicePolling(t *testing.T) {
	f := newFleet(t)
	olive, otto, stan := f.owner(), f.signIn("otto"), f.staff()

	t.Run("slow down", func(t *testing.T) {
		h := f.host("x")
		wantCode(t, h.Poll(t.Context()), 400, "authorization_pending")
		wantCode(t, h.Poll(t.Context()), 400, "slow_down")
		f.clock.advance(6 * time.Second) // the interval is now ten seconds
		wantCode(t, h.Poll(t.Context()), 400, "slow_down")
		f.clock.advance(15 * time.Second)
		wantCode(t, h.Poll(t.Context()), 400, "authorization_pending")
	})
	t.Run("expired", func(t *testing.T) {
		h := f.host("x")
		f.clock.advance(16 * time.Minute)
		wantCode(t, h.Poll(t.Context()), 400, "expired_token")
		olive.expect(409, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true}, nil)
	})
	t.Run("refused", func(t *testing.T) {
		h := f.host("x")
		olive.post("/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": false})
		wantCode(t, h.Poll(t.Context()), 400, "access_denied")
		olive.expect(409, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true}, nil)
	})
	claim := func(h *testhost.Host) string {
		var out struct {
			State string `json:"state"`
			ID    string `json:"machine_id"`
		}
		otto.expect(200, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true}, &out)
		if out.State != "awaiting" {
			t.Fatalf("an outsider's claim is %s", out.State)
		}
		return out.ID
	}
	t.Run("approved later", func(t *testing.T) {
		h := f.host("x")
		id := claim(h)
		wantCode(t, h.Poll(t.Context()), 400, "authorization_pending")
		wantCode(t, h.Login(t.Context()), 401, "invalid_client")
		olive.expect(409, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true}, nil)
		f.clock.advance(30 * time.Hour) // longer than the code's own life
		if err := f.srv.store.Prune(t.Context(), time.Hour, 8*time.Hour, 14*24*time.Hour); err != nil {
			t.Fatal(err)
		}
		// The host gave up on the code and asks again.
		first := h.Enrolled
		if err := h.Enroll(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantCode(t, h.Poll(t.Context()), 400, "authorization_pending")
		otto, stan = f.signIn("otto"), f.staff()
		stan.post("/approvals/"+id, map[string]any{"approve": true})
		if err := h.Poll(t.Context()); err != nil {
			t.Errorf("with the second code: %v", err)
		}
		h.Enrolled = first
		if err := h.Poll(t.Context()); err != nil {
			t.Errorf("with the first code: %v", err)
		}
		stan.expect(409, "POST", "/approvals/"+id, map[string]any{"approve": false}, nil)
	})
	t.Run("turned down", func(t *testing.T) {
		h := f.host("x")
		id := claim(h)
		stan.post("/approvals/"+id, map[string]any{"approve": false})
		wantCode(t, h.Poll(t.Context()), 400, "access_denied")
		otto.expect(404, "GET", "/machines/"+id, nil, nil)
	})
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

func TestAccessTokens(t *testing.T) {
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
	f.clock.advance(accessLife + time.Second)
	_, err := h.Desired(t.Context(), "", 0)
	wantCode(t, err, 401, "invalid_token")
}

type answer struct {
	d   *api.Desired
	err error
}

// wait starts a long poll and returns once the service has it waiting.
func (f *fleet) wait(h *testhost.Host, generation string) <-chan answer {
	f.t.Helper()
	before := f.waiting(h)
	out := make(chan answer, 1)
	go func() {
		d, err := h.Desired(f.t.Context(), generation, 60)
		out <- answer{d, err}
	}()
	eventually(f.t, "the request to wait", func() bool { return f.waiting(h) > before })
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

func get(t *testing.T, c <-chan answer) answer {
	t.Helper()
	select {
	case a := <-c:
		return a
	case <-time.After(20 * time.Second):
		t.Fatal("the long poll did not end")
		return answer{}
	}
}

func TestLongPoll(t *testing.T) {
	f := newFleet(t)
	olive, stan := f.owner(), f.staff()
	h := f.joined(olive, "one")
	id := h.Token.HostID
	d := f.desired(h)

	t.Run("no change", func(t *testing.T) {
		for _, wait := range []int{0, 1} {
			if got, err := h.Desired(t.Context(), d.Generation, wait); got != nil || err != nil {
				t.Errorf("wait %d: %v %v", wait, got, err)
			}
		}
	})
	t.Run("bad wait", func(t *testing.T) {
		_, err := h.Desired(t.Context(), d.Generation, -1)
		wantCode(t, err, 400, "invalid_request")
	})
	t.Run("a value", func(t *testing.T) {
		c := f.wait(h, d.Generation)
		olive.post("/machines/"+id+"/values", map[string]any{"changes": map[string]any{"b": "7"}})
		a := get(t, c)
		if a.err != nil || a.d == nil || a.d.Values["b"] != "7" {
			t.Fatalf("%+v %v", a.d, a.err)
		}
		d = a.d
	})
	t.Run("suspension", func(t *testing.T) {
		c := f.wait(h, d.Generation)
		stan.post("/machines/"+id+"/suspended", map[string]any{"suspended": true})
		a := get(t, c)
		if a.err != nil || a.d == nil || !a.d.Suspended || a.d.Release == nil {
			t.Fatalf("%+v %v", a.d, a.err)
		}
		stan.post("/machines/"+id+"/suspended", map[string]any{"suspended": false})
		if got := f.desired(h); got.Generation != d.Generation {
			t.Error("resuming did not restore the generation")
		}
	})
	t.Run("a commit", func(t *testing.T) {
		c := f.wait(h, d.Generation)
		f.commit(map[string]any{"profiles/default.json": profile{"release": "r/1", "values": profile{"a": "new"}, "owner_may_set": []string{"b"}}})
		f.srv.Sync(t.Context())
		a := get(t, c)
		if a.err != nil || a.d == nil || a.d.Values["a"] != "new" || a.d.Values["b"] != "7" {
			t.Fatalf("%+v %v", a.d, a.err)
		}
		d = a.d
	})
	t.Run("an unrelated commit", func(t *testing.T) {
		c := f.wait(h, d.Generation)
		f.commit(map[string]any{"profiles/other.json": profile{"release": "r/1", "values": profile{"a": "x"}}})
		f.srv.Sync(t.Context())
		select {
		case a := <-c:
			t.Fatalf("woke for nothing: %+v %v", a.d, a.err)
		case <-time.After(50 * time.Millisecond):
		}
		olive.post("/machines/"+id+"/values", map[string]any{"changes": map[string]any{"b": nil}})
		if a := get(t, c); a.err != nil || a.d == nil {
			t.Fatal(a.err)
		} else {
			d = a.d
		}
	})
	t.Run("the oldest gives way", func(t *testing.T) {
		first := f.wait(h, d.Generation)
		var rest []<-chan answer
		for range maxWaits - 1 {
			rest = append(rest, f.wait(h, d.Generation))
		}
		c := make(chan answer, 1)
		go func() {
			got, err := h.Desired(f.t.Context(), d.Generation, 60)
			c <- answer{got, err}
		}()
		if a := get(t, first); a.d != nil || a.err != nil {
			t.Errorf("%+v %v", a.d, a.err)
		}
		rest = append(rest, c)
		// Revoking ends all the others.
		eventually(t, "the last request", func() bool { return f.waiting(h) == maxWaits })
		stan.post("/machines/"+id+"/revoke", map[string]any{})
		for _, c := range rest {
			wantCode(t, get(t, c).err, 403, api.ErrHostRevoked)
		}
	})
}

// A change that comes after the service has looked and before it waits must
// still be answered.
func TestChangeRacingLongPoll(t *testing.T) {
	for name, change := range map[string]func(f *fleet, id string){
		"value": func(f *fleet, id string) {
			f.owner().post("/machines/"+id+"/values", map[string]any{"changes": map[string]any{"b": "3"}})
		},
		"revocation": func(f *fleet, id string) { f.owner().post("/machines/"+id+"/revoke", map[string]any{}) },
		"commit": func(f *fleet, _ string) {
			f.commit(map[string]any{"profiles/default.json": profile{"release": "r/1", "values": profile{"a": "new"}}})
			f.srv.Sync(f.t.Context())
		},
	} {
		t.Run(name, func(t *testing.T) {
			var once sync.Once
			var id string
			f := newFleet(t)
			h := f.joined(f.owner(), "one")
			id = h.Token.HostID
			d := f.desired(h)
			f.stop()
			f.hook = func() { once.Do(func() { change(f, id) }) }
			f.start()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			got, err := h.Desired(ctx, d.Generation, 60)
			if name == "revocation" {
				wantCode(t, err, 403, api.ErrHostRevoked)
			} else if err != nil || got == nil || got.Generation == d.Generation {
				t.Fatalf("%+v %v", got, err)
			}
		})
	}
}

// The server's time limits are for ordinary requests; a long poll outlasts
// them.
func TestLongPollOutlastsTimeouts(t *testing.T) {
	f := newFleet(t, func(f *fleet) { f.timeout = 300 * time.Millisecond })
	h := f.joined(f.owner(), "one")
	if d, err := h.Desired(t.Context(), f.desired(h).Generation, 1); d != nil || err != nil {
		t.Errorf("%v %v", d, err)
	}
}

func TestShutdownEndsLongPolls(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	c := f.wait(h, f.desired(h).Generation)
	start := time.Now()
	f.stop()
	if a := get(t, c); a.d != nil || a.err != nil {
		t.Errorf("%+v %v", a.d, a.err)
	}
	if d := time.Since(start); d > shutdownTime/2 {
		t.Errorf("stopping took %v", d)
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
	s.Time = f.clock.now().Add(time.Hour)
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
	for _, want := range []string{"first time", "Refused its configuration: no room", "previous release", "paused by its owner", "bad failed: it broke"} {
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
		status, body := (&browser{f: f}).request(m, "/api/v1/token/x", nil)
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
