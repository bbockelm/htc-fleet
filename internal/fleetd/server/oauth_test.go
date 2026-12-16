package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/internal/fleetd/store"
	"github.com/bbockelm/htc-zygote/internal/fleetd/testhost"
)

// post sends a body and returns an answer that is not a success as an error.
func (f *fleet) post(path, contentType, body string, out any) error {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodPost, f.url+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := f.client().Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		e := &testhost.Error{Status: resp.StatusCode}
		if err := json.NewDecoder(resp.Body).Decode(&e.ErrorResponse); err != nil {
			f.t.Fatal(err)
		}
		return e
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		f.t.Fatal(err)
	}
	return nil
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

const formType = "application/x-www-form-urlencoded"

// The metadata offers what the service does and nothing else.
func TestMetadata(t *testing.T) {
	f := newFleet(t)
	resp, err := f.httpDo("GET", api.MetadataPath, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var got map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil || resp.StatusCode != 200 {
		t.Fatalf("%d %v", resp.StatusCode, err)
	}
	want := map[string]any{
		"issuer": f.url, "registration_endpoint": f.url + "/oauth/register", "token_endpoint": f.url + "/oauth/token",
		"device_authorization_endpoint": f.url + "/oauth/device",
		"grant_types_supported":         []any{api.GrantDevice, api.GrantClientCredentials},
		"response_types_supported":      []any{}, "scopes_supported": []any{"host"},
		"token_endpoint_auth_methods_supported":            []any{"private_key_jwt"},
		"token_endpoint_auth_signing_alg_values_supported": []any{"ML-DSA-87"},
	}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if string(a) != string(b) {
		t.Errorf("got  %s\nwant %s", a, b)
	}
}

func TestRegistration(t *testing.T) {
	f := newFleet(t)
	h := f.newHost("one")
	register := func(m map[string]any) (map[string]any, error) {
		body, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		err = f.post(registerPath, "application/json", string(body), &out)
		return out, err
	}
	first, err := register(h.Registration())
	if err != nil {
		t.Fatal(err)
	}
	for k := range first {
		if strings.Contains(k, "secret") || strings.Contains(k, "registration") {
			t.Errorf("the answer has %s", k)
		}
	}
	// Doing it again changes nothing.
	again, err := register(h.Registration())
	if err != nil || first["client_id"] != api.KeyThumbprint(h.Public()) || again["client_id"] != first["client_id"] ||
		again["client_id_issued_at"] != first["client_id_issued_at"] {
		t.Errorf("%v, then %v: %v", first, again, err)
	}
	wantCode(t, h.Login(t.Context()), 400, errUnauthorizedClient)

	jwk := func(change map[string]any) map[string]any {
		k := h.JWK()
		maps.Copy(k, change)
		return map[string]any{"jwks": map[string]any{"keys": []any{k}}}
	}
	for name, change := range map[string]map[string]any{
		"a secret":          {"token_endpoint_auth_method": "client_secret_basic"},
		"no authentication": {"token_endpoint_auth_method": "none"},
		"no method":         {"token_endpoint_auth_method": nil},
		"code grant":        {"grant_types": []string{"authorization_code"}},
		"refresh tokens":    {"grant_types": []string{api.GrantDevice, "refresh_token"}},
		"another alg":       {"token_endpoint_auth_signing_alg": "ES256"},
		"no keys":           {"jwks": nil},
		"keys elsewhere":    {"jwks": nil, "jwks_uri": "https://example.org/keys"},
		"two keys":          {"jwks": map[string]any{"keys": []any{h.JWK(), f.newHost("x").JWK()}}},
		"a short key":       jwk(map[string]any{"pub": base64.RawURLEncoding.EncodeToString(make([]byte, mldsa.MLDSA87PublicKeySize-1))}),
		"a weaker key": jwk(map[string]any{"alg": "ML-DSA-65",
			"pub": base64.RawURLEncoding.EncodeToString(make([]byte, mldsa.MLDSA65PublicKeySize))}),
		"a key for encryption": jwk(map[string]any{"use": "enc"}),
		"an elliptic curve": {"jwks": map[string]any{"keys": []any{map[string]any{"kty": "OKP", "crv": "Ed25519", "alg": "EdDSA", "use": "sig",
			"x": base64.RawURLEncoding.EncodeToString(make([]byte, 32))}}}},
	} {
		t.Run(name, func(t *testing.T) {
			m := h.Registration()
			maps.Copy(m, change)
			_, err := register(m)
			if c := testhost.Code(err); c != "invalid_client_metadata" && c != errInvalidRequest {
				t.Errorf("%v", err)
			}
		})
	}
	wantCode(t, f.post(registerPath, "application/json", "{", nil), 400, errInvalidRequest)
	wantCode(t, f.post(registerPath, "application/json", `{"client_name":"`+strings.Repeat("x", maxRegisterBody)+`"}`, nil), 413, errInvalidRequest)

	j := f.joined(f.owner(), "revoked")
	f.staff().post("/machines/"+j.Token.HostID+"/revoke", map[string]any{})
	wantCode(t, j.Register(t.Context()), 403, api.ErrHostRevoked)
}

// Nothing but what the metadata says is there.
func TestOtherGrants(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	with := func(changes ...string) url.Values {
		form := h.ClientForm()
		for i := 0; i < len(changes); i += 2 {
			form.Set(changes[i], changes[i+1])
		}
		return form
	}
	for _, grant := range []string{"authorization_code", "password", "refresh_token", "implicit", "", "urn:ietf:params:oauth:grant-type:jwt-bearer",
		"urn:ietf:params:oauth:grant-type:token-exchange", "urn:openid:params:grant-type:ciba"} {
		h.Token = api.TokenResponse{}
		form := with("grant_type", grant, "code", "x", "refresh_token", "x", "username", "x", "password", "x", "assertion", h.Assertion())
		if err := h.PostToken(t.Context(), form); err == nil || h.Token.AccessToken != "" {
			t.Errorf("%q: %v", grant, err)
		}
	}
	// Other ways to authenticate.
	for name, form := range map[string]url.Values{
		"no assertion": {"client_id": {h.ClientID()}, "grant_type": {api.GrantClientCredentials}, "scope": {"host"}},
		"a secret":     {"client_id": {h.ClientID()}, "client_secret": {h.ClientID()}, "grant_type": {api.GrantClientCredentials}, "scope": {"host"}},
	} {
		if err := h.PostToken(t.Context(), form); err == nil {
			t.Errorf("%s: a token was issued", name)
		}
	}
	// No scope but the one, and no token that lasts.
	wantCode(t, h.PostToken(t.Context(), with("scope", "host offline_access")), 400, "invalid_scope")
	wantCode(t, h.PostToken(t.Context(), with("scope", "openid")), 400, "invalid_scope")
	wantCode(t, h.PostToken(t.Context(), with("scope", "")), 400, "invalid_scope")
	var out map[string]any
	if err := f.post(tokenPath, formType, h.ClientForm().Encode(), &out); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(out)); !slices.Equal(got, []string{"access_token", "expires_in", "host_id", "scope", "token_type"}) {
		t.Errorf("the answer has %v", got)
	}
	for _, p := range []string{"/oauth/authorize", "/oauth/introspect", "/oauth/revoke", "/oauth/par"} {
		wantCode(t, f.post(p, formType, h.ClientForm().Encode(), nil), 404, "not_found")
	}
}

// Who has only a host's public key can neither start an enrollment in its
// name nor finish one.
func TestPublicKeyIsNotEnough(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	victim, thief := f.newHost("victim"), f.newHost("thief")
	if err := victim.Register(t.Context()); err != nil {
		t.Fatal(err)
	}
	// as is a form in which the thief says that it is the victim.
	as := func(form url.Values) url.Values {
		claims := victim.Claims()
		form.Set("client_id", victim.ClientID())
		form.Set("client_assertion", thief.Sign(map[string]any{"alg": api.AssertionAlg, "kid": victim.ClientID()}, claims))
		return form
	}
	must(t, thief.Register(t.Context()))
	before := len(f.audit(store.AuditFilter{Events: []string{"fleet.enrollment.started"}}))
	wantCode(t, thief.Ask(t.Context(), as(thief.AskForm())), 401, errInvalidClient)
	if n := len(f.audit(store.AuditFilter{Events: []string{"fleet.enrollment.started"}})); n != before {
		t.Error("an enrollment was started")
	}
	// With the victim's own request under way, and authorized.
	if err := victim.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	olive.post("/enrollments/"+victim.Enrolled.UserCode, map[string]any{"accept": true})
	thief.Enrolled = victim.Enrolled
	wantCode(t, thief.PostToken(t.Context(), as(thief.DeviceForm())), 401, errInvalidClient)
	wantCode(t, thief.PostToken(t.Context(), as(thief.ClientForm())), 401, errInvalidClient)
	// Nor does the device code help another client.
	wantCode(t, thief.Poll(t.Context()), 400, errInvalidGrant)
	if thief.Token.AccessToken != "" {
		t.Error("a token was issued")
	}
	if err := victim.Poll(t.Context()); err != nil {
		t.Errorf("the victim: %v", err)
	}
}

func TestEnrollLimits(t *testing.T) { synctest.Test(t, testEnrollLimits) }

func testEnrollLimits(t *testing.T) {
	f := newFleet(t, func(f *fleet) { f.cfg.Enrollment.MaxPerSource, f.cfg.Enrollment.MaxTotal = 3, 5 })
	olive := f.owner()
	a := f.at("192.0.2.1")
	first := a.host("x")
	a.host("x")
	a.host("x")
	h := a.newHost("x")
	wantCode(t, h.Enroll(t.Context()), 429, errSlowDown)
	// A request that a person has taken does not count, nor does a second one
	// from the same machine.
	olive.post("/enrollments/"+first.Enrolled.UserCode, map[string]any{"accept": true})
	if err := h.Enroll(t.Context()); err != nil {
		t.Errorf("after one was authorized: %v", err)
	}
	if err := h.Enroll(t.Context()); err != nil {
		t.Errorf("the same again: %v", err)
	}
	wantCode(t, a.newHost("x").Enroll(t.Context()), 429, errSlowDown)
	// Other networks have their own, up to the limit for all.
	f.at("192.0.2.2").host("x")
	f.at("192.0.2.3").host("x")
	wantCode(t, f.at("192.0.2.4").newHost("x").Enroll(t.Context()), 429, errSlowDown)
	pass(16 * time.Minute)
	f.at("192.0.2.4").host("x") // the old ones have expired
}

// An IPv6 customer has many addresses, and they count together.
func TestEnrollLimitsIPv6(t *testing.T) { synctest.Test(t, testEnrollLimitsIPv6) }

func testEnrollLimitsIPv6(t *testing.T) {
	f := newFleet(t, func(f *fleet) { f.cfg.Enrollment.MaxPerSource, f.cfg.Enrollment.MaxTotal = 2, 100 })
	ask := func(address string) error {
		pass(10 * time.Second)
		return f.at(address).newHost("x").Enroll(t.Context())
	}
	for _, address := range []string{"2001:db8:0:1::1", "2001:db8:0:1::2", "2001:db8:0:2::1", "2001:db8:0:2::1"} {
		if err := ask(address); err != nil {
			t.Fatalf("%s: %v", address, err)
		}
	}
	wantCode(t, ask("2001:db8:0:1:ffff::1"), 429, errSlowDown) // the /64 has 2
	wantCode(t, ask("2001:db8:0:3::1"), 429, errSlowDown)      // the /56 has 4
	for _, address := range []string{"2001:db8:0:100::1", "2001:db8:0:200::1", "2001:db8:0:300::1", "2001:db8:0:400::1"} {
		if err := ask(address); err != nil {
			t.Fatalf("%s: %v", address, err)
		}
	}
	wantCode(t, ask("2001:db8:0:500::1"), 429, errSlowDown) // the /48 has 8
	if err := ask("2001:db8:1::1"); err != nil {
		t.Error(err)
	}
}

func TestEnrollRate(t *testing.T) {
	f := newFleet(t, func(f *fleet) { f.cfg.Enrollment.PerMinute = 3 })
	h := f.newHost("x")
	for range 3 {
		if err := h.Enroll(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	err := h.Register(t.Context())
	wantCode(t, err, 429, errSlowDown)
	err = h.Ask(t.Context(), h.AskForm())
	wantCode(t, err, 429, errSlowDown)
}

// A key that asks again replaces what it asked before.
func TestSecondRequest(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.host("x")
	first := h.Enrolled
	if err := h.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	olive.expect(409, "POST", "/enrollments/"+first.UserCode, map[string]any{"accept": true}, nil)
	second := h.Enrolled
	h.Enrolled = first
	if err := h.Poll(t.Context()); testhost.Code(err) != "expired_token" && testhost.Code(err) != errInvalidGrant {
		t.Errorf("the first code: %v", err)
	}
	h.Enrolled = second
	olive.post("/enrollments/"+second.UserCode, map[string]any{"accept": true})
	if err := h.Poll(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestDeviceRequestErrors(t *testing.T) {
	f := newFleet(t)
	h := f.newHost("x")
	must(t, h.Discover(t.Context()))
	wantCode(t, h.Ask(t.Context(), h.AskForm()), 401, errInvalidClient) // not registered
	if err := h.Register(t.Context()); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		key, value string
		status     int
		code       string
	}{
		"no scope":          {"scope", "", 400, "invalid_scope"},
		"another scope":     {"scope", "host admin", 400, "invalid_scope"},
		"no machine":        {"machine", "", 400, errInvalidRequest},
		"bad machine":       {"machine", "x", 400, errInvalidRequest},
		"no authentication": {"client_assertion", "", 401, errInvalidClient},
		"too large":         {"x", strings.Repeat("x", maxDeviceBody), 400, errInvalidRequest},
	} {
		t.Run(name, func(t *testing.T) {
			form := h.AskForm()
			form.Set(tc.key, tc.value)
			wantCode(t, h.Ask(t.Context(), form), tc.status, tc.code)
		})
	}
	if err := h.Ask(t.Context(), h.AskForm()); err != nil {
		t.Error(err)
	}
}

// A client that nobody made a host is forgotten.
func TestUnusedClientsAreForgotten(t *testing.T) { synctest.Test(t, testUnusedClientsAreForgotten) }

func testUnusedClientsAreForgotten(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h, unused := f.joined(olive, "one"), f.host("two")
	pass(25 * time.Hour)
	wantCode(t, unused.Login(t.Context()), 401, errInvalidClient)
	if err := h.Login(t.Context()); err != nil {
		t.Error(err)
	}
	if err := unused.Enroll(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestTokenErrors(t *testing.T) {
	f := newFleet(t)
	f.srv.clientLimit, f.srv.failLimit = newLimiter(1000, 1000), newLimiter(1000, 1000)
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
	stranger, thief := f.newHost("nobody"), f.newHost("thief")
	must(t, thief.Register(t.Context()))
	for name, tc := range map[string]struct {
		form   url.Values
		status int
		code   string
	}{
		"replay":                {replayed, 401, "invalid_client"},
		"another's assertion":   {set(other.DeviceForm(), "client_assertion", replayed.Get("client_assertion")), 401, "invalid_client"},
		"wrong audience":        {claim("aud", "https://elsewhere.example.org"), 401, "invalid_client"},
		"audience list":         {claim("aud", []string{f.url, "https://elsewhere.example.org"}), 401, "invalid_client"},
		"no audience":           {claim("aud", nil), 401, "invalid_client"},
		"expired":               {claim("exp", now.Add(-time.Minute).Unix()), 401, "invalid_client"},
		"no expiry":             {claim("exp", nil), 401, "invalid_client"},
		"expires too late":      {claim("exp", now.Add(10*time.Minute).Unix()), 401, "invalid_client"},
		"not yet":               {claim("nbf", now.Add(2*time.Minute).Unix()), 401, "invalid_client"},
		"another issuer":        {claim("iss", "me"), 401, "invalid_client"},
		"no id":                 {claim("jti", nil), 401, "invalid_client"},
		"HS256":                 {hs256(), 401, "invalid_client"},
		"alg none":              {unsigned(), 401, "invalid_client"},
		"alg in lower case":     {with(func(hd, _ map[string]any) { hd["alg"] = "ml-dsa-87" }), 401, "invalid_client"},
		"a weaker alg":          {with(func(hd, _ map[string]any) { hd["alg"] = "ML-DSA-65" }), 401, "invalid_client"},
		"signed with a context": {set(h.ClientForm(), "client_assertion", inContext()), 401, "invalid_client"},
		"critical header":       {with(func(hd, _ map[string]any) { hd["crit"] = []string{"b64"} }), 401, "invalid_client"},
		"signed by another":     {set(h.ClientForm(), "client_assertion", other.Sign(good, h.Claims())), 401, "invalid_client"},
		"not a JWT":             {set(h.ClientForm(), "client_assertion", "x.y"), 401, "invalid_client"},
		"no assertion type":     {set(h.ClientForm(), "client_assertion_type", ""), 401, "invalid_client"},
		"another client id":     {set(h.ClientForm(), "client_id", "me"), 401, "invalid_client"},
		"unknown key":           {stranger.ClientForm(), 401, "invalid_client"},
		"repeated parameter":    {set(h.ClientForm(), "grant_type", api.GrantClientCredentials, api.GrantDevice), 400, "invalid_request"},
		"unknown device code":   {set(other.DeviceForm(), "device_code", "guess"), 400, "invalid_grant"},
		"another's device code": {set(h.DeviceForm(), "device_code", other.Enrolled.DeviceCode), 400, "invalid_grant"},
		"stolen device code":    {set(thief.DeviceForm(), "device_code", other.Enrolled.DeviceCode), 400, "invalid_grant"},
	} {
		t.Run(name, func(t *testing.T) {
			h.Token = api.TokenResponse{}
			wantCode(t, h.PostToken(t.Context(), tc.form), tc.status, tc.code)
			if h.Token.AccessToken != "" {
				t.Error("a token was issued")
			}
		})
	}
	resp, err := f.httpDo("POST", tokenPath, "{}")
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
	if err := h.PostToken(t.Context(), claim("aud", []string{f.url})); err != nil {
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

// What one host does too often, or what others do from its network, does not
// keep a host of the fleet out.
func TestTokenLimits(t *testing.T) { synctest.Test(t, testTokenLimits) }

func testTokenLimits(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h, other := f.joined(olive, "one"), f.joined(olive, "two")
	stranger := f.newHost("stranger")
	var err error
	for range 61 {
		err = stranger.PostToken(t.Context(), stranger.ClientForm())
	}
	wantCode(t, err, 429, errSlowDown)
	must(t, h.Login(t.Context()))
	// Somebody who only names a host uses up that host's share in the
	// network, and not another's.
	for range 30 {
		form := h.ClientForm()
		form.Set("client_assertion", stranger.Sign(map[string]any{"alg": api.AssertionAlg}, h.Claims()))
		err = h.PostToken(t.Context(), form)
	}
	wantCode(t, err, 429, errSlowDown)
	must(t, other.Login(t.Context()))
	h.Client = f.at("192.0.2.1").client()
	must(t, h.Login(t.Context()))
	pass(time.Minute)
	must(t, stranger.Register(t.Context()))

	// One client is limited wherever it is, before anything is stored.
	count := 0
	for range 100 {
		if err = h.Login(t.Context()); err != nil {
			break
		}
		count++
	}
	wantCode(t, err, 429, errSlowDown)
	if count > 31 {
		t.Errorf("%d times in a minute", count)
	}
	must(t, other.Login(t.Context()))
	pass(5 * time.Second)
	must(t, h.Login(t.Context()))
}

func TestSlowDown(t *testing.T) { synctest.Test(t, testSlowDown) }

func testSlowDown(t *testing.T) {
	h := newFleet(t).host("x")
	for _, step := range []struct {
		after time.Duration
		want  string
	}{{0, "authorization_pending"}, {0, errSlowDown}, {6 * time.Second, errSlowDown}, {20 * time.Second, "authorization_pending"}} {
		pass(step.after)
		wantCode(t, h.Poll(t.Context()), 400, step.want)
	}
}

func TestCodeExpires(t *testing.T) { synctest.Test(t, testCodeExpires) }

func testCodeExpires(t *testing.T) {
	f := newFleet(t)
	h := f.host("x")
	pass(15*time.Minute - 5*time.Second)
	wantCode(t, h.Poll(t.Context()), 400, "authorization_pending")
	pass(6 * time.Second)
	wantCode(t, h.Poll(t.Context()), 400, "expired_token")
	f.owner().expect(409, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true}, nil)
}

func TestRefusedByPerson(t *testing.T) {
	f := newFleet(t)
	olive, h := f.owner(), f.host("x")
	olive.post("/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": false})
	wantCode(t, h.Poll(t.Context()), 400, "access_denied")
	olive.expect(409, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true}, nil)
	wantCode(t, h.Login(t.Context()), 400, errUnauthorizedClient)
}

// claim has an outsider authorize a machine, which then waits for staff.
func (p *browser) claim(h *testhost.Host) string {
	p.f.t.Helper()
	var out struct {
		State string `json:"state"`
		ID    string `json:"machine_id"`
	}
	p.expect(200, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true}, &out)
	if out.State != "awaiting" {
		p.f.t.Fatalf("an outsider's claim is %s", out.State)
	}
	return out.ID
}

func TestApprovedLater(t *testing.T) { synctest.Test(t, testApprovedLater) }

func testApprovedLater(t *testing.T) {
	f := newFleet(t)
	h := f.host("x")
	id := f.signIn("otto").claim(h)
	wantCode(t, h.Poll(t.Context()), 400, "authorization_pending")
	wantCode(t, h.Login(t.Context()), 400, errUnauthorizedClient)
	f.owner().expect(409, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true}, nil)
	pass(30 * time.Hour) // longer than the code's own life
	wantCode(t, h.Poll(t.Context()), 400, "authorization_pending")
	// A host that restarts asks again, and nobody has to answer that.
	must(t, h.Enroll(t.Context()))
	if h.Enrolled.ExpiresIn < 24*3600 {
		t.Errorf("the code lasts %d seconds", h.Enrolled.ExpiresIn)
	}
	wantCode(t, h.Poll(t.Context()), 400, "authorization_pending")
	f.signIn("otto").expect(409, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true}, nil)
	stan := f.staff()
	stan.post("/approvals/"+id, map[string]any{"approve": true})
	pass(5 * time.Second)
	must(t, h.Poll(t.Context()))
	stan.expect(409, "POST", "/approvals/"+id, map[string]any{"approve": false}, nil)
}

func TestTurnedDownByStaff(t *testing.T) {
	f := newFleet(t)
	h, otto := f.host("x"), f.signIn("otto")
	id := otto.claim(h)
	f.staff().post("/approvals/"+id, map[string]any{"approve": false})
	if err := h.Poll(t.Context()); testhost.Code(err) != "access_denied" {
		t.Errorf("%v", err)
	}
	wantCode(t, h.Login(t.Context()), 400, errUnauthorizedClient)
	otto.expect(404, "GET", "/machines/"+id, nil, nil)
}

// Staff register the key of a machine that has asked already.
func TestRegisteredWhileAsking(t *testing.T) {
	f := newFleet(t)
	h := f.host("x")
	f.staff().post("/keys", map[string]any{"public_key": encodeKey(h), "label": "lab", "profile": "default"})
	must(t, h.Poll(t.Context()))
}

// What lets somebody in is not in the files, not even in the database's free
// pages, nor in the audit log.
func TestSecretsAreNotStored(t *testing.T) {
	f := newFleet(t, withPoolTokens)
	olive := f.owner()
	h := f.joined(olive, "one")
	first := h.Enrolled
	must(t, h.Login(t.Context()))
	tok, err := h.PoolToken(t.Context())
	must(t, err)
	assertion := h.Assertion()
	form := h.ClientForm()
	form.Set("client_assertion", assertion)
	must(t, h.PostToken(t.Context(), form))
	f.stop()
	secrets := map[string]string{"device code": first.DeviceCode, "user code": first.UserCode, "access token": h.Token.AccessToken,
		"session": olive.cookie, "pool token": tok.Token, "assertion": assertion}
	found := false
	must(t, filepath.WalkDir(f.cfg.DataDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data := readFile(t, path)
		found = found || bytes.Contains(data, []byte(h.Token.HostID))
		for what, v := range secrets {
			if v == "" || bytes.Contains(data, []byte(v)) {
				t.Errorf("%s holds the %s", path, what)
			}
		}
		return nil
	}))
	if !found {
		t.Error("the search does not work")
	}
}

// An enrollment leaves one entry for each step, whoever asks how often.
func TestEnrollmentIsRecorded(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	must(t, h.Login(t.Context()))
	f.desired(h)
	var names []string
	for _, e := range f.audit(store.AuditFilter{Events: []string{"fleet.enrollment.started", "fleet.machine.authorized", "fleet.enrollment.finished"}}) {
		names = append(names, e.Event)
	}
	if !slices.Equal(names, []string{"fleet.enrollment.finished", "fleet.machine.authorized", "fleet.enrollment.started"}) {
		t.Errorf("%q", names)
	}
}
