package server

import (
	"bytes"
	"errors"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/mint"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

// A sign-in that began before a restart finishes after it, and the session
// goes on after another. Both are encrypted under the pool signing key.
func TestSignInAcrossRestarts(t *testing.T) {
	f := newFleet(t, withPoolTokens)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: f.web, Jar: jar}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.url+"/login?return_to=/fleet", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	atProvider := resp.Request.URL

	f.stop()
	f.start()
	form := atProvider.Query()
	form.Del("response_type")
	form.Del("code_challenge_method")
	form.Set("user", "olive")
	u := *atProvider
	u.RawQuery = ""
	if req, err = http.NewRequestWithContext(t.Context(), http.MethodPost, u.String(), strings.NewReader(form.Encode())); err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if resp, err = c.Do(req); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.Request.URL.Path != "/fleet" {
		t.Fatalf("ended at %s", resp.Request.URL)
	}
	base, _ := url.Parse(f.url)
	b := &browser{f: f}
	for _, k := range jar.Cookies(base) {
		if k.Name == sessionCookie {
			b.cookie = k.Value
		}
	}

	f.stop()
	f.start()
	var s webSessionInfo
	b.get("/session", &s)
	if !s.SignedIn || s.Name != "Olive" {
		t.Errorf("after a restart: %+v", s)
	}
}

// Without a key that opens the database's key the service does not start;
// with database.signing_key_files it can move to another pool key.
func TestDatabaseKeyRotation(t *testing.T) {
	f := newFleet(t, withPoolTokens)
	b := f.signIn("Olive", "members")
	oldKey := f.cfg.PoolTokens.SigningKeyFile
	f.stop()

	newKey := filepath.Join(t.TempDir(), "fleet-key-2")
	if err := mint.CreateKey(newKey); err != nil {
		t.Fatal(err)
	}
	f.cfg.PoolTokens.SigningKeyFile = newKey
	cfg := *f.cfg
	cfg.PublicURL, cfg.OIDC.Issuer = f.url, "http://"+idpAddr
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	if _, err := New(t.Context(), &cfg, f.opts); err == nil || !strings.Contains(err.Error(), "refusing to start") {
		t.Fatalf("started without the old key: %v", err)
	}

	f.cfg.Database.SigningKeyFiles = []string{oldKey}
	f.start()
	var s webSessionInfo
	b.get("/session", &s)
	if !s.SignedIn {
		t.Errorf("with both keys: %+v", s)
	}
	f.stop()

	if err := os.Remove(oldKey); err != nil {
		t.Fatal(err)
	}
	f.cfg.Database.SigningKeyFiles = nil
	f.start()
	b.get("/session", &s)
	if !s.SignedIn {
		t.Errorf("with the new key: %+v", s)
	}
}

// writeOAuthKey leaves an OAuth key file as an earlier version did.
func writeOAuthKey(key []byte) func(*fleet) {
	return func(f *fleet) {
		if err := os.WriteFile(filepath.Join(f.cfg.DataDir, oauthKeyFile), key, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
}

// With a signing key the OAuth key of an earlier version moves into the
// database, encrypted, and its file goes.
func TestOAuthKeyMovesIntoTheDatabase(t *testing.T) {
	key := bytes.Repeat([]byte{0x5a}, oauthKeySize)
	f := newFleet(t, withPoolTokens, writeOAuthKey(key))
	file := filepath.Join(f.cfg.DataDir, oauthKeyFile)
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the file is still there: %v", err)
	}
	got, err := f.srv.store.Secret(t.Context(), oauthKeyName, oauthKeySize, func() ([]byte, error) { return nil, errors.New("asked") })
	if err != nil || !bytes.Equal(got, key) {
		t.Errorf("%v", err)
	}
	// Hosts go on after a restart.
	h := f.joined(f.owner(), "one")
	f.stop()
	f.start()
	if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the file came back: %v", err)
	}
	f.desired(h)
}

// Without any key the OAuth key stays in its file.
func TestOAuthKeyInAFileWithoutKeys(t *testing.T) {
	f := newFleet(t)
	file := filepath.Join(f.cfg.DataDir, oauthKeyFile)
	before, err := os.ReadFile(file) //nolint:gosec // in the test's directory
	if err != nil || len(before) != oauthKeySize {
		t.Fatalf("%d %v", len(before), err)
	}
	f.stop()
	f.start()
	after, err := os.ReadFile(file) //nolint:gosec // in the test's directory
	if err != nil || !bytes.Equal(before, after) {
		t.Errorf("the key changed: %v", err)
	}
	if _, err := f.srv.store.Secret(t.Context(), oauthKeyName, oauthKeySize, nil); !errors.Is(err, store.ErrNoKey) {
		t.Error(err)
	}
}

// A signing key that cannot be read is named when the service does not start.
func TestUnreadableSigningKeyNamed(t *testing.T) {
	f := newFleet(t, withPoolTokens)
	f.stop()
	gone := filepath.Join(t.TempDir(), "gone-key")
	cfg := *f.cfg
	cfg.PoolTokens = config.PoolTokens{}
	cfg.Database.SigningKeyFiles = []string{gone}
	cfg.PublicURL, cfg.OIDC.Issuer = f.url, "http://"+idpAddr
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	_, err := New(t.Context(), &cfg, f.opts)
	if err == nil || !strings.Contains(err.Error(), gone) {
		t.Errorf("%v", err)
	}
}
