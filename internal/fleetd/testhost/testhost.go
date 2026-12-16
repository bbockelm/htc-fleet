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

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/internal/fleetd/secret"
	"github.com/bbockelm/htc-zygote/release"
)

// Host is one pretend machine.
type Host struct {
	URL     string // the service
	Key     *mldsa.PrivateKey
	Machine api.Machine
	Client  *http.Client
	Now     func() time.Time
	// SelfUpdate and UpdateError are what it reports about updates of itself.
	SelfUpdate, UpdateError string
	// SendsLogs is false if its owner turned the logs off.
	SendsLogs bool
	// Feed, if it is set, is what Run sends besides.
	Feed *Feed
	// Registered makes Run wait until staff register the key, rather than
	// enroll.
	Registered bool

	Enrolled api.EnrollResponse
	Token    api.TokenResponse
}

// New makes a host with a fresh key.
func New(serviceURL, name string) *Host {
	key, err := release.GenerateKey()
	if err != nil {
		panic(err) // the system has no randomness
	}
	return &Host{URL: serviceURL, Key: key, Client: &http.Client{Timeout: 90 * time.Second}, Now: time.Now, SelfUpdate: api.SelfUpdateOn, SendsLogs: true,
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
	req, err := http.NewRequestWithContext(ctx, method, h.URL+path, bytes.NewReader(body))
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

// Enroll asks to join.
func (h *Host) Enroll(ctx context.Context) error {
	body, err := json.Marshal(api.EnrollRequest{PublicKey: h.Public().Bytes(), Machine: h.Machine})
	if err != nil {
		return err
	}
	_, err = h.do(ctx, http.MethodPost, api.EnrollPath, "application/json", body, "", &h.Enrolled)
	return err
}

// Claims returns the claims of a correct, fresh assertion.
func (h *Host) Claims() map[string]any {
	id := api.KeyThumbprint(h.Public())
	return map[string]any{"iss": id, "sub": id, "aud": h.URL + api.TokenPath, "jti": secret.New(),
		"exp": h.Now().Add(4 * time.Minute).Unix()}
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
	return h.Sign(map[string]any{"alg": api.AssertionAlg, "typ": "JWT"}, h.Claims())
}

// PostToken sends a form to the token endpoint.
func (h *Host) PostToken(ctx context.Context, form url.Values) error {
	_, err := h.do(ctx, http.MethodPost, api.TokenPath, "application/x-www-form-urlencoded", []byte(form.Encode()), "", &h.Token)
	return err
}

// DeviceForm is the form that redeems the host's device code.
func (h *Host) DeviceForm() url.Values {
	return url.Values{"grant_type": {api.GrantDevice}, "device_code": {h.Enrolled.DeviceCode},
		"client_assertion_type": {api.AssertionType}, "client_assertion": {h.Assertion()}}
}

// ClientForm is the form of an enrolled host.
func (h *Host) ClientForm() url.Values {
	return url.Values{"grant_type": {api.GrantClientCredentials},
		"client_assertion_type": {api.AssertionType}, "client_assertion": {h.Assertion()}}
}

// Poll tries once to redeem the device code.
func (h *Host) Poll(ctx context.Context) error { return h.PostToken(ctx, h.DeviceForm()) }

// Login gets an access token for an enrolled host.
func (h *Host) Login(ctx context.Context) error { return h.PostToken(ctx, h.ClientForm()) }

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
	_, err = h.do(ctx, http.MethodPost, api.StatusPath, "application/json", body, h.Token.AccessToken, nil)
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
	s := &api.Status{Generation: d.Generation, Machine: h.Machine, Time: h.Now(), Components: []api.ComponentStatus{},
		SelfUpdate: h.SelfUpdate, UpdateError: h.UpdateError, SendsLogs: h.SendsLogs}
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
	full, err := r.Render(d.Values)
	if err != nil {
		return nil, err
	}
	state := "running"
	if d.Suspended {
		state = "stopped"
	}
	for _, c := range full.Components {
		s.Components = append(s.Components, api.ComponentStatus{Name: c.Name, Image: c.Image, State: state, Since: time.Now()})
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
	say("joined", map[string]string{"host_id": h.Token.HostID})
	return h.follow(ctx, say)
}

func (h *Host) join(ctx context.Context, say func(event string, v any)) error {
	if h.Registered {
		say("key", release.FormatPublicKey(h.Public()))
		for {
			err := h.Login(ctx)
			if Code(err) == "invalid_client" {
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
