package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/mint"
	condorconfig "github.com/htcondor/golang-htcondor/config"
)

// minimal is a configuration with only what is required.
func minimal() string {
	return `FLEETD_URL = https://Fleet.example.org:443/
SPOOL = data
FLEETD_OAUTH2_ISSUER = https://idp.example.org
FLEETD_OAUTH2_CLIENT_ID = x
FLEETD_STAFF_GROUPS = s
FLEETD_REPOSITORY = https://git.example.org/fleet.git
FLEETD_REPOSITORY_TOKEN_FILE = token
FLEET_RELEASE_KEYS = ` + key + "\n"
}

func loadConf(t *testing.T, text string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "htc-fleetd.conf")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil { //nolint:gosec // in the test's own directory
		t.Fatal(err)
	}
	return Load(p)
}

// sameForms is c without what only one of the forms has.
func sameForms(c *Config) Config {
	v := *c
	v.condor, v.warnings, v.Audit.CondorConfig, v.DefaultProfile = nil, nil, "", ""
	for _, p := range []*Comment{&v.Comment, &v.OIDC.Comment, &v.Git.Comment, &v.PoolTokens.Comment, &v.Database.Comment,
		&v.Enrollment.Comment, &v.Audit.Comment, &v.Logs.Comment} {
		*p = Comment{}
	}
	return v
}

// differ lists the fields in which a and b differ.
func differ(a, b Config) string {
	var out []string
	x, y := reflect.ValueOf(a), reflect.ValueOf(b)
	for i := range x.NumField() {
		if f := x.Type().Field(i); f.IsExported() && !reflect.DeepEqual(x.Field(i).Interface(), y.Field(i).Interface()) {
			out = append(out, fmt.Sprintf("%s: %+v, now %+v", f.Name, x.Field(i).Interface(), y.Field(i).Interface()))
		}
	}
	if len(out) == 0 {
		out = append(out, "in unexported fields")
	}
	return strings.Join(out, "\n")
}

// Without settings, each knob has its default, and the defaults are those of
// the JSON form.
func TestKnobDefaults(t *testing.T) {
	c, err := loadConf(t, minimal())
	if err != nil {
		t.Fatal(err)
	}
	const day = 24 * time.Hour
	for name, ok := range map[string]bool{
		"FLEETD_URL":                     c.PublicURL == "https://fleet.example.org",
		"FLEETD_LISTEN_ADDR":             c.Listen == "127.0.0.1:8080",
		"AUTH_SSL_SERVER_CERTFILE":       c.TLSCertFile == "" && c.TLSKeyFile == "",
		"FLEETD_BEHIND_TLS_PROXY":        !c.BehindTLSProxy,
		"FLEETD_TRUSTED_PROXIES":         slices.Equal(c.TrustedProxies, []string{"127.0.0.1", "::1"}),
		"SPOOL":                          filepath.IsAbs(c.DataDir) && filepath.Base(c.DataDir) == "data",
		"FLEETD_OAUTH2_SCOPES":           slices.Equal(c.OIDC.Scopes, []string{"openid", "profile", "email"}),
		"FLEETD_OAUTH2_IDENTITY_CLAIM":   c.OIDC.IdentityClaim == "sub",
		"FLEETD_OAUTH2_GROUPS_CLAIM":     c.OIDC.GroupsClaim == "groups",
		"FLEETD_ENROLL_GROUPS":           c.OIDC.EnrollGroups == nil,
		"FLEETD_SESSION_IDLE":            c.OIDC.SessionIdle.D() == 48*time.Hour,
		"FLEETD_SESSION_LIFETIME":        c.OIDC.SessionLifetime.D() == 30*day,
		"FLEETD_REPOSITORY_BRANCH":       c.Git.Branch == "main",
		"FLEETD_REPOSITORY_TOKEN_USER":   c.Git.TokenUser == "x-access-token",
		"FLEETD_POOL_TOKENS":             !c.PoolTokens.Enabled && c.PoolTokens.SigningKeyFile == "" && c.PoolTokens.TrustDomain == "",
		"FLEETD_POOL_TOKEN_AUTHZ":        slices.Equal(c.PoolTokens.Scopes, []string{"ADVERTISE_STARTD"}),
		"SEC_ISSUED_TOKEN_EXPIRATION":    c.PoolTokens.Lifetime.D() == day,
		"FLEETD_DATABASE_SIGNING_KEYS":   c.Database.SigningKeyFiles == nil && c.Database.KEKFile == "",
		"FLEETD_APPROVAL_LIFETIME":       c.Enrollment.ApprovalLifetime.D() == 14*day,
		"FLEETD_AUDIT_KEEP_ROUTINE":      c.Audit.KeepRoutine.D() == 90*day,
		"FLEETD_AUDIT_KEEP_PEOPLE":       c.Audit.KeepPeople.D() == 400*day,
		"FLEETD_AUDIT_KEEP_MACHINES":     c.Audit.KeepMachines.D() == 400*day,
		"FLEETD_AUDIT_MACHINE_MB":        c.Audit.PerMachineMB == 20,
		"FLEETD_AUDIT_TOTAL_MB":          c.Audit.MachinesMB == 10_000,
		"FLEETD_COMMAND_LISTEN_ADDR":     c.Audit.ReadAddress == "",
		"FLEETD_MACHINE_LOGS_KEEP":       c.Logs.Keep.D() == 14*day,
		"FLEETD_MACHINE_LOGS_MACHINE_MB": c.Logs.PerMachineMB == 50,
		"FLEETD_MACHINE_LOGS_TOTAL_MB":   c.Logs.TotalMB == 20_000,
		"FLEETD_ZYGOTE_DIR":              c.ZygoteDir == "",
		"warnings":                       len(c.Warnings()) == 0,
	} {
		if !ok {
			t.Errorf("%s: %+v", name, c)
		}
	}
	j, err := load(t, good())
	if err != nil {
		t.Fatal(err)
	}
	// The relative names differ only by the directory.
	j.DataDir, j.Git.TokenFile = c.DataDir, c.Git.TokenFile
	if a, b := sameForms(j), sameForms(c); !reflect.DeepEqual(a, b) {
		t.Errorf("the forms' defaults differ:\n%s", differ(a, b))
	}
}

// Each knob is read, with HTCondor's syntax for times and lists.
func TestKnobs(t *testing.T) {
	dir := t.TempDir()
	poolKey := filepath.Join(dir, "pool", "fleet-key")
	if err := os.Mkdir(filepath.Dir(poolKey), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := mint.CreateKey(poolKey); err != nil {
		t.Fatal(err)
	}
	const day = 24 * time.Hour
	for _, tc := range []struct {
		set  string
		want func(c *Config) bool
	}{
		{"FLEETD_LISTEN_ADDR = 127.0.0.2:9000", func(c *Config) bool { return c.Listen == "127.0.0.2:9000" }},
		{"FLEETD.FLEETD_LISTEN_ADDR = 127.0.0.3:9000", func(c *Config) bool { return c.Listen == "127.0.0.3:9000" }},
		{"AUTH_SSL_SERVER_CERTFILE = c.pem\nAUTH_SSL_SERVER_KEYFILE = /k.pem", func(c *Config) bool {
			return filepath.IsAbs(c.TLSCertFile) && filepath.Base(c.TLSCertFile) == "c.pem" && c.TLSKeyFile == "/k.pem"
		}},
		{"FLEETD_BEHIND_TLS_PROXY = true\nFLEETD_LISTEN_ADDR = :8080", func(c *Config) bool { return c.BehindTLSProxy }},
		{"FLEETD_TRUSTED_PROXIES = 10.0.0.0/8 192.0.2.1,::1", func(c *Config) bool {
			return slices.Equal(c.TrustedProxies, []string{"10.0.0.0/8", "192.0.2.1", "::1"}) && len(c.Proxies()) == 3
		}},
		{"FLEETD_TRUSTED_PROXIES = []", func(c *Config) bool { return c.TrustedProxies != nil && len(c.Proxies()) == 0 }},
		{"FLEETD.SPOOL = /var/lib/x", func(c *Config) bool { return c.DataDir == "/var/lib/x" }},
		{"FLEETD_ZYGOTE_DIR = /z", func(c *Config) bool { return c.ZygoteDir == "/z" }},
		{"FLEETD_OAUTH2_CLIENT_SECRET_FILE = secret", func(c *Config) bool { return filepath.IsAbs(c.OIDC.ClientSecretFile) }},
		{"FLEETD_OAUTH2_SCOPES = openid email\n", func(c *Config) bool { return slices.Equal(c.OIDC.Scopes, []string{"openid", "email"}) }},
		{"FLEETD_OAUTH2_IDENTITY_CLAIM = eppn\nFLEETD_OAUTH2_GROUPS_CLAIM = isMemberOf", func(c *Config) bool {
			return c.OIDC.IdentityClaim == "eppn" && c.OIDC.GroupsClaim == "isMemberOf"
		}},
		{"FLEETD_STAFF_GROUPS = smith lab, jones lab\nFLEETD_ENROLL_GROUPS = [\"a, b\", \"c\"]", func(c *Config) bool {
			return slices.Equal(c.OIDC.StaffGroups, []string{"smith lab", "jones lab"}) && slices.Equal(c.OIDC.EnrollGroups, []string{"a, b", "c"})
		}},
		{"FLEETD_SESSION_IDLE = 8 * $(HOUR)\nFLEETD_SESSION_LIFETIME = 20 * 24 * $(HOUR)", func(c *Config) bool {
			return c.OIDC.SessionIdle.D() == 8*time.Hour && c.OIDC.SessionLifetime.D() == 20*day
		}},
		{"FLEETD_SESSION_LIFETIME = 30 * 24 * $(HOUR)", func(c *Config) bool { return c.OIDC.SessionLifetime.D() == 30*day }},
		{"FLEETD_SESSION_IDLE = 90", func(c *Config) bool { return c.OIDC.SessionIdle.D() == 90*time.Second }},
		{"FLEETD_SESSION_IDLE = 0", func(c *Config) bool { return c.OIDC.SessionIdle.D() == 48*time.Hour }},
		{"FLEETD_REPOSITORY = git@git.example.org:fleet\nFLEETD_REPOSITORY_TOKEN_FILE =\nFLEETD_REPOSITORY_SSH_KEY_FILE = k\nFLEETD_REPOSITORY_SSH_KNOWN_HOSTS_FILE = /kh",
			func(c *Config) bool {
				return c.Git.SSH() && filepath.IsAbs(c.Git.SSHKeyFile) && c.Git.SSHKnownHostsFile == "/kh"
			}},
		{"FLEETD_REPOSITORY_BRANCH = production\nFLEETD_REPOSITORY_TOKEN_USER = me", func(c *Config) bool {
			return c.Git.Branch == "production" && c.Git.TokenUser == "me"
		}},
		{"FLEETD_WEBHOOK_SECRET_FILE = /w", func(c *Config) bool { return c.Git.WebhookSecretFile == "/w" }},
		{"FLEET_RELEASE_KEYS = " + key + ", " + key, func(c *Config) bool { return len(c.Keys()) == 2 }},
		{"FLEETD_POOL_TOKENS = True\nSEC_PASSWORD_DIRECTORY = " + filepath.Dir(poolKey) + "\nSEC_TOKEN_ISSUER_KEY = fleet-key\n" +
			"TRUST_DOMAIN = pool.example.org\nFLEETD_POOL_TOKEN_AUTHZ = ADVERTISE_STARTD, READ\nSEC_ISSUED_TOKEN_EXPIRATION = 2 * $(HOUR)",
			func(c *Config) bool {
				p := c.PoolTokens
				return p.Enabled && p.SigningKeyFile == poolKey && p.TrustDomain == "pool.example.org" && p.Identity == "{host}@pool.example.org" &&
					slices.Equal(p.Scopes, []string{"ADVERTISE_STARTD", "READ"}) && p.Lifetime.D() == 2*time.Hour
			}},
		{"CONDOR_HOST = cm.example.org\nTRUST_DOMAIN = $(CONDOR_HOST)\nFLEETD_POOL_TOKENS = True\nSEC_PASSWORD_DIRECTORY = " + filepath.Dir(poolKey) +
			"\nSEC_TOKEN_ISSUER_KEY = fleet-key\nFLEETD_POOL_TOKEN_IDENTITY = fleet-{host}@$(TRUST_DOMAIN)",
			func(c *Config) bool { return c.PoolTokens.Identity == "fleet-{host}@cm.example.org" }},
		// With pool tokens off, the key still keeps the database's key.
		{"SEC_PASSWORD_DIRECTORY = " + filepath.Dir(poolKey) + "\nSEC_TOKEN_ISSUER_KEY = fleet-key", func(c *Config) bool {
			return !c.PoolTokens.Enabled && c.PoolTokens.SigningKeyFile == poolKey
		}},
		{"SEC_PASSWORD_DIRECTORY = " + filepath.Dir(poolKey) + "\nFLEETD_DATABASE_SIGNING_KEYS = fleet-key, " + poolKey, func(c *Config) bool {
			return slices.Equal(c.Database.SigningKeyFiles, []string{poolKey, poolKey}) && c.PoolTokens.SigningKeyFile == ""
		}},
		{"FLEETD_APPROVAL_LIFETIME = 3 * 24 * $(HOUR)", func(c *Config) bool { return c.Enrollment.ApprovalLifetime.D() == 3*day }},
		{"FLEETD_AUDIT_KEEP_ROUTINE = 2 * $(HOUR)\nFLEETD_AUDIT_KEEP_PEOPLE = 3 * $(HOUR)\nFLEETD_AUDIT_KEEP_MACHINES = 90 * $(MINUTE)",
			func(c *Config) bool {
				a := c.Audit
				return a.KeepRoutine.D() == 2*time.Hour && a.KeepPeople.D() == 3*time.Hour && a.KeepMachines.D() == 90*time.Minute
			}},
		{"FLEETD_AUDIT_MACHINE_MB = 2 * 10\nFLEETD_AUDIT_TOTAL_MB = 2500\nFLEETD_COMMAND_LISTEN_ADDR = :9618", func(c *Config) bool {
			return c.Audit.PerMachineMB == 20 && c.Audit.MachinesMB == 2500 && c.Audit.ReadAddress == ":9618"
		}},
		{"FLEETD_MACHINE_LOGS_KEEP = 3 * 24 * $(HOUR)\nFLEETD_MACHINE_LOGS_MACHINE_MB = 10\nFLEETD_MACHINE_LOGS_TOTAL_MB = 100", func(c *Config) bool {
			return c.Logs.Keep.D() == 3*day && c.Logs.PerMachineMB == 10 && c.Logs.TotalMB == 100
		}},
	} {
		c, err := loadConf(t, minimal()+tc.set+"\n")
		if err != nil {
			t.Errorf("%s: %v", tc.set, err)
			continue
		}
		if !tc.want(c) {
			t.Errorf("%s: %+v", tc.set, c)
		}
	}
}

func TestKnobsRefused(t *testing.T) {
	for set, want := range map[string]string{
		"FLEETD_URL = http://fleet.example.org":                 "FLEETD_URL must be https",
		"SPOOL =":                                               "SPOOL is required",
		"FLEETD_LISTEN_ADDR = :8080":                            "FLEETD_LISTEN_ADDR: give AUTH_SSL_SERVER_CERTFILE",
		"AUTH_SSL_SERVER_CERTFILE = c":                          "AUTH_SSL_SERVER_CERTFILE and AUTH_SSL_SERVER_KEYFILE go together",
		"FLEETD_BEHIND_TLS_PROXY = maybe":                       "FLEETD_BEHIND_TLS_PROXY = maybe",
		"FLEETD_TRUSTED_PROXIES = x":                            `FLEETD_TRUSTED_PROXIES: "x"`,
		"FLEETD_SESSION_IDLE = 8h":                              "FLEETD_SESSION_IDLE = 8h",
		"FLEETD_SESSION_LIFETIME = 31 * 24 * $(HOUR)":           "FLEETD_SESSION_LIFETIME must be between a minute and 30d",
		"FLEETD_SESSION_IDLE = -1":                              "FLEETD_SESSION_IDLE must be positive",
		"FLEETD_STAFF_GROUPS = ,":                               "FLEETD_STAFF_GROUPS is required",
		"FLEETD_OAUTH2_IDENTITY_CLAIM = email":                  "FLEETD_OAUTH2_IDENTITY_CLAIM must not be email",
		"FLEETD_REPOSITORY = git@git.example.org:x":             "needs FLEETD_REPOSITORY_SSH_KEY_FILE and FLEETD_REPOSITORY_SSH_KNOWN_HOSTS_FILE",
		"FLEETD_REPOSITORY_BRANCH = -x":                         `FLEETD_REPOSITORY_BRANCH "-x"`,
		"FLEET_RELEASE_KEYS = x.pub":                            "FLEET_RELEASE_KEYS: want the file",
		"FLEETD_POOL_TOKENS = True":                             "the pool's own signing key must not be used",
		"FLEETD_POOL_TOKENS = True\nSEC_TOKEN_ISSUER_KEY = a/b": "SEC_TOKEN_ISSUER_KEY must name a file in SEC_PASSWORD_DIRECTORY",
		"FLEETD_DATABASE_KEK_FILE = /none":                      "FLEETD_DATABASE_KEK_FILE",
		"FLEETD_AUDIT_MACHINE_MB = many":                        "FLEETD_AUDIT_MACHINE_MB = many",
		"FLEETD_AUDIT_MACHINE_MB = -1":                          "FLEETD_AUDIT_MACHINE_MB and FLEETD_MACHINE_LOGS_MACHINE_MB must be positive",
		"FLEETD_MACHINE_LOGS_TOTAL_MB = 1":                      "FLEETD_MACHINE_LOGS_TOTAL_MB must be at least",
		"FLEETD_MACHINE_LOGS_KEEP = 5 * $(MINUTE)":              "FLEETD_MACHINE_LOGS_KEEP must be at least",
		"FLEETD_APPROVAL_LIFETIME = -5":                         "FLEETD_APPROVAL_LIFETIME must be positive",
		"FLEETD_COMMAND_LISTEN_ADDR = 9618":                     "FLEETD_COMMAND_LISTEN_ADDR",
		"FLEETD_AUDIT_TOTAL_MB = 3000000000":                    "FLEETD_AUDIT_TOTAL_MB is too large",
		"include : /nonexistent/x.conf":                         "x.conf",
	} {
		_, err := loadConf(t, minimal()+set+"\n")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", set, err, want)
		}
	}
}

// The JSON form loads with a warning that it goes.
func TestJSONWarns(t *testing.T) {
	c, err := Load(writeJSON(t, t.TempDir(), good()))
	if err != nil {
		t.Fatal(err)
	}
	if w := c.Warnings(); len(w) != 1 || !strings.Contains(w[0], "htc-fleetd convert-config") {
		t.Errorf("%q", w)
	}
}

// A name that looks like htc-fleetd's but is not one is a warning.
func TestUnknownKnob(t *testing.T) {
	c, err := loadConf(t, minimal()+"FLEETD_OAUTH2_ISUSER = x\nFLEET_DEFAULT_PROFILE = demo\nSCHEDD_NAME = x\n")
	if err != nil {
		t.Fatal(err)
	}
	if w := c.Warnings(); len(w) != 2 || !strings.HasPrefix(w[0], "FLEETD_OAUTH2_ISUSER is not a setting") ||
		!strings.HasPrefix(w[1], "FLEET_DEFAULT_PROFILE is not a setting") {
		t.Errorf("%q", w)
	}
}

// The configuration goes on in LOCAL_CONFIG_DIR, whose later files win.
func TestLocalConfigDir(t *testing.T) {
	dir := t.TempDir()
	d := filepath.Join(dir, "config.d")
	if err := os.Mkdir(d, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"10-a.conf": "FLEETD_LISTEN_ADDR = 127.0.0.1:1\n", "20-b.conf": "FLEETD_LISTEN_ADDR = 127.0.0.1:2\n"} {
		if err := os.WriteFile(filepath.Join(d, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c, err := loadConf(t, minimal()+"LOCAL_CONFIG_DIR = "+d+"\n")
	if err != nil || c.Listen != "127.0.0.1:2" {
		t.Fatalf("%v %+v", err, c)
	}
	// One that does not exist is nothing.
	if _, err := loadConf(t, minimal()+"LOCAL_CONFIG_DIR = "+filepath.Join(dir, "none")+"\n"); err != nil {
		t.Error(err)
	}
	if _, err := Load(filepath.Join(dir, "none.conf")); err == nil {
		t.Error("loaded a file that is not there")
	}
}

// writeJSON writes v, or the bytes of a file, as a configuration file in dir.
func writeJSON(t *testing.T, dir string, v any) string {
	t.Helper()
	b, ok := v.([]byte)
	if !ok {
		var err error
		if b, err = json.Marshal(v); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(dir, "htc-fleetd.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// roundTrip loads the JSON file and its conversion, which must be the same.
func roundTrip(t *testing.T, name, path string) (*Config, *Config, string) {
	t.Helper()
	a, err := Load(path)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	text, warnings, err := Convert(path)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	conf := strings.TrimSuffix(path, ".json") + ".conf"
	if err := os.WriteFile(conf, text, 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := Load(conf)
	if err != nil {
		t.Fatalf("%s: %v\n%s", name, err, text)
	}
	if x, y := sameForms(a), sameForms(b); !reflect.DeepEqual(x, y) {
		t.Errorf("%s: the forms differ:\n%s\n%s", name, differ(x, y), text)
	}
	if len(b.Warnings()) != 0 {
		t.Errorf("%s: %q", name, b.Warnings())
	}
	_ = warnings
	return a, b, string(text)
}

// The conversion of each fixture loads as the same configuration.
func TestConvert(t *testing.T) {
	dir := t.TempDir()
	poolKey := filepath.Join(dir, "pool", "fleet-key")
	if err := os.Mkdir(filepath.Dir(poolKey), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{poolKey, filepath.Join(dir, "pool", "old-key"), filepath.Join(dir, "elsewhere")} {
		if err := mint.CreateKey(f); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "kek"), []byte(strings.Repeat("ab", 32)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.pub"), []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	full := map[string]any{
		"//":         []string{"A comment", "and another"},
		"public_url": "https://fleet.example.org:8443", "listen": "0.0.0.0:8443", "tls_cert_file": "cert.pem", "tls_key_file": "/etc/key.pem",
		"trusted_proxies": []string{"10.0.0.0/8", "::1"}, "data_dir": "/var/lib/fleet", "zygote_dir": "zygote",
		"oidc": map[string]any{"//": "Sign-in", "issuer": "https://idp.example.org", "client_id": "x", "client_secret_file": "secret",
			"scopes": []string{"openid", "groups"}, "identity_claim": "eppn", "groups_claim": "isMemberOf",
			"staff_groups": []string{"smith lab", "jones, inc."}, "enroll_groups": []string{"m"}, "session_idle": "90m", "session_lifetime": "14d"},
		"git": map[string]any{"repository": "https://git.example.org/fleet.git", "branch": "prod", "token_file": "token",
			"token_user": "bot", "webhook_secret_file": "/hook", "poll_interval": "1m"},
		"release_keys": []string{"a.pub", key},
		"pool_tokens": map[string]any{"enabled": true, "signing_key_file": "pool/fleet-key", "trust_domain": "cm.example.org",
			"identity": "fleet-{host}@cm.example.org", "scopes": []string{"ADVERTISE_STARTD", "ADVERTISE_MASTER"}, "lifetime": "12h"},
		"database":   map[string]any{"kek_file": "kek", "signing_key_files": []string{"pool/old-key", "elsewhere"}},
		"enrollment": map[string]any{"approval_lifetime": "36h", "per_minute": 3},
		"audit": map[string]any{"keep_routine": "30d", "keep_people": "100d", "keep_machines": "2h", "per_machine_mb": 5,
			"machines_mb": 50},
		"logs":            map[string]any{"keep": "7d", "per_machine_mb": 6, "total_mb": 60},
		"default_profile": "demo",
	}
	empty := good()
	empty["trusted_proxies"] = []string{}
	empty["oidc"].(map[string]any)["scopes"] = []string{}
	sample, err := os.ReadFile("testdata/sample.json")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := filepath.Abs("../../../keys")
	if err != nil {
		t.Fatal(err)
	}
	sample = bytes.ReplaceAll(sample, []byte("/usr/share/htc-fleet/keys"), []byte(keys))
	// Relative names are those of the configuration's own directory.
	for name, v := range map[string]any{"good": good(), "full": full, "empty lists": empty, "sample": sample} {
		roundTrip(t, name, writeJSON(t, dir, v))
	}
}

// chtcdev's configuration converts, and its audit reader keeps its
// security settings.
func TestConvertCHTCDev(t *testing.T) {
	dir := t.TempDir()
	keys, err := filepath.Abs("../../../keys")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "pool"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := mint.CreateKey(filepath.Join(dir, "pool", "bbockelm-fleetd")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"htc-fleetd.json", "condor_config"} {
		data, err := os.ReadFile(filepath.Join("testdata/chtcdev", name)) //nolint:gosec // in the test's own directory
		if err != nil {
			t.Fatal(err)
		}
		data = bytes.ReplaceAll(data, []byte("/etc/htc-fleetd"), []byte(dir))
		data = bytes.ReplaceAll(data, []byte("/usr/share/htc-fleet/keys"), []byte(keys))
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil { //nolint:gosec // in the test's own directory
			t.Fatal(err)
		}
	}
	a, b, text := roundTrip(t, "chtcdev", filepath.Join(dir, "htc-fleetd.json"))
	if a.DefaultProfile != "demo" || !strings.Contains(text, "default_profile (demo) is not carried over") {
		t.Errorf("default_profile: %q\n%s", a.DefaultProfile, text)
	}
	old, err := a.HTCondor()
	if err != nil {
		t.Fatal(err)
	}
	now, err := b.HTCondor()
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, cc := range []interface{ Keys() []string }{old, now} {
		for _, k := range cc.Keys() {
			if k = strings.ToUpper(k); strings.HasPrefix(k, "SEC_") || strings.HasPrefix(k, "ALLOW_") || strings.HasPrefix(k, "DENY_") ||
				strings.HasPrefix(k, "AUTH_") || k == "TRUST_DOMAIN" {
				names[k] = true
			}
		}
	}
	// The reader issues no tokens; golang-htcondor's server does not read
	// this one.
	delete(names, "SEC_TOKEN_ISSUER_KEY")
	for k := range names {
		x, _ := old.Get(k)
		y, _ := now.Get(k)
		if x != y {
			t.Errorf("%s: %q, now %q", k, x, y)
		}
	}
	if x, _ := now.Get("ALLOW_AUDIT"); x != "auditd@chtc.wisc.edu" {
		t.Errorf("ALLOW_AUDIT %q", x)
	}
}

// What cannot be written as it is, or would conflict, is refused.
func TestConvertRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change      func(m map[string]any)
		condor      string
		want, wantW string
	}{
		"a macro": {change: func(m map[string]any) { m["oidc"].(map[string]any)["client_id"] = "a$(B)" }, want: "convert by hand"},
		"a fraction": {change: func(m map[string]any) { m["oidc"].(map[string]any)["session_idle"] = "1500ms" },
			want: "not a whole number of seconds"},
		"two values": {change: func(m map[string]any) { m["audit"] = map[string]any{"read_address": ":9618"} },
			condor: "FLEETD_LISTEN_ADDR = :1\n", want: "would then be a setting of htc-fleetd"},
		"another value": {change: func(m map[string]any) {
			m["audit"] = map[string]any{"read_address": ":9618"}
			m["data_dir"] = "/var/lib/x"
		}, condor: "SPOOL = /var/lib/condor/spool\n", want: `SPOOL is "/var/lib/x" here and "/var/lib/condor/spool"`},
		"a new key directory": {change: func(m map[string]any) {
			m["audit"] = map[string]any{"read_address": ":9618"}
			m["pool_tokens"] = map[string]any{"signing_key_file": "/k/key"}
		}, condor: "ALLOW_AUDIT = a@b\n", wantW: "SEC_PASSWORD_DIRECTORY = /k applies to the audit reader as well"},
	} {
		dir := t.TempDir()
		m := good()
		tc.change(m)
		if tc.condor != "" {
			file := filepath.Join(dir, "condor_config")
			if err := os.WriteFile(file, []byte(tc.condor), 0o600); err != nil {
				t.Fatal(err)
			}
			m["audit"].(map[string]any)["condor_config"] = file
		}
		_, warnings, err := Convert(writeJSON(t, dir, m))
		switch {
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		case tc.wantW != "" && (err != nil || len(warnings) != 1 || !strings.HasPrefix(warnings[0], tc.wantW)):
			t.Errorf("%s: %v %q", name, err, warnings)
		}
	}
}

// The configuration that packages install is right but for the files that an
// administrator makes.
func TestSampleConf(t *testing.T) {
	data, err := os.ReadFile("../../../packaging/htc-fleetd.conf")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := filepath.Abs("../../../keys")
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.ReplaceAll(data, []byte("/usr/share/htc-fleet/keys"), []byte(keys))
	c, err := loadConf(t, string(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Keys()) != 2 || c.DataDir != "/var/lib/htc-fleetd" || c.PoolTokens.Enabled || len(c.Warnings()) != 0 {
		t.Errorf("%+v %q", c, c.Warnings())
	}
}

// Every knob is in docs/fleetd.md, with its default.
func TestKnobsDocumented(t *testing.T) {
	data, err := os.ReadFile("../../../docs/fleetd.md")
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for line := range strings.Lines(string(data)) {
		cells := strings.Split(line, "|")
		if len(cells) < 4 || !strings.HasPrefix(strings.TrimSpace(cells[1]), "`") {
			continue
		}
		for name := range strings.SplitSeq(cells[1], ",") {
			rows[strings.Trim(strings.TrimSpace(name), "`")] = strings.TrimSpace(cells[2])
		}
	}
	for _, k := range knobs {
		def, ok := rows[k.Name()]
		if !ok {
			t.Errorf("%s is not in docs/fleetd.md", k.Name())
			continue
		}
		if want := defaultText(t, k); want != "" && def != "`"+want+"`" {
			t.Errorf("%s: docs/fleetd.md has %s for the default, want `%s`", k.Name(), def, want)
		}
	}
}

// defaultText is k's default as docs/fleetd.md writes it, or "" if the
// default is not a value.
func defaultText(t *testing.T, k knob) string {
	t.Helper()
	switch k := k.(type) {
	case condorconfig.StringKnob:
		return k.Default()
	case condorconfig.BoolKnob:
		if k.Default() {
			return "True"
		}
		return "False"
	case condorconfig.IntKnob:
		return strconv.FormatInt(k.Default(), 10)
	case condorconfig.SecondsKnob:
		s, err := secondsText(k.Default())
		if err != nil {
			t.Fatal(err)
		}
		return s
	case condorconfig.ListKnob:
		return strings.Join(k.Default(), ", ")
	case condorconfig.CommaListKnob:
		return strings.Join(k.Default(), ", ")
	}
	t.Fatalf("%s: %T", k.Name(), k)
	return ""
}
