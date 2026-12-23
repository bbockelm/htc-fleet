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

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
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
	case e.ErrorResponse.Error == errUnauthorized:
		return "nobody has authorized this machine. To ask for that: sudo htc-zygote enroll"
	case e.ErrorResponse.Error == errInvalidClient:
		return "the service does not know this machine"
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

// notTaken reports whether the service itself answered that it has no such
// thing. Its answers name an error; the 404 of a proxy in front of it, while
// it restarts, does not.
func notTaken(err error) bool {
	var e *apiError
	return errors.As(err, &e) && e.status == http.StatusNotFound && e.ErrorResponse.Error != ""
}

// fleet is the service as seen from this host.
type fleet struct {
	base string
	http *http.Client
	key  *mldsa.PrivateKey
	// secrets learns every credential that the service hands out.
	secrets *secrets
	// accepted reports whether the service has had this host before.
	accepted func() bool
	turn     chan struct{} // held while signing in

	mu      sync.Mutex
	token   string // in memory only
	expires time.Time
	hostID  string
	skew    time.Duration // the service's clock less ours
	meta    *metadata     // nil if not known
	// awaiting is set if the token is of a host that waits for staff.
	awaiting bool

	registering  backoff
	registerNext time.Time // not again before this
}

func newFleet(base string, transport http.RoundTripper, key *mldsa.PrivateKey, hidden *secrets, accepted func() bool) *fleet {
	return &fleet{base: base, key: key, secrets: hidden, accepted: accepted, turn: make(chan struct{}, 1), registering: backoff{max: time.Hour}, http: &http.Client{
		Transport: transport,
		// A redirect would carry credentials somewhere else.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (f *fleet) thumbprint() string {
	return api.KeyThumbprint(f.key.PublicKey())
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
		e.Description = printable(e.Description)
		return resp.StatusCode, e
	case resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotModified:
		return 0, fmt.Errorf("%s answered with a redirect", f.base)
	case (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated) && out != nil:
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
		if waits, _ := f.waitsForStaff(); waits && path != api.StatePath && !strings.HasPrefix(path, api.StatePath+"?") {
			// The service would refuse it.
			return http.StatusForbidden, &apiError{status: http.StatusForbidden, ErrorResponse: api.ErrorResponse{
				Error: api.ErrHostAwaiting, Description: "staff have yet to approve this machine"}}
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

// state waits for where this host stands to be other than have. It returns
// nil if nothing changed.
func (f *fleet) state(ctx context.Context, have string) (*api.HostState, error) {
	ctx, cancel := context.WithTimeout(ctx, (api.MaxWaitSeconds+30)*time.Second)
	defer cancel()
	q := url.Values{"state": {have}, "wait": {strconv.Itoa(api.MaxWaitSeconds)}}
	var st api.HostState
	status, err := f.call(ctx, http.MethodGet, api.StatePath+"?"+q.Encode(), nil, &st)
	if err != nil || status == http.StatusNotModified {
		return nil, err
	}
	if status != http.StatusOK || st.State == "" {
		return nil, fmt.Errorf("%s answered with status %d and no state", f.base, status)
	}
	st.Owner = printable(st.Owner)
	return &st, nil
}

// approved notes that staff have approved this host, which its token does
// not say.
func (f *fleet) approved() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.awaiting = false
}

// waitsForStaff reports whether the token is of a host that waits for staff,
// and returns the host.
func (f *fleet) waitsForStaff() (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.awaiting && f.token != "", f.hostID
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
	_, err := f.call(ctx, http.MethodPost, api.PoolTokenPath, nil, &t)
	if notTaken(err) && !isRevoked(err) {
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
