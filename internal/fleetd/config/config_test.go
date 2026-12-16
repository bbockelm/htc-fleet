package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const key = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="

func good() map[string]any {
	return map[string]any{
		"public_url": "https://Fleet.example.org:443/", "data_dir": "data",
		"oidc":         map[string]any{"issuer": "https://idp.example.org", "client_id": "x", "staff_groups": []string{"s"}},
		"git":          map[string]any{"repository": "https://git.example.org/fleet.git", "token_file": "token"},
		"release_keys": []string{key},
	}
}

func load(t *testing.T, v any) (*Config, error) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestDefaults(t *testing.T) {
	c, err := load(t, good())
	if err != nil {
		t.Fatal(err)
	}
	if c.PublicURL != "https://fleet.example.org" || !filepath.IsAbs(c.DataDir) || !filepath.IsAbs(c.Git.TokenFile) ||
		c.OIDC.IdentityClaim != "sub" || c.OIDC.SessionLifetime.D() != 8*time.Hour || c.Git.Branch != "main" || c.PoolTokens.Enabled ||
		len(c.Keys()) != 1 || len(c.Proxies()) != 2 {
		t.Errorf("%+v", c)
	}
}

func TestRefuses(t *testing.T) {
	set := func(path string, v any) func(map[string]any) {
		return func(m map[string]any) {
			parts := strings.Split(path, ".")
			for _, p := range parts[:len(parts)-1] {
				if m[p] == nil {
					m[p] = map[string]any{}
				}
				m = m[p].(map[string]any)
			}
			m[parts[len(parts)-1]] = v
		}
	}
	for name, tc := range map[string]struct {
		change func(map[string]any)
		want   string
	}{
		"unknown field":      {set("pubic_url", "x"), "unknown field"},
		"plain http":         {set("public_url", "http://fleet.example.org"), "must be https"},
		"a path":             {set("public_url", "https://example.org/fleet"), "scheme and host only"},
		"open port":          {set("listen", ":8080"), "behind_tls_proxy"},
		"half a certificate": {set("tls_cert_file", "x"), "go together"},
		"bad proxy":          {set("trusted_proxies", []string{"x"}), "trusted_proxies"},
		"email identity":     {set("oidc.identity_claim", "Email"), "must not be email"},
		"no staff":           {set("oidc.staff_groups", []string{}), "staff_groups"},
		"empty group":        {set("oidc.enroll_groups", []string{" "}), "no name"},
		"long session":       {set("oidc.session_lifetime", "48h"), "session_lifetime"},
		"plain http issuer":  {set("oidc.issuer", "http://idp.example.org"), "oidc.issuer"},
		"token in the URL":   {set("git.repository", "https://u:p@git.example.org/x"), "must not carry"},
		"relative path":      {set("git.repository", "fleet"), "absolute path"},
		"an option":          {set("git.repository", "--upload-pack=x"), "absolute path"},
		"a helper":           {set("git.repository", "ext::sh -c x"), "absolute path"},
		"ssh without a key":  {set("git.repository", "git@git.example.org:x"), "ssh_key_file"},
		"bad branch":         {set("git.branch", "-x"), "git.branch"},
		"bad key":            {set("release_keys", []string{"x"}), "htc-release keygen"},
		"no key":             {set("release_keys", []string{}), "release_keys is required"},
		"number as time":     {set("git.poll_interval", 5), "a duration is a string"},
		"pool key missing":   {set("pool_tokens", map[string]any{"enabled": true, "signing_key_file": "nope", "trust_domain": "x"}), "pool_tokens"},
	} {
		m := good()
		tc.change(m)
		if _, err := load(t, m); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}
