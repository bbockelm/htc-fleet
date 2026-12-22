// Package testhost plays a host against the service, for tests. It runs
// nothing.
package testhost

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
	"github.com/bbockelm/htc-fleet/release"
)

// Host is one pretend machine.
type Host struct {
	URL     string // the service
	Key     *mldsa.PrivateKey
	Machine api.Machine
	Client  *http.Client
	// SelfUpdate and UpdateError are what it reports about updates of itself,
	// and PackageUpdates whether it installs packages of updates itself.
	SelfUpdate, UpdateError string
	PackageUpdates          bool
	// SendsLogs is false if its owner turned the logs off.
	SendsLogs bool
	// Formats are the release formats it reports, and Features what it knows
	// of releases.
	Formats  []int
	Features []string
	// Feed, if it is set, is what Run sends besides.
	Feed *Feed
	// Registered makes Run wait until staff register the key, rather than
	// enroll.
	Registered bool

	Endpoints Endpoints // from the service's metadata, once it is read
	Enrolled  Enrolled
	Token     api.TokenResponse
}

// Endpoints are those of the service that a host takes from its metadata.
type Endpoints struct {
	Issuer   string `json:"issuer"`
	Register string `json:"registration_endpoint"`
	Device   string `json:"device_authorization_endpoint"`
	Token    string `json:"token_endpoint"`
}

// Enrolled is the answer to a device authorization request.
type Enrolled struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// New makes a host with a fresh key.
func New(serviceURL, name string) *Host {
	key, err := release.GenerateKey()
	if err != nil {
		panic(err) // the system has no randomness
	}
	return &Host{URL: serviceURL, Key: key, Client: &http.Client{Timeout: 90 * time.Second}, SelfUpdate: api.SelfUpdateOn, SendsLogs: true, Formats: release.Formats, Features: release.Features,
		Machine: api.Machine{Hostname: name, Product: "Test Machine", Arch: "arm64", OS: "Test Linux 1", CPUs: 20, MemoryMB: 122880,
			GPU: "Test GPU", Zygote: "test"}}
}

// Public is the host's public key.
func (h *Host) Public() *mldsa.PublicKey { return h.Key.PublicKey() }

// Error is an answer that is not a success.
type Error struct {
	Status int
	api.ErrorResponse
}

func (e *Error) Error() string {
	return fmt.Sprintf("%d %s: %s", e.Status, e.ErrorResponse.Error, e.Description)
}

// Code returns the error code of an answer, or "" if err is not one.
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.ErrorResponse.Error
	}
	return ""
}

func (h *Host) do(ctx context.Context, method, path, contentType string, body []byte, bearer string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, h.URL+strings.TrimPrefix(path, h.URL), bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := h.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		e := &Error{Status: resp.StatusCode}
		if err := json.Unmarshal(data, &e.ErrorResponse); err != nil {
			e.Description = "not an ErrorResponse: " + string(data)
		}
		return resp.StatusCode, e
	}
	if out != nil && len(data) > 0 {
		return resp.StatusCode, json.Unmarshal(data, out)
	}
	return resp.StatusCode, nil
}

// ClientID is the host's id as an OAuth client.
func (h *Host) ClientID() string { return api.KeyThumbprint(h.Public()) }

// Discover reads the service's metadata, once.
func (h *Host) Discover(ctx context.Context) error {
	if h.Endpoints.Issuer != "" {
		return nil
	}
	var e Endpoints
	if _, err := h.do(ctx, http.MethodGet, api.MetadataPath, "", nil, "", &e); err != nil {
		return err
	}
	if e.Issuer != h.URL {
		return fmt.Errorf("the metadata is for %q, not %q", e.Issuer, h.URL)
	}
	h.Endpoints = e
	return nil
}

// JWK is the host's public key.
func (h *Host) JWK() map[string]any {
	return map[string]any{"kty": "AKP", "alg": api.AssertionAlg, "use": "sig", "kid": h.ClientID(),
		"pub": base64.RawURLEncoding.EncodeToString(h.Public().Bytes())}
}

// Registration is the metadata that the host registers with.
func (h *Host) Registration() map[string]any {
	//nolint:gosec // the name of a method, not a credential
	return map[string]any{"token_endpoint_auth_method": "private_key_jwt", "grant_types": []string{api.GrantDevice, api.GrantClientCredentials},
		"scope": api.ScopeHost, "jwks": map[string]any{"keys": []any{h.JWK()}}}
}

// Register makes the host a client of the service.
func (h *Host) Register(ctx context.Context) error {
	if err := h.Discover(ctx); err != nil {
		return err
	}
	body, err := json.Marshal(h.Registration())
	if err != nil {
		return err
	}
	var out struct {
		ClientID string `json:"client_id"`
	}
	if _, err := h.do(ctx, http.MethodPost, h.Endpoints.Register, "application/json", body, "", &out); err != nil {
		return err
	}
	if out.ClientID != h.ClientID() {
		return fmt.Errorf("the service calls this host %q", out.ClientID)
	}
	return nil
}

// AuthForm is the part of a form that shows who sends it.
func (h *Host) AuthForm() url.Values {
	return url.Values{"client_id": {h.ClientID()}, "client_assertion_type": {api.AssertionType}, "client_assertion": {h.Assertion()}}
}

// AskForm is the form that asks for the host to be authorized.
func (h *Host) AskForm() url.Values {
	machine, err := json.Marshal(h.Machine)
	if err != nil {
		panic(err) // plain values
	}
	f := h.AuthForm()
	f.Set("scope", api.ScopeHost)
	f.Set(api.MachineParam, string(machine))
	return f
}

// Ask sends a form to the device authorization endpoint.
func (h *Host) Ask(ctx context.Context, form url.Values) error {
	_, err := h.do(ctx, http.MethodPost, h.Endpoints.Device, formType, []byte(form.Encode()), "", &h.Enrolled)
	return err
}

// Enroll registers the host and asks for it to be authorized.
func (h *Host) Enroll(ctx context.Context) error {
	if err := h.Register(ctx); err != nil {
		return err
	}
	return h.Ask(ctx, h.AskForm())
}

// Claims returns the claims of a correct, fresh assertion.
func (h *Host) Claims() map[string]any {
	now := time.Now()
	return map[string]any{"iss": h.ClientID(), "sub": h.ClientID(), "aud": h.URL, "jti": secret.New(),
		"iat": now.Unix(), "exp": now.Add(4 * time.Minute).Unix()}
}

// Sign makes a JWT with the host's key.
func (h *Host) Sign(header, claims map[string]any) string {
	part := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			panic(err) // maps of plain values
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	signed := part(header) + "." + part(claims)
	signature, err := h.Key.Sign(nil, []byte(signed), nil)
	if err != nil {
		panic(err) // the system has no randomness
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(signature)
}

// Assertion is a correct, fresh assertion.
func (h *Host) Assertion() string {
	return h.Sign(map[string]any{"alg": api.AssertionAlg, "typ": "JWT", "kid": h.ClientID()}, h.Claims())
}

const formType = "application/x-www-form-urlencoded"

// PostToken sends a form to the token endpoint.
func (h *Host) PostToken(ctx context.Context, form url.Values) error {
	if err := h.Discover(ctx); err != nil {
		return err
	}
	_, err := h.do(ctx, http.MethodPost, h.Endpoints.Token, formType, []byte(form.Encode()), "", &h.Token)
	return err
}

// DeviceForm is the form that redeems the host's device code.
func (h *Host) DeviceForm() url.Values {
	f := h.AuthForm()
	f.Set("grant_type", api.GrantDevice)
	f.Set("device_code", h.Enrolled.DeviceCode)
	return f
}

// ClientForm is the form of a host that has been authorized.
func (h *Host) ClientForm() url.Values {
	f := h.AuthForm()
	f.Set("grant_type", api.GrantClientCredentials)
	f.Set("scope", api.ScopeHost)
	return f
}

// Poll tries once to redeem the device code.
func (h *Host) Poll(ctx context.Context) error { return h.PostToken(ctx, h.DeviceForm()) }

// Login gets an access token for an enrolled host.
func (h *Host) Login(ctx context.Context) error { return h.PostToken(ctx, h.ClientForm()) }

// State asks where the host stands. It returns nil if that is still state.
func (h *Host) State(ctx context.Context, state string, wait int) (*api.HostState, error) {
	var st api.HostState
	q := url.Values{"state": {state}, "wait": {strconv.Itoa(wait)}}
	status, err := h.do(ctx, http.MethodGet, api.StatePath+"?"+q.Encode(), "", nil, h.Token.AccessToken, &st)
	if err != nil || status == http.StatusNotModified {
		return nil, err
	}
	return &st, nil
}

// Desired asks what to run. It returns nil if nothing changed.
func (h *Host) Desired(ctx context.Context, generation string, wait int) (*api.Desired, error) {
	var d api.Desired
	q := url.Values{"generation": {generation}, "wait": {strconv.Itoa(wait)}}
	status, err := h.do(ctx, http.MethodGet, api.DesiredPath+"?"+q.Encode(), "", nil, h.Token.AccessToken, &d)
	if err != nil || status == http.StatusNotModified {
		return nil, err
	}
	return &d, nil
}

// Report sends a status.
func (h *Host) Report(ctx context.Context, s *api.Status) error {
	body, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return h.ReportJSON(ctx, body)
}

// ReportJSON sends a report as it is written, as an older host may.
func (h *Host) ReportJSON(ctx context.Context, body []byte) error {
	_, err := h.do(ctx, http.MethodPost, api.StatusPath, "application/json", body, h.Token.AccessToken, nil)
	return err
}

// PoolToken asks for an IDTOKEN.
func (h *Host) PoolToken(ctx context.Context) (*api.PoolToken, error) {
	var t api.PoolToken
	_, err := h.do(ctx, http.MethodPost, api.PoolTokenPath, "", nil, h.Token.AccessToken, &t)
	return &t, err
}

// StatusFor is the report of a host that runs what d says.
func (h *Host) StatusFor(d *api.Desired) (*api.Status, error) {
	s := &api.Status{Generation: d.Generation, Machine: h.Machine, Time: time.Now(), Components: []api.ComponentStatus{},
		SelfUpdate: h.SelfUpdate, UpdateError: h.UpdateError, PackageUpdates: h.PackageUpdates, SendsLogs: h.SendsLogs, ReleaseFormats: h.Formats, ReleaseFeatures: h.Features}
	if d.Update != nil && s.UpdateError != "" {
		s.UpdateDigest = d.Update.Digest()
	}
	if d.Release == nil {
		return s, nil
	}
	s.ReleaseDigest = d.Release.Digest()
	var r release.Release
	if err := json.Unmarshal(d.Release.Payload, &r); err != nil {
		return nil, err
	}
	l, err := release.LayersOf(d.Values, d.ProfileValues, d.MachineValues)
	if err != nil {
		return nil, err
	}
	full, err := r.RenderLayers(l)
	if err != nil {
		return nil, err
	}
	state := "running"
	if d.Suspended {
		state = "stopped"
	}
	// As the agent reports them: a container with its image, a process with
	// its program.
	for _, c := range full.Components {
		st := api.ComponentStatus{Name: c.Name, Image: c.Image, State: state, Since: time.Now()}
		if c.IsProcess() {
			st.Image, st.Program = "", c.Program
		}
		s.Components = append(s.Components, st)
	}
	return s, nil
}

// update pretends to install an update, unless it is told to fail.
func (h *Host) update(e *release.Envelope) error {
	if e == nil || h.SelfUpdate != api.SelfUpdateOn || h.UpdateError != "" {
		return nil
	}
	var u release.Update
	if err := json.Unmarshal(e.Payload, &u); err != nil {
		return err
	}
	h.Machine.Zygote = u.Version
	return nil
}

// Run enrolls the host and then follows the service until ctx ends or the
// host is revoked. It calls say after each step.
func (h *Host) Run(ctx context.Context, say func(event string, v any)) error {
	if err := h.join(ctx, say); err != nil {
		return err
	}
	if h.Token.HostState == api.HostAwaiting {
		if err := h.awaitStaff(ctx, say); err != nil {
			return err
		}
	}
	say("joined", map[string]string{"host_id": h.Token.HostID})
	return h.follow(ctx, say)
}

// ErrNotApproved is what Run returns for a host that staff turned down, or did
// not approve in time.
var ErrNotApproved = errors.New("staff did not approve the host")

// awaitStaff waits until staff approve the host.
func (h *Host) awaitStaff(ctx context.Context, say func(event string, v any)) error {
	state := ""
	for {
		st, err := h.State(ctx, state, api.MaxWaitSeconds)
		if Code(err) == "invalid_token" {
			err = h.Login(ctx)
		}
		if strings.HasPrefix(Code(err), "temporarily") {
			err = sleep(ctx, time.Second)
		}
		if err != nil {
			return err
		}
		if st == nil {
			continue
		}
		state = st.State
		say(st.State, st)
		switch st.State {
		case api.HostActive:
			return nil
		case api.HostRefused, api.HostLapsed:
			return ErrNotApproved
		}
	}
}

func (h *Host) join(ctx context.Context, say func(event string, v any)) error {
	if h.Registered {
		say("key", release.FormatPublicKey(h.Public()))
		for {
			err := h.Login(ctx)
			if c := Code(err); c == "invalid_client" || c == "unauthorized_client" {
				err = sleep(ctx, time.Second)
				if err == nil {
					continue
				}
			}
			return err
		}
	}
	if err := h.Enroll(ctx); err != nil {
		return err
	}
	say("enrolled", h.Enrolled)
	interval := time.Duration(h.Enrolled.Interval) * time.Second
	for {
		err := h.Poll(ctx)
		if err == nil {
			return nil
		}
		switch Code(err) {
		case "slow_down":
			interval += 5 * time.Second
		case "authorization_pending":
		case "invalid_grant":
			return h.Login(ctx) // the answer to an earlier poll was lost
		default:
			return err
		}
		if err := sleep(ctx, interval); err != nil {
			return err
		}
	}
}

func (h *Host) follow(ctx context.Context, say func(event string, v any)) error {
	generation := ""
	wait := 30
	if h.Feed != nil {
		wait = 1
	}
	var last *api.Status
	for {
		d, err := h.Desired(ctx, generation, wait)
		if Code(err) == "invalid_token" {
			err = h.Login(ctx)
		}
		if strings.HasPrefix(Code(err), "temporarily") {
			err = sleep(ctx, time.Second)
		}
		if err != nil {
			return err
		}
		if h.Feed != nil && h.Token.AccessToken != "" {
			if err := h.Feed.push(ctx, h, last); err != nil && Code(err) != "invalid_token" {
				return err
			}
		}
		if d == nil {
			continue
		}
		if err := h.update(d.Update); err != nil {
			return err
		}
		s, err := h.StatusFor(d)
		if err != nil {
			return err
		}
		if err := h.Report(ctx, s); err != nil {
			return err
		}
		generation, last = d.Generation, s
		if h.Feed != nil {
			h.Feed.applied(d, s)
		}
		say("applied", map[string]any{"generation": d.Generation, "values": d.Values, "suspended": d.Suspended, "release": s.ReleaseDigest,
			"zygote": h.Machine.Zygote})
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
