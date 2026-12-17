package server

import (
	"bytes"
	"database/sql"
	"errors"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/mint"
	"github.com/bbockelm/htc-fleet/internal/fleetd/seal"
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
	atProvider := f.beginSignIn(c, "/fleet")
	f.stop()
	f.start()
	if u := f.finishSignIn(c, atProvider, "olive"); u.Path != "/fleet" {
		t.Fatalf("ended at %s", u)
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

// tryNew checks the fleet's configuration as changed, makes a server with it,
// and closes it. skipCheck skips the check of the configuration, as if a file
// changed after it.
func (f *fleet) tryNew(change func(*config.Config), skipCheck bool) error {
	f.t.Helper()
	cfg := *f.cfg
	cfg.PublicURL, cfg.OIDC.Issuer = f.url, "http://"+idpAddr
	if err := cfg.Finish(); err != nil {
		f.t.Fatal(err)
	}
	change(&cfg)
	if err := cfg.Finish(); err != nil && !skipCheck {
		return err
	}
	srv, err := New(f.t.Context(), &cfg, f.opts)
	if err == nil {
		err = srv.Close()
	}
	return err
}

// A signing key that is named and cannot be read keeps the service from
// starting, and is named; also with a database that needs no key. The pool
// key alone may be missing, while pool tokens are off.
func TestSigningKeysMustBeRead(t *testing.T) {
	f := newFleet(t, withPoolTokens)
	f.stop()
	gone := filepath.Join(t.TempDir(), "gone-key")
	open := filepath.Join(t.TempDir(), "open-key")
	if err := mint.CreateKey(open); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o644); err != nil { //nolint:gosec // too open, to be refused
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		change func(*config.Config)
		want   string // "" to start
	}{
		"missing in signing_key_files": {func(c *config.Config) { c.Database.SigningKeyFiles = []string{gone} }, gone},
		"open in signing_key_files":    {func(c *config.Config) { c.Database.SigningKeyFiles = []string{open} }, open},
		"pool key open, tokens off": {func(c *config.Config) {
			c.PoolTokens = config.PoolTokens{SigningKeyFile: open}
		}, open},
		"pool key missing, tokens off": {func(c *config.Config) { c.PoolTokens = config.PoolTokens{SigningKeyFile: gone} }, ""},
	} {
		fresh := func(c *config.Config) {
			tc.change(c)
			c.DataDir = t.TempDir()
		}
		// Both when the configuration is checked, and when the service
		// starts.
		for _, skip := range []bool{false, true} {
			err := f.tryNew(fresh, skip)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("%s (skip check %v): %v", name, skip, err)
			}
		}
	}
	// With the database that the pool key opens, a missing pool key is
	// refused for that reason.
	if err := f.tryNew(func(c *config.Config) { c.PoolTokens = config.PoolTokens{SigningKeyFile: gone} }, false); err == nil ||
		!strings.Contains(err.Error(), "refusing to start") {
		t.Errorf("%v", err)
	}
}

// Two wrappings that hold different KEKs keep the service from starting.
func TestTwoKEKsRefused(t *testing.T) {
	f := newFleet(t, withPoolTokens)
	f.stop()
	material, err := mint.ReadKey(f.cfg.PoolTokens.SigningKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	w, err := seal.WrapKEK(seal.NewKEK(), seal.SigningKey{ID: "fleet-key", Material: material})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(f.cfg.DataDir, store.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO db_kek_wraps (key_id, salt, nonce, wrapped, created_at) VALUES (?,?,?,?,0)`,
		w.KeyID, w.Salt, w.Nonce, w.Wrapped); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.tryNew(func(*config.Config) {}, false); err == nil || !strings.Contains(err.Error(), "two different KEKs") {
		t.Errorf("%v", err)
	}
}

// A return address read back from the database is checked again.
func TestUnsafeNextReadBack(t *testing.T) {
	f := newFleet(t, withPoolTokens)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: f.web, Jar: jar}
	atProvider := f.beginSignIn(c, "/fleet")
	base, _ := url.Parse(f.url)
	var state string
	for _, k := range jar.Cookies(base) {
		if k.Name == loginCookie {
			state = k.Value
		}
	}
	in, err := f.srv.store.TakeLogin(t.Context(), state, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	in.Next = "//evil.example.org/x"
	if err := f.srv.store.SaveLogin(t.Context(), state, *in, time.Hour, 10); err != nil {
		t.Fatal(err)
	}
	if u := f.finishSignIn(c, atProvider, "olive"); u.Host != base.Host || u.Path != "/" {
		t.Errorf("ended at %s", u)
	}
}

// beginSignIn starts a sign-in, and returns the identity provider's page.
func (f *fleet) beginSignIn(c *http.Client, next string) *url.URL {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodGet, f.url+"/login?return_to="+url.QueryEscape(next), nil)
	if err != nil {
		f.t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.Request.URL
}

// finishSignIn signs in at the identity provider's page, and returns the
// last address.
func (f *fleet) finishSignIn(c *http.Client, atProvider *url.URL, user string) *url.URL {
	f.t.Helper()
	form := atProvider.Query()
	form.Del("response_type")
	form.Del("code_challenge_method")
	form.Set("user", user)
	u := *atProvider
	u.RawQuery = ""
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodPost, u.String(), strings.NewReader(form.Encode()))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.Request.URL
}
