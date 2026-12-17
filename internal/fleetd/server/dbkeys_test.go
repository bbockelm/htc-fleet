package server

import (
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/internal/fleetd/mint"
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
