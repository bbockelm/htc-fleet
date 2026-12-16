package agent

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/release"
)

// loadHostKey returns this host's key, making it on first use.
func loadHostKey(dir string) (*mldsa.PrivateKey, error) {
	path := filepath.Join(dir, "host.key")
	data, err := os.ReadFile(path) //nolint:gosec // our own file
	if errors.Is(err, fs.ErrNotExist) {
		if err := makeHostKey(dir, path); err != nil {
			return nil, err
		}
		data, err = os.ReadFile(path) //nolint:gosec // our own file
	}
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s can be read by other users; it should have mode 0600", path)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s is not a PEM file", path)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	key, ok := parsed.(*mldsa.PrivateKey)
	if !ok || key.PublicKey().Parameters() != mldsa.MLDSA87() {
		return nil, fmt.Errorf("%s is not an ML-DSA-87 key", path)
	}
	return key, nil
}

// makeHostKey puts a new key at path unless another process gets there first.
func makeHostKey(dir, path string) error {
	key, err := release.GenerateKey()
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".host.key."+randomID())
	if err := writeFile(dir, tmp, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	if err := os.Link(tmp, path); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return syncDir(dir)
}

func randomID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails
	return base64.RawURLEncoding.EncodeToString(b)
}

// apiError is a 4xx or 5xx answer from the service.
type apiError struct {
	status     int
	retryAfter time.Duration // what the service asked for, or zero
	api.ErrorResponse
}

func (e *apiError) Error() string {
	switch {
	case e.Description != "":
		return "the service answered: " + e.Description
	case e.ErrorResponse.Error != "":
		return "the service answered: " + e.ErrorResponse.Error
	}
	return "the service answered: " + http.StatusText(e.status)
}

func errorCode(err error) string {
	var e *apiError
	if errors.As(err, &e) {
		return e.ErrorResponse.Error
	}
	return ""
}

func isRevoked(err error) bool { return errorCode(err) == api.ErrHostRevoked }

// fleet is the service as seen from this host.
type fleet struct {
	base string
	http *http.Client
	key  *mldsa.PrivateKey
	// secrets learns every credential that the service hands out.
	secrets *secrets

	mu      sync.Mutex
	token   string // in memory only
	expires time.Time
	hostID  string
	skew    time.Duration // the service's clock less ours
}

func newFleet(base string, transport http.RoundTripper, key *mldsa.PrivateKey, hidden *secrets) *fleet {
	return &fleet{base: base, key: key, secrets: hidden, http: &http.Client{
		Transport: transport,
		// A redirect would carry credentials somewhere else.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (f *fleet) thumbprint() string {
	return api.KeyThumbprint(f.key.PublicKey())
}

// assertion proves possession of the key to one endpoint of the service.
func (f *fleet) assertion(path string) (string, error) {
	f.mu.Lock()
	now := time.Now().Add(f.skew)
	f.mu.Unlock()
	id := f.thumbprint()
	claims, _ := json.Marshal(map[string]any{
		"iss": id, "sub": id, "aud": f.base + path,
		"exp": now.Add(2 * time.Minute).Unix(), "jti": randomID(),
	})
	enc := base64.RawURLEncoding.EncodeToString
	signed := enc([]byte(`{"alg":"`+api.AssertionAlg+`","typ":"JWT"}`)) + "." + enc(claims)
	signature, err := f.key.Sign(nil, []byte(signed), &mldsa.Options{})
	return signed + "." + enc(signature), err
}

// send makes one request and decodes the answer. It returns the status; a
// status of 400 or above is also an apiError.
func (f *fleet) send(req *http.Request, out any) (int, error) {
	resp, err := f.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, fmt.Errorf("cannot reach %s: %w", f.base, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if date, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		f.mu.Lock()
		// The header has whole seconds; small differences mean nothing.
		if f.skew = time.Until(date); f.skew.Abs() < 5*time.Second {
			f.skew = 0
		}
		f.mu.Unlock()
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return 0, fmt.Errorf("cannot reach %s: %w", f.base, err)
	}
	switch {
	case resp.StatusCode >= 400:
		e := &apiError{status: resp.StatusCode, retryAfter: retryAfter(resp.Header.Get("Retry-After"))}
		_ = json.Unmarshal(data, &e.ErrorResponse)
		return resp.StatusCode, e
	case resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotModified:
		return 0, fmt.Errorf("%s answered with a redirect", f.base)
	case resp.StatusCode == http.StatusOK && out != nil:
		if err := json.Unmarshal(data, out); err != nil {
			return 0, fmt.Errorf("%s gave an answer that makes no sense: %w", f.base, err)
		}
	}
	return resp.StatusCode, nil
}

// retryAfter reads the header of that name, which has seconds or a date.
func retryAfter(value string) time.Duration {
	if n, err := strconv.Atoi(value); err == nil {
		return max(0, time.Duration(min(n, 1<<30))*time.Second)
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(0, time.Until(at))
	}
	return 0
}

// getToken asks for an access token. Beyond the assertion, form says why one
// should be given.
func (f *fleet) getToken(ctx context.Context, form url.Values) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	form.Set("client_assertion_type", api.AssertionType)
	assertion, err := f.assertion(api.TokenPath)
	if err != nil {
		return err
	}
	form.Set("client_assertion", assertion)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.base+api.TokenPath, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var t api.TokenResponse
	if status, err := f.send(req, &t); err != nil {
		return err
	} else if status != http.StatusOK || t.AccessToken == "" || t.HostID == "" {
		return fmt.Errorf("%s answered without a token", f.base)
	}
	f.secrets.add(t.AccessToken)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.token, f.hostID = t.AccessToken, t.HostID
	// Renewing early means no request starts with a token about to expire.
	f.expires = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second * 4 / 5)
	return nil
}

// signIn makes sure that there is a valid access token.
func (f *fleet) signIn(ctx context.Context) error {
	f.mu.Lock()
	ok := f.token != "" && time.Now().Before(f.expires)
	f.mu.Unlock()
	if ok {
		return nil
	}
	return f.getToken(ctx, url.Values{"grant_type": {api.GrantClientCredentials}})
}

func (f *fleet) signOut() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.token = ""
}

// call makes an authorized request, signing in again once if the service no
// longer takes the token.
func (f *fleet) call(ctx context.Context, method, path string, in, out any) (int, error) {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return 0, err
		}
	}
	return f.exchange(ctx, method, path, body, false, out)
}

// exchange is call with a body that is JSON already, which it may compress.
func (f *fleet) exchange(ctx context.Context, method, path string, body []byte, compress bool, out any) (int, error) {
	isJSON := body != nil
	if compress {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		_, err := w.Write(body)
		if err := errors.Join(err, w.Close()); err != nil {
			return 0, err
		}
		body = b.Bytes()
	}
	for again := true; ; again = false {
		if err := f.signIn(ctx); err != nil {
			return 0, err
		}
		req, err := http.NewRequestWithContext(ctx, method, f.base+path, bytes.NewReader(body))
		if err != nil {
			return 0, err
		}
		f.mu.Lock()
		req.Header.Set("Authorization", "Bearer "+f.token)
		f.mu.Unlock()
		if isJSON {
			req.Header.Set("Content-Type", "application/json")
		}
		if compress {
			req.Header.Set("Content-Encoding", "gzip")
		}
		status, err := f.send(req, out)
		if status == http.StatusUnauthorized && !isRevoked(err) {
			f.signOut()
			if again {
				continue
			}
		}
		return status, err
	}
}

// desired waits for something other than generation to be wanted. It returns
// nil if nothing changed.
func (f *fleet) desired(ctx context.Context, generation string) (*api.Desired, error) {
	ctx, cancel := context.WithTimeout(ctx, (api.MaxWaitSeconds+30)*time.Second)
	defer cancel()
	q := url.Values{"generation": {generation}, "wait": {strconv.Itoa(api.MaxWaitSeconds)}}
	var d api.Desired
	status, err := f.call(ctx, http.MethodGet, api.DesiredPath+"?"+q.Encode(), nil, &d)
	if err != nil || status == http.StatusNotModified {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%s answered with status %d", f.base, status)
	}
	return &d, nil
}

func (f *fleet) report(ctx context.Context, s *api.Status) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := f.call(ctx, http.MethodPost, api.StatusPath, s, nil)
	return err
}

// poolToken returns nil if the service issues none.
func (f *fleet) poolToken(ctx context.Context) (*api.PoolToken, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var t api.PoolToken
	status, err := f.call(ctx, http.MethodPost, api.PoolTokenPath, nil, &t)
	if status == http.StatusNotFound && !isRevoked(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f.secrets.add(t.Token)
	if t.Token == "" || !t.Expires.After(time.Now()) {
		return nil, errors.New("the service sent a pool token that is empty or has expired")
	}
	return &t, nil
}

func (f *fleet) beginEnrollment(ctx context.Context, m api.Machine) (*api.EnrollResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	assertion, err := f.assertion(api.EnrollPath)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(api.EnrollRequest{PublicKey: f.key.PublicKey().Bytes(), Assertion: assertion, Machine: m})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.base+api.EnrollPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	var r api.EnrollResponse
	if status, err := f.send(req, &r); err != nil {
		return nil, err
	} else if status != http.StatusOK || r.DeviceCode == "" || r.UserCode == "" || r.ExpiresIn <= 0 {
		return nil, fmt.Errorf("%s answered without a code", f.base)
	}
	f.secrets.add(r.DeviceCode)
	f.secrets.add(r.UserCode)
	return &r, nil
}

// EnrollEvent is one step of an enrollment, for the person at the terminal.
type EnrollEvent struct {
	Code *api.EnrollResponse `json:"code,omitempty"` // show this
	Note string              `json:"note,omitempty"`
	Done bool                `json:"done,omitempty"`
	Fail string              `json:"fail,omitempty"` // it is over, without success
}

// enroll gets this host accepted: at once if its key is registered already,
// and otherwise once a person has approved the code it shows.
func (f *fleet) enroll(ctx context.Context, m api.Machine, show func(EnrollEvent)) error {
	var b backoff
	// retry reports whether to go on after a failure that may pass.
	retry := func(err error) bool {
		show(EnrollEvent{Note: err.Error() + ". Trying again."})
		return b.wait(ctx)
	}
	for {
		f.signOut()
		err := f.signIn(ctx)
		if err == nil {
			return nil
		}
		if passing(err) {
			if !retry(err) {
				return ctx.Err()
			}
			continue
		}
		code, err := f.beginEnrollment(ctx, m)
		if err != nil {
			if !passing(err) {
				return err
			}
			if !retry(err) {
				return ctx.Err()
			}
			continue
		}
		b = backoff{}
		show(EnrollEvent{Code: code})
		switch err := f.awaitApproval(ctx, code); {
		case errorCode(err) == "expired_token":
			show(EnrollEvent{Note: "That code has expired. Here is a new one."})
		default:
			return err
		}
	}
}

// passing reports whether an error may go away by itself.
func passing(err error) bool {
	var e *apiError
	return !errors.As(err, &e) || e.status >= 500 || e.status == http.StatusTooManyRequests
}

// awaitApproval polls as RFC 8628 says.
func (f *fleet) awaitApproval(ctx context.Context, code *api.EnrollResponse) error {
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
			return &apiError{ErrorResponse: api.ErrorResponse{Error: "expired_token"}}
		}
		err := f.getToken(ctx, url.Values{"grant_type": {api.GrantDevice}, "device_code": {code.DeviceCode}})
		switch {
		case err == nil:
			return nil
		case errorCode(err) == "authorization_pending":
		case errorCode(err) == "slow_down":
			interval += 5 * time.Second
		case passing(err):
			interval = min(2*interval, time.Minute)
		default:
			return err
		}
	}
}

// sleep waits, and reports whether it did so to the end.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
