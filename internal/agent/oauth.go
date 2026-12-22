package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"authelia.com/provider/jose"
	"authelia.com/provider/jose/jwt"

	"github.com/bbockelm/htc-fleet/api"
)

// Error codes of RFC 6749 and RFC 8628 that mean something to a host.
const (
	errInvalidClient = "invalid_client"      // the service does not know the key
	errUnauthorized  = "unauthorized_client" // it does, but nobody has authorized the host
	errInvalidGrant  = "invalid_grant"
	errPending       = "authorization_pending"
	errSlowDown      = "slow_down"
	errExpired       = "expired_token"
	errDenied        = "access_denied"
)

// errMisfit is an answer that cannot come from the service in the settings.
var errMisfit = errors.New(`check "service" in the settings`)

// metadata is the part of RFC 8414 that a host uses.
type metadata struct {
	Issuer              string `json:"issuer"`
	Token               string `json:"token_endpoint"`
	Registration        string `json:"registration_endpoint"`
	DeviceAuthorization string `json:"device_authorization_endpoint"`
}

// check refuses metadata that would send credentials to somebody else.
func (m *metadata) check(base string) error {
	if m.Issuer != base {
		return fmt.Errorf("%s says that it is %q: %w", base, m.Issuer, errMisfit)
	}
	home, err := url.Parse(base)
	if err != nil {
		return err
	}
	for name, endpoint := range map[string]string{
		"token_endpoint": m.Token, "registration_endpoint": m.Registration, "device_authorization_endpoint": m.DeviceAuthorization,
	} {
		if endpoint == "" && name != "token_endpoint" {
			continue
		}
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, home.Host) || u.User != nil || u.Fragment != "" {
			return fmt.Errorf("%s has its %s at %q, which is not at the same address: %w", base, name, endpoint, errMisfit)
		}
	}
	return nil
}

// discover returns the service's metadata, asking for it if need be.
func (f *fleet) discover(ctx context.Context) (*metadata, error) {
	f.mu.Lock()
	m := f.meta
	f.mu.Unlock()
	if m != nil {
		return m, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.base+api.MetadataPath, nil)
	if err != nil {
		return nil, err
	}
	m = new(metadata)
	if status, err := f.send(req, m); err != nil {
		return nil, err
	} else if status != http.StatusOK {
		return nil, fmt.Errorf("%s answered with status %d", f.base, status)
	}
	if err := m.check(f.base); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.meta = m
	return m, nil
}

// Probe asks the service at base for what a machine needs to enroll, and
// says what is wrong if it cannot have it. cfg, if there is one, may name
// roots for the service's certificate.
func Probe(ctx context.Context, cfg *Config, base string) error {
	var transport http.RoundTripper
	if cfg != nil {
		transport = cfg.transport()
	}
	m, err := newFleet(base, transport, nil, &secrets{}, func() bool { return false }).discover(ctx)
	switch {
	case err != nil:
		return err
	case m.DeviceAuthorization == "":
		return fmt.Errorf("%s takes no new machines", base)
	}
	return nil
}

// oauth makes a request to an endpoint of the service, which is empty if the
// service does not have it.
func (f *fleet) oauth(ctx context.Context, endpoint func(*metadata) string, contentType string, body func() ([]byte, error), out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	m, err := f.discover(ctx)
	if err != nil {
		return err
	}
	address := endpoint(m)
	if address == "" {
		return fmt.Errorf("%s does not let machines ask to be connected: %w", f.base, errMisfit)
	}
	data, err := body()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	_, err = f.send(req, out)
	if code := errorCode(err); err != nil && code != errPending && code != errSlowDown {
		// The endpoint may have moved.
		f.mu.Lock()
		f.meta = nil
		f.mu.Unlock()
	}
	return err
}

// ask sends a form, with an assertion that is used only once.
func (f *fleet) ask(ctx context.Context, endpoint func(*metadata) string, form url.Values, out any) error {
	return f.oauth(ctx, endpoint, "application/x-www-form-urlencoded", func() ([]byte, error) {
		assertion, err := f.assertion()
		if err != nil {
			return nil, err
		}
		form.Set("client_assertion_type", api.AssertionType)
		form.Set("client_assertion", assertion)
		return []byte(form.Encode()), nil
	}, out)
}

// assertion proves possession of the key to the service.
func (f *fleet) assertion() (string, error) {
	id := f.thumbprint()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ML_DSA_87, Key: f.key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", id))
	if err != nil {
		return "", err
	}
	now := time.Now().Add(f.clockError())
	return jwt.Signed(signer).Claims(map[string]any{
		"iss": id, "sub": id, "aud": f.base, "exp": now.Add(2 * time.Minute).Unix(), "jti": randomID(),
	}).Serialize()
}

// register makes the service know the key (RFC 7591). That gives no access, and
// doing it again changes nothing.
func (f *fleet) register(ctx context.Context) error {
	id := f.thumbprint()
	var answer struct {
		ClientID string `json:"client_id"`
	}
	err := f.oauth(ctx, func(m *metadata) string { return m.Registration }, "application/json", func() ([]byte, error) {
		return json.Marshal(map[string]any{ //nolint:gosec // only the public key is in it
			"jwks": jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
				{Key: f.key.PublicKey(), KeyID: id, Use: "sig", Algorithm: api.AssertionAlg},
			}},
			"token_endpoint_auth_method":      "private_key_jwt",
			"token_endpoint_auth_signing_alg": api.AssertionAlg,
			"grant_types":                     []string{api.GrantDevice, api.GrantClientCredentials},
			"response_types":                  []string{},
			"scope":                           api.ScopeHost,
		})
	}, &answer)
	if err == nil && answer.ClientID != id {
		err = fmt.Errorf("%s registered this machine under the wrong name %q", f.base, answer.ClientID)
	}
	return err
}

// getToken asks for an access token. The form says why one should be given.
func (f *fleet) getToken(ctx context.Context, form url.Values) error {
	var t api.TokenResponse
	if err := f.ask(ctx, func(m *metadata) string { return m.Token }, form, &t); err != nil {
		return err
	}
	if t.AccessToken == "" || t.HostID == "" || !strings.EqualFold(t.TokenType, "Bearer") {
		return fmt.Errorf("%s answered without a token", f.base)
	}
	f.secrets.add(t.AccessToken)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.token, f.hostID = t.AccessToken, t.HostID
	f.awaiting = t.HostState == api.HostAwaiting
	// Renewing early means no request starts with a token about to expire.
	f.expires = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second * 4 / 5)
	f.registering, f.registerNext = backoff{max: time.Hour}, time.Time{}
	return nil
}

func (f *fleet) signedIn() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.token != "" && time.Now().Before(f.expires)
}

// signIn makes sure that there is a valid access token. A host that was
// accepted once registers again if the service has lost its key.
func (f *fleet) signIn(ctx context.Context) error {
	if f.signedIn() {
		return nil
	}
	return f.authenticate(ctx, func() bool {
		if !f.accepted() {
			return false
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if time.Now().Before(f.registerNext) {
			return false
		}
		f.registerNext = time.Now().Add(f.registering.next())
		return true
	})
}

// authenticate gets an access token. If the service does not know this host,
// mayRegister decides whether to register it.
func (f *fleet) authenticate(ctx context.Context, mayRegister func() bool) error {
	select {
	case f.turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-f.turn }()
	if f.signedIn() {
		return nil
	}
	try := func() error {
		return f.getToken(ctx, url.Values{"grant_type": {api.GrantClientCredentials}, "scope": {api.ScopeHost}})
	}
	before := f.clockError()
	err := try()
	if errorCode(err) == errInvalidClient && (f.clockError()-before).Abs() > time.Minute {
		err = try() // our clock was the reason, and the refusal had the right time
	}
	if errorCode(err) != errInvalidClient || !mayRegister() {
		return err
	}
	if err := f.register(ctx); err != nil {
		return err
	}
	return try()
}

func (f *fleet) clockError() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.skew
}

func (f *fleet) signOut() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.token = ""
}

// DeviceCode is the answer to a device authorization request (RFC 8628).
type DeviceCode struct {
	DeviceCode              string `json:"device_code,omitempty"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete,omitempty"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval,omitempty"`
}

func (f *fleet) authorizeDevice(ctx context.Context, m api.Machine) (*DeviceCode, error) {
	machine, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	var d DeviceCode
	err = f.ask(ctx, func(m *metadata) string { return m.DeviceAuthorization },
		url.Values{"scope": {api.ScopeHost}, api.MachineParam: {string(machine)}}, &d)
	if err != nil {
		return nil, err
	}
	if d.DeviceCode == "" || d.UserCode == "" || d.ExpiresIn <= 0 || !forBrowser(d.VerificationURI) ||
		d.VerificationURIComplete != "" && !forBrowser(d.VerificationURIComplete) {
		return nil, fmt.Errorf("%s answered without a code", f.base)
	}
	f.secrets.add(d.DeviceCode)
	f.secrets.add(d.UserCode)
	d.UserCode = printable(d.UserCode)
	return &d, nil
}

func forBrowser(address string) bool {
	u, err := url.Parse(address)
	return err == nil && u.Scheme == "https" && u.Host != ""
}

// printable makes text from the service safe for a terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, s)
}

// EnrollEvent is one step of an enrollment, for the person at the terminal.
type EnrollEvent struct {
	Code *DeviceCode `json:"code,omitempty"` // show this; the device code itself is left out
	Note string      `json:"note,omitempty"`
	// Awaiting says that the owner accepted the machine, and that staff have
	// yet to approve it.
	Awaiting *Approval `json:"awaiting,omitempty"`
	Done     bool      `json:"done,omitempty"`
	Fail     string    `json:"fail,omitempty"` // it is over, without success
}

// Approval is what is known of the wait for staff.
type Approval struct {
	Owner string    `json:"owner"`
	Until time.Time `json:"until,omitzero"`
}

// enroll gets this host accepted: at once if somebody authorized its key
// already, and otherwise once a person has approved the code it shows.
func (f *fleet) enroll(ctx context.Context, m api.Machine, show func(EnrollEvent)) error {
	var b backoff
	expired := false // a code expired, and another is needed if the service still does not know this host
	for {
		f.signOut()
		err := f.authenticate(ctx, func() bool { return true })
		if err == nil {
			return nil
		}
		if errorCode(err) == errUnauthorized {
			var code *DeviceCode
			if code, err = f.authorizeDevice(ctx, m); err == nil {
				b = backoff{}
				if expired {
					show(EnrollEvent{Note: "That code has expired. Here is a new one."})
					expired = false
				}
				shown := *code
				shown.DeviceCode = ""
				show(EnrollEvent{Code: &shown})
				err = f.awaitApproval(ctx, code)
			}
		}
		switch code := errorCode(err); {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case code == errExpired:
			// Its owner may have accepted it all the same.
			expired = true
			continue
		case passing(err), code == errInvalidClient, code == errInvalidGrant:
			show(EnrollEvent{Note: strings.TrimSuffix(err.Error(), ".") + ". Trying again."})
		default:
			return err
		}
		if !b.wait(ctx) {
			return ctx.Err()
		}
	}
}

// passing reports whether an error may go away by itself.
func passing(err error) bool {
	if errors.Is(err, errMisfit) {
		return false
	}
	var e *apiError
	return !errors.As(err, &e) || e.status >= 500 || e.status == http.StatusTooManyRequests ||
		e.status == http.StatusNotFound && !notTaken(err)
}

// awaitApproval polls as RFC 8628 says.
func (f *fleet) awaitApproval(ctx context.Context, code *DeviceCode) error {
	interval := time.Duration(code.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	deadline := time.Now().Add(time.Duration(code.ExpiresIn) * time.Second)
	for {
		if !sleep(ctx, interval) {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return &apiError{ErrorResponse: api.ErrorResponse{Error: errExpired}}
		}
		err := f.getToken(ctx, url.Values{"grant_type": {api.GrantDevice}, "device_code": {code.DeviceCode}})
		switch {
		case err == nil:
			return nil
		case errorCode(err) == errPending:
		case errorCode(err) == errSlowDown:
			interval += 5 * time.Second
		case passing(err):
			interval = max(interval, min(2*interval, time.Minute))
		default:
			return err
		}
	}
}
