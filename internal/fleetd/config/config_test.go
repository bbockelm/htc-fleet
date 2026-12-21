package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/release"
)

var key = func() string {
	k, err := release.GenerateKey()
	if err != nil {
		panic(err)
	}
	return release.FormatPublicKey(k.PublicKey())
}()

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
	return loadJSON(p)
}

func TestDefaults(t *testing.T) {
	c, err := load(t, good())
	if err != nil {
		t.Fatal(err)
	}
	if c.PublicURL != "https://fleet.example.org" || !filepath.IsAbs(c.DataDir) || !filepath.IsAbs(c.Git.TokenFile) ||
		c.OIDC.IdentityClaim != "sub" || c.OIDC.SessionLifetime.D() != 30*24*time.Hour || c.Git.Branch != "main" || c.PoolTokens.Enabled ||
		len(c.Keys()) != 1 || len(c.Proxies()) != 2 {
		t.Errorf("%+v", c)
	}
}

// A session lasts two days past its last use, and 30 days at most. A value
// in the file wins, up to the limit.
func TestSessionTimes(t *testing.T) {
	c, err := load(t, good())
	if err != nil {
		t.Fatal(err)
	}
	if c.OIDC.SessionIdle.D() != 48*time.Hour || c.OIDC.SessionLifetime.D() != 30*24*time.Hour {
		t.Errorf("idle %v, lifetime %v", c.OIDC.SessionIdle.D(), c.OIDC.SessionLifetime.D())
	}
	const day = 24 * time.Hour
	for _, tc := range []struct {
		idle, lifetime         string
		wantIdle, wantLifetime time.Duration // zero if refused
	}{
		{"1h", "8h", time.Hour, 8 * time.Hour},
		{"", "30d", 2 * day, 30 * day},
		{"", "720h", 2 * day, 30 * day},
		{"", "1m", 2 * day, time.Minute},
		{"90d", "", 90 * day, 30 * day}, // ends at the lifetime
		{"0s", "", 2 * day, 30 * day},   // zero is not set
		{"", "721h", 0, 0},
		{"", "31d", 0, 0},
		{"", "59s", 0, 0},
		{"-1h", "", 0, 0},
	} {
		m := good()
		o := m["oidc"].(map[string]any)
		if tc.idle != "" {
			o["session_idle"] = tc.idle
		}
		if tc.lifetime != "" {
			o["session_lifetime"] = tc.lifetime
		}
		c, err := load(t, m)
		switch {
		case tc.wantLifetime == 0 && err == nil:
			t.Errorf("%+v: accepted", tc)
		case tc.wantLifetime == 0 && tc.lifetime != "" && !strings.Contains(err.Error(), "re-read only when they sign in again"):
			t.Errorf("%+v: %v", tc, err)
		case tc.wantLifetime == 0:
		case err != nil:
			t.Errorf("%+v: %v", tc, err)
		case c.OIDC.SessionIdle.D() != tc.wantIdle || c.OIDC.SessionLifetime.D() != tc.wantLifetime:
			t.Errorf("%+v: idle %v, lifetime %v", tc, c.OIDC.SessionIdle.D(), c.OIDC.SessionLifetime.D())
		}
	}
}

func TestLimitsOfWhatIsKept(t *testing.T) {
	m := good()
	m["logs"] = map[string]any{"keep": "3d", "//": "a comment"}
	c, err := load(t, m)
	if err != nil {
		t.Fatal(err)
	}
	if c.Logs.Keep.D() != 72*time.Hour || c.Logs.PerMachineMB != 50 || c.Logs.TotalMB != 20_000 || c.Audit.ReadAddress != "" ||
		c.Audit.KeepRoutine.D() != 90*24*time.Hour || c.Audit.KeepPeople.D() != 400*24*time.Hour {
		t.Errorf("%+v %+v", c.Logs, c.Audit)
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
		"unknown field":       {set("pubic_url", "x"), "unknown field"},
		"unknown in git":      {set("git.poll_intervals", "1m"), "unknown field"},
		"unknown in audit":    {set("audit.journal_file", 1), "unknown field"},
		"plain http":          {set("public_url", "http://fleet.example.org"), "must be https"},
		"a path":              {set("public_url", "https://example.org/fleet"), "scheme and host only"},
		"open port":           {set("listen", ":8080"), "behind_tls_proxy"},
		"half a certificate":  {set("tls_cert_file", "x"), "go together"},
		"bad proxy":           {set("trusted_proxies", []string{"x"}), "trusted_proxies"},
		"email identity":      {set("oidc.identity_claim", "Email"), "must not be email"},
		"no staff":            {set("oidc.staff_groups", []string{}), "staff_groups"},
		"empty group":         {set("oidc.enroll_groups", []string{" "}), "no name"},
		"long session":        {set("oidc.session_lifetime", "31d"), "session_lifetime"},
		"plain http issuer":   {set("oidc.issuer", "http://idp.example.org"), "oidc.issuer"},
		"token in the URL":    {set("git.repository", "https://u:p@git.example.org/x"), "must not carry"},
		"relative path":       {set("git.repository", "fleet"), "absolute path"},
		"an option":           {set("git.repository", "--upload-pack=x"), "absolute path"},
		"a helper":            {set("git.repository", "ext::sh -c x"), "absolute path"},
		"ssh without a key":   {set("git.repository", "git@git.example.org:x"), "ssh_key_file"},
		"bad branch":          {set("git.branch", "-x"), "git.branch"},
		"bad key":             {set("release_keys", []string{"rsa:x"}), "starts with ml-dsa-87:"},
		"no key file":         {set("release_keys", []string{"x.pub"}), "x.pub"},
		"no key":              {set("release_keys", []string{}), "release_keys is required"},
		"number as time":      {set("oidc.session_idle", 5), "a duration is a string"},
		"bad days":            {set("logs.keep", "xd"), "not a number of days"},
		"a short time":        {set("audit.keep_routine", "5m"), "at least 1h"},
		"people for no time":  {set("audit.keep_people", "5m"), "at least 1h"},
		"negative size":       {set("logs.per_machine_mb", -1), "must be positive"},
		"less than for one":   {set("logs.total_mb", 10), "at least as much as one machine"},
		"bad read address":    {set("audit.read_address", "9700"), "audit.read_address"},
		"a setting for tests": {set("AllowPlainHTTP", true), "unknown field"},
		"the same, in JSON":   {set("allow_plain_http", true), "unknown field"},
		"pool key missing":    {set("pool_tokens", map[string]any{"enabled": true, "signing_key_file": "nope", "trust_domain": "x"}), "pool_tokens"},
		"KEK file missing":    {set("database.kek_file", "no-kek"), "database.kek_file"},
		"empty key file":      {set("database.signing_key_files", []string{""}), "an entry is empty"},
	} {
		m := good()
		tc.change(m)
		if _, err := load(t, m); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// Settings that were removed are accepted for a release, with a warning.
func TestRemovedSettings(t *testing.T) {
	c, err := load(t, good())
	if err != nil || len(c.Warnings()) != 0 {
		t.Fatalf("%v %v", err, c.Warnings())
	}
	for path, v := range map[string]any{
		"git.poll_interval": "5m", "enrollment.code_lifetime": "1h", "enrollment.per_minute": 5,
		"enrollment.max_per_source": 5, "enrollment.max_total": 5, "audit.journal_file_mb": 1, "audit.journal_files": 1,
	} {
		m := good()
		section, name, _ := strings.Cut(path, ".")
		if m[section] == nil {
			m[section] = map[string]any{}
		}
		m[section].(map[string]any)[name] = v
		c, err := load(t, m)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		if w := c.Warnings(); len(w) != 1 || !strings.HasPrefix(w[0], path+" is no longer a setting") {
			t.Errorf("%s: %q", path, w)
		}
	}
	// The other settings of a section are still read.
	m := good()
	m["enrollment"] = map[string]any{"code_lifetime": "1h", "approval_lifetime": "2h"}
	m["audit"] = map[string]any{"journal_files": 3, "keep_routine": "2h"}
	m["git"].(map[string]any)["poll_interval"] = "5m"
	c, err = load(t, m)
	if err != nil || c.Enrollment.ApprovalLifetime.D() != 2*time.Hour || c.Audit.KeepRoutine.D() != 2*time.Hour ||
		c.Git.Repository != "https://git.example.org/fleet.git" || !filepath.IsAbs(c.Git.TokenFile) || len(c.Warnings()) != 3 {
		t.Errorf("%v %+v %q", err, c, c.Warnings())
	}
	m = good()
	m["default_profile"] = "default"
	c, err = load(t, m)
	if err != nil || c.DefaultProfile != "default" || len(c.Warnings()) != 1 || !strings.Contains(c.Warnings()[0], "moved to FLEET_DEFAULT_PROFILE") {
		t.Errorf("%v %+v %q", err, c, c.Warnings())
	}
}

func TestKeyFromFile(t *testing.T) {
	m := good()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.pub"), []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m["release_keys"] = []string{"a.pub", key}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "c.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(filepath.Join(dir, "c.json"))
	if err != nil || len(c.Keys()) != 2 || !c.Keys()[0].Equal(c.Keys()[1]) {
		t.Fatalf("%v", err)
	}
}

// The sample that packages installed must be right but for the files that an
// administrator makes.
func TestSample(t *testing.T) {
	data, err := os.ReadFile("../../../packaging/htc-fleetd.json")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := filepath.Abs("../../../keys")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(file, bytes.ReplaceAll(data, []byte("/usr/share/htc-fleet/keys"), []byte(keys)), 0o600); err != nil { //nolint:gosec // in the test's own directory
		t.Fatal(err)
	}
	c, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Keys()) != 2 || c.DataDir != "/var/lib/htc-fleetd" {
		t.Errorf("%+v", c)
	}
}

// The service's address is written one way, the way endorsements are
// compared with it.
func TestOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://fleet.example.org":       "https://fleet.example.org",
		"https://Fleet.Example.org/":      "https://fleet.example.org",
		"https://fleet.example.org:443":   "https://fleet.example.org",
		"https://fleet.example.org.":      "https://fleet.example.org",
		"https://FLEET.example.org.:443/": "https://fleet.example.org",
		"https://fleet.example.org:8443":  "https://fleet.example.org:8443",
		"https://[2001:DB8::1]:443":       "https://[2001:db8::1]",
		"http://LocalHost.:80":            "http://localhost",
		"http://localhost:8080/":          "http://localhost:8080",
		"http://[::1]":                    "http://[::1]",
		"https://fleet.example.org/a":     "",
		"https://fleet.example.org/?":     "",
		"https://user@fleet.example.org":  "",
		"https://.":                       "",
		"ftp://fleet.example.org":         "",
		"%":                               "",
	} {
		got, err := Origin(in)
		if want == "" {
			if err == nil {
				t.Errorf("%s: %s", in, got)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", in, got, err, want)
		}
		if strings.HasPrefix(in, "https:") {
			if a, err := release.FleetAddress(in); err != nil || a != got {
				t.Errorf("%s: endorsements compare %q, %v", in, a, err)
			}
		}
	}
}
