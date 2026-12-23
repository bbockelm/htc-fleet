package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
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
FLEETD_DATA_DIR = data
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
	v.PoolCheck = PoolCheck{} // only the HTCondor form has it
	// The JSON form names the database's keys; the HTCondor form takes every
	// key in a directory.
	keys := slices.Clone(v.Database.SigningKeyFiles)
	if inDir, err := v.Database.DirectoryKeys(); err == nil {
		keys = append(keys, inDir...)
	}
	if f := v.PoolTokens.SigningKeyFile; f != "" {
		keys = append(keys, f)
	}
	slices.Sort(keys)
	v.Database.SigningKeyFiles, v.Database.SigningKeyDir, v.Database.dirRequired = slices.Compact(keys), "", false
	if !v.PoolTokens.Enabled {
		// Only pool tokens use them. The condor form reads the trust domain
		// only for them, and the audit reader's configuration may set it
		// and the lifetime.
		v.PoolTokens.TrustDomain, v.PoolTokens.Identity, v.PoolTokens.Lifetime = "", "", 0
	}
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
		"FLEETD_DATA_DIR":                c.DataDir == "data",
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
		"SEC_ISSUED_TOKEN_EXPIRATION":    c.PoolTokens.Lifetime.D() == 4*time.Hour,
		"FLEETD_DATABASE_KEK_FILE":       c.Database.SigningKeyDir == "" && c.Database.KEKFile == "",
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
		"FLEETD_ADVERTISE_HOSTS":         reflect.ValueOf(c.Advertise).IsZero(),
		"FLEETD_POOL_CHECK":              c.PoolCheck == PoolCheck{Enabled: true, Interval: Duration(5 * time.Minute)},
		"FLEETD_PUBLIC_LEADERBOARD":      !c.PublicLeaderboard,
		"FLEETD_MCP":                     c.MCP.Enabled && c.MCP.ClientDomains == nil,
		"FLEETD_MCP_APP_IDLE":            c.MCP.AppIdle.D() == 14*day,
		"FLEETD_MCP_APP_LIFETIME":        c.MCP.AppLifetime.D() == 90*day,
		"FLEETD_SLACK_WEBHOOK_FILE":      c.SlackWebhookFile == "",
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
	// The JSON form takes relative names from its directory.
	j.DataDir, j.Git.TokenFile = c.DataDir, c.Git.TokenFile
	if a, b := sameForms(j), sameForms(c); !reflect.DeepEqual(a, b) {
		t.Errorf("the forms' defaults differ:\n%s", differ(a, b))
	}
}

// knobCase is a configuration and what it must give.
type knobCase struct {
	set  string
	want func(c *Config) bool
}

// checkKnobs loads minimal() with each case's settings.
func checkKnobs(t *testing.T, cases []knobCase) {
	t.Helper()
	for _, tc := range cases {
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

// Each knob is read, with HTCondor's syntax for times and lists.
func TestKnobs(t *testing.T) {
	const day = 24 * time.Hour
	checkKnobs(t, []knobCase{
		{"FLEETD_LISTEN_ADDR = 127.0.0.2:9000", func(c *Config) bool { return c.Listen == "127.0.0.2:9000" }},
		{"FLEETD.FLEETD_LISTEN_ADDR = 127.0.0.3:9000", func(c *Config) bool { return c.Listen == "127.0.0.3:9000" }},
		// File names are used as they are written, as HTCondor does.
		{"AUTH_SSL_SERVER_CERTFILE = c.pem\nAUTH_SSL_SERVER_KEYFILE = /k.pem", func(c *Config) bool {
			return c.TLSCertFile == "c.pem" && c.TLSKeyFile == "/k.pem"
		}},
		{"FLEETD_BEHIND_TLS_PROXY = true\nFLEETD_LISTEN_ADDR = :8080", func(c *Config) bool { return c.BehindTLSProxy }},
		{"FLEETD_TRUSTED_PROXIES = 10.0.0.0/8 192.0.2.1,::1", func(c *Config) bool {
			return slices.Equal(c.TrustedProxies, []string{"10.0.0.0/8", "192.0.2.1", "::1"}) && len(c.Proxies()) == 3
		}},
		{"FLEETD_TRUSTED_PROXIES = []", func(c *Config) bool { return c.TrustedProxies != nil && len(c.Proxies()) == 0 }},
		{"FLEETD_DATA_DIR =\nFLEETD.SPOOL = /var/lib/x", func(c *Config) bool { return c.DataDir == "/var/lib/x" }},
		{"FLEETD_DATA_DIR =\nSPOOL = /var/lib/x", func(c *Config) bool { return c.DataDir == "/var/lib/x" }},
		{"FLEETD_DATA_DIR = /var/lib/y\nSPOOL = /var/lib/x", func(c *Config) bool { return c.DataDir == "/var/lib/y" }},
		{"FLEETD_ZYGOTE_DIR = /z", func(c *Config) bool { return c.ZygoteDir == "/z" }},
		{"FLEETD_PUBLIC_LEADERBOARD = true", func(c *Config) bool { return c.PublicLeaderboard }},
		{"FLEETD_MCP = true\nFLEETD_MCP_CLIENT_DOMAINS = claude.ai, .example.org", func(c *Config) bool {
			return c.MCP.Enabled && slices.Equal(c.MCP.ClientDomains, []string{"claude.ai", ".example.org"})
		}},
		{"FLEETD_MCP = false", func(c *Config) bool { return !c.MCP.Enabled }},
		{"FLEETD_MCP_APP_IDLE = 24h\nFLEETD_MCP_APP_LIFETIME = 720h", func(c *Config) bool {
			return c.MCP.AppIdle.D() == day && c.MCP.AppLifetime.D() == 30*day
		}},
		{"FLEETD_OAUTH2_CLIENT_SECRET_FILE = secret", func(c *Config) bool { return c.OIDC.ClientSecretFile == "secret" }},
		{"FLEETD_OAUTH2_SCOPES = openid email\n", func(c *Config) bool { return slices.Equal(c.OIDC.Scopes, []string{"openid", "email"}) }},
		{"FLEETD_OAUTH2_IDENTITY_CLAIM = eppn\nFLEETD_OAUTH2_GROUPS_CLAIM = isMemberOf", func(c *Config) bool {
			return c.OIDC.IdentityClaim == "eppn" && c.OIDC.GroupsClaim == "isMemberOf"
		}},
		{"FLEETD_STAFF_GROUPS = smith lab, jones lab\nFLEETD_ENROLL_GROUPS = [\"a, b\", \"c\"]", func(c *Config) bool {
			return slices.Equal(c.OIDC.StaffGroups, []string{"smith lab", "jones lab"}) && slices.Equal(c.OIDC.EnrollGroups, []string{"a, b", "c"})
		}},
		{"FLEETD_SESSION_IDLE = 8h\nFLEETD_SESSION_LIFETIME = 480h", func(c *Config) bool {
			return c.OIDC.SessionIdle.D() == 8*time.Hour && c.OIDC.SessionLifetime.D() == 20*day
		}},
		{"FLEETD_SESSION_LIFETIME = 720h", func(c *Config) bool { return c.OIDC.SessionLifetime.D() == 30*day }},
		{"FLEETD_SESSION_IDLE = 90s", func(c *Config) bool { return c.OIDC.SessionIdle.D() == 90*time.Second }},
		{"FLEETD_SESSION_IDLE = 1h30m", func(c *Config) bool { return c.OIDC.SessionIdle.D() == 90*time.Minute }},
		{"FLEETD.FLEETD_SESSION_IDLE = 1.5h", func(c *Config) bool { return c.OIDC.SessionIdle.D() == 90*time.Minute }},
		{"FLEETD_REPOSITORY = git@git.example.org:fleet\nFLEETD_REPOSITORY_TOKEN_FILE =\nFLEETD_REPOSITORY_SSH_KEY_FILE = k\nFLEETD_REPOSITORY_SSH_KNOWN_HOSTS_FILE = /kh",
			func(c *Config) bool {
				return c.Git.SSH() && c.Git.SSHKeyFile == "k" && c.Git.SSHKnownHostsFile == "/kh"
			}},
		{"FLEETD_REPOSITORY_BRANCH = production\nFLEETD_REPOSITORY_TOKEN_USER = me", func(c *Config) bool {
			return c.Git.Branch == "production" && c.Git.TokenUser == "me"
		}},
		{"FLEETD_WEBHOOK_SECRET_FILE = /w", func(c *Config) bool { return c.Git.WebhookSecretFile == "/w" }},
		{"FLEETD_SLACK_WEBHOOK_FILE = /s", func(c *Config) bool { return c.SlackWebhookFile == "/s" }},
		{"FLEET_RELEASE_KEYS = " + key + ", " + key, func(c *Config) bool { return len(c.Keys()) == 2 }},
		{"FLEETD_APPROVAL_LIFETIME = 72h", func(c *Config) bool { return c.Enrollment.ApprovalLifetime.D() == 3*day }},
		{"FLEETD_AUDIT_KEEP_ROUTINE = 2h\nFLEETD_AUDIT_KEEP_PEOPLE = 3h\nFLEETD_AUDIT_KEEP_MACHINES = 90m",
			func(c *Config) bool {
				a := c.Audit
				return a.KeepRoutine.D() == 2*time.Hour && a.KeepPeople.D() == 3*time.Hour && a.KeepMachines.D() == 90*time.Minute
			}},
		{"FLEETD_AUDIT_MACHINE_MB = 2 * 10\nFLEETD_AUDIT_TOTAL_MB = 2500\nFLEETD_COMMAND_LISTEN_ADDR = :9618", func(c *Config) bool {
			return c.Audit.PerMachineMB == 20 && c.Audit.MachinesMB == 2500 && c.Audit.ReadAddress == ":9618"
		}},
		{"FLEETD_MACHINE_LOGS_KEEP = 72h\nFLEETD_MACHINE_LOGS_MACHINE_MB = 10\nFLEETD_MACHINE_LOGS_TOTAL_MB = 100", func(c *Config) bool {
			return c.Logs.Keep.D() == 3*day && c.Logs.PerMachineMB == 10 && c.Logs.TotalMB == 100
		}},
	})
}

// The knobs of pool tokens and of the database's keys.
func TestPoolTokenKnobs(t *testing.T) {
	dir := t.TempDir()
	poolKey := filepath.Join(dir, "pool", "fleet-key")
	if err := os.Mkdir(filepath.Dir(poolKey), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := mint.CreateKey(poolKey); err != nil {
		t.Fatal(err)
	}
	checkKnobs(t, []knobCase{
		{"FLEETD_POOL_TOKENS = True\nSEC_PASSWORD_DIRECTORY = " + filepath.Dir(poolKey) + "\nFLEETD.SEC_TOKEN_ISSUER_KEY = fleet-key\n" +
			"TRUST_DOMAIN = pool.example.org\nFLEETD_POOL_TOKEN_AUTHZ = ADVERTISE_STARTD, ADVERTISE_MASTER\nSEC_ISSUED_TOKEN_EXPIRATION = 2 * $(HOUR)",
			func(c *Config) bool {
				p := c.PoolTokens
				return p.Enabled && p.SigningKeyFile == poolKey && p.TrustDomain == "pool.example.org" && p.Identity == "{host}@pool.example.org" &&
					slices.Equal(p.Scopes, []string{"ADVERTISE_STARTD", "ADVERTISE_MASTER"}) && p.Lifetime.D() == 2*time.Hour
			}},
		{"CONDOR_HOST = cm.example.org\nTRUST_DOMAIN = $(CONDOR_HOST)\nFLEETD_POOL_TOKENS = True\nSEC_PASSWORD_DIRECTORY = " + filepath.Dir(poolKey) +
			"\nFLEETD.SEC_TOKEN_ISSUER_KEY = fleet-key\nFLEETD_POOL_TOKEN_IDENTITY = fleet-{host}@$(TRUST_DOMAIN)",
			func(c *Config) bool { return c.PoolTokens.Identity == "fleet-{host}@cm.example.org" }},
		// With pool tokens off, the key still keeps the database's key, and
		// the trust domain is left alone.
		{"SEC_PASSWORD_DIRECTORY = " + filepath.Dir(poolKey) + "\nFLEETD.SEC_TOKEN_ISSUER_KEY = fleet-key\nTRUST_DOMAIN = x", func(c *Config) bool {
			return !c.PoolTokens.Enabled && c.PoolTokens.SigningKeyFile == poolKey && c.PoolTokens.TrustDomain == "" && len(c.Warnings()) == 0
		}},
		// SEC_TOKEN_ISSUER_KEY without FLEETD. is the pool's, as in a central
		// manager's configuration.
		{"SEC_PASSWORD_DIRECTORY = " + filepath.Dir(poolKey) + "\nSEC_TOKEN_ISSUER_KEY = fleet-key", func(c *Config) bool {
			w := c.Warnings()
			return c.PoolTokens.SigningKeyFile == "" && len(w) == 1 && strings.Contains(w[0], "htc-fleetd's own key is FLEETD.SEC_TOKEN_ISSUER_KEY")
		}},
		// Every key in SEC_PASSWORD_DIRECTORY keeps the database's key.
		{"SEC_PASSWORD_DIRECTORY = " + filepath.Dir(poolKey), func(c *Config) bool {
			files, err := c.Database.DirectoryKeys()
			return err == nil && slices.Equal(files, []string{poolKey}) && c.PoolTokens.SigningKeyFile == "" && len(c.Warnings()) == 0
		}},
		{"SEC_PASSWORD_DIRECTORY = " + filepath.Dir(poolKey) + "\nFLEETD_DATABASE_SIGNING_KEYS = fleet-key", func(c *Config) bool {
			w := c.Warnings()
			return len(w) == 1 && strings.Contains(w[0], "FLEETD_DATABASE_SIGNING_KEYS is no longer read")
		}},
		// Without either, there is no directory: HTCondor's default is the
		// pool's.
		{"", func(c *Config) bool { return c.Database.SigningKeyDir == "" }},
	})
}

// Machines are advertised only with FLEETD_ADVERTISE_HOSTS: a pool's
// configuration sets COLLECTOR_HOST for its own daemons.
func TestAdvertiseKnobs(t *testing.T) {
	checkKnobs(t, []knobCase{
		{"COLLECTOR_HOST = cm.example.org\nUPDATE_INTERVAL = 60\nFLEETD.SEC_TOKEN_DIRECTORY = /t", func(c *Config) bool {
			return reflect.ValueOf(c.Advertise).IsZero() && c.PoolCheck.TokenDir == "/t"
		}},
		{"FLEETD_ADVERTISE_HOSTS = True\nCONDOR_HOST = cm.example.org\nCOLLECTOR_HOST = $(CONDOR_HOST), <192.0.2.1:9619?sock=collector> cm2:9620",
			func(c *Config) bool {
				a := c.Advertise
				return slices.Equal(a.Collectors, []string{"cm.example.org:9618", "<192.0.2.1:9619?sock=collector>", "cm2:9620"}) &&
					a.Interval.D() == 5*time.Minute && a.TokenDir == ""
			}},
		// As HTCondor's manual writes them.
		{"FLEETD_ADVERTISE_HOSTS = True\nCONDOR_HOST = cm.example.org\nCOLLECTOR_HOST = $(CONDOR_HOST)?sock=collector, cm.host.name:11000?sock=collector",
			func(c *Config) bool {
				return slices.Equal(c.Advertise.Collectors, []string{"<cm.example.org:9618?sock=collector>", "<cm.host.name:11000?sock=collector>"})
			}},
		{"FLEETD_ADVERTISE_HOSTS = True\nCOLLECTOR_HOST = cm.example.org\nUPDATE_INTERVAL = 2 * $(MINUTE)\nFLEETD.SEC_TOKEN_DIRECTORY = /etc/htc-fleetd/collector.d",
			func(c *Config) bool {
				a := c.Advertise
				return a.Interval.D() == 2*time.Minute && a.TokenDir == "/etc/htc-fleetd/collector.d" && c.PoolCheck.TokenDir == a.TokenDir
			}},
	})
	// The JSON form has none of it.
	j, err := load(t, good())
	if err != nil || !reflect.ValueOf(j.Advertise).IsZero() {
		t.Errorf("%+v, %v", j.Advertise, err)
	}
	for set, want := range map[string]string{
		"FLEETD_ADVERTISE_HOSTS = True":                                                                                         "FLEETD_ADVERTISE_HOSTS needs COLLECTOR_HOST",
		"FLEETD_ADVERTISE_HOSTS = True\nCOLLECTOR_HOST = <cm:x":                                                                 `COLLECTOR_HOST: "<cm:x" is not a collector's address`,
		"FLEETD_ADVERTISE_HOSTS = True\nCOLLECTOR_HOST = cm\nUPDATE_INTERVAL = 0":                                               "UPDATE_INTERVAL must be at least 1",
		"FLEETD_ADVERTISE_HOSTS = True\nCOLLECTOR_HOST = cm\nSEC_TOKEN_DIRECTORY = /t":                                          "read only from FLEETD.SEC_TOKEN_DIRECTORY",
		"FLEETD_ADVERTISE_HOSTS = True\nCOLLECTOR_HOST = cm\nFLEETD.SEC_TOKEN_DIRECTORY = data/t":                               "apart from FLEETD_DATA_DIR",
		"FLEETD_ADVERTISE_HOSTS = True\nCOLLECTOR_HOST = cm\nFLEETD.SEC_TOKEN_DIRECTORY = /k\nSEC_PASSWORD_DIRECTORY = /k/pool": "apart from SEC_PASSWORD_DIRECTORY",
		"FLEETD_ADVERTISE_HOSTS = True\nCOLLECTOR_HOST = cm\nFLEETD.SEC_TOKEN_DIRECTORY = /k/\nSEC_PASSWORD_DIRECTORY = /k":     "apart from SEC_PASSWORD_DIRECTORY",
	} {
		_, err := loadConf(t, minimal()+set+"\n")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", set, err, want)
		}
	}
}

// The pool check is on unless turned off. The pool's own
// SEC_TOKEN_DIRECTORY is not used, and is no error.
func TestPoolCheckKnobs(t *testing.T) {
	checkKnobs(t, []knobCase{
		{"FLEETD_POOL_CHECK = False\nFLEETD.SEC_TOKEN_DIRECTORY = /t", func(c *Config) bool {
			return reflect.ValueOf(c.PoolCheck).IsZero()
		}},
		{"FLEETD_POOL_CHECK_INTERVAL = 90s\nSEC_TOKEN_DIRECTORY = /etc/condor/tokens.d", func(c *Config) bool {
			return c.PoolCheck == PoolCheck{Enabled: true, Interval: Duration(90 * time.Second)}
		}},
		{"FLEETD.SEC_TOKEN_DIRECTORY = /etc/htc-fleetd/collector.d", func(c *Config) bool {
			return c.PoolCheck.TokenDir == "/etc/htc-fleetd/collector.d" && reflect.ValueOf(c.Advertise).IsZero()
		}},
	})
	j, err := load(t, good())
	if err != nil || !reflect.ValueOf(j.PoolCheck).IsZero() {
		t.Errorf("%+v, %v", j.PoolCheck, err)
	}
	for set, want := range map[string]string{
		"FLEETD_POOL_CHECK_INTERVAL = 30s":                               "FLEETD_POOL_CHECK_INTERVAL must be at least a minute",
		"FLEETD_POOL_CHECK_INTERVAL = soon":                              "FLEETD_POOL_CHECK_INTERVAL = soon",
		"FLEETD.SEC_TOKEN_DIRECTORY = data/t":                            "apart from FLEETD_DATA_DIR",
		"FLEETD_POOL_CHECK = False\nFLEETD.SEC_TOKEN_DIRECTORY = data/t": "",
	} {
		_, err := loadConf(t, minimal()+set+"\n")
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", set, err, want)
		}
	}
}

func TestParseCollector(t *testing.T) {
	for in, want := range map[string]string{
		"cm.example.org": "cm.example.org:9618", "CM.Example.ORG.": "cm.example.org:9618",
		"cm.example.org:9619": "cm.example.org:9619", "<192.0.2.1:9618?addrs=192.0.2.1-9618&sock=collector>": "<192.0.2.1:9618?sock=collector>",
		"[2001:db8::1]:9620": "[2001:db8::1]:9620", "2001:db8::1": "[2001:db8::1]:9618", "[2001:db8::1]": "[2001:db8::1]:9618",
		// The forms in HTCondor's manual.
		"cm.host.name:11000?sock=collector": "<cm.host.name:11000?sock=collector>",
		"cm.example.org?sock=collector":     "<cm.example.org:9618?sock=collector>",
		"<cm:9618?sock=collector1>":         "<cm:9618?sock=collector1>",
		"cm:9618?alias=x":                   "cm:9618",
		"":                                  "", "cm:": "", "cm:x": "", "cm:0": "", "<cm:9618": "", "a/b": "", "user@cm": "", "cm:70000": "",
		"cm?sock=": "", "cm?sock=a/b": "", "$(CONDOR_HOST)": "",
	} {
		c, err := ParseCollector(in)
		got := ""
		if err == nil {
			got = c.String()
		}
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q, %v; want %q", in, got, err, want)
		}
	}
	// Behind one shared port, two collectors are two.
	a, _ := ParseCollector("<cm:9618?sock=collector1>")
	b, _ := ParseCollector("<cm:9618?sock=collector2>")
	if a == b {
		t.Error("two collectors behind one port are the same")
	}
	if got := SplitCollectors(" a, b  <c:1?x=1, y> ,d\n"); !slices.Equal(got, []string{"a", "b", "<c:1?x=1, y>", "d"}) {
		t.Errorf("%q", got)
	}
	got, err := ParseCollectors("cm1, cm2:9619 bad/x")
	if len(got) != 2 || got[0].String() != "cm1:9618" || got[1].String() != "cm2:9619" || err == nil {
		t.Errorf("%v, %v", got, err)
	}
}

func TestKnobsRefused(t *testing.T) {
	for set, want := range map[string]string{
		"FLEETD_URL = http://fleet.example.org":                                   "FLEETD_URL must be https",
		"FLEETD_DATA_DIR =":                                                       "FLEETD_DATA_DIR is required",
		"FLEETD_DATA_DIR =\nSPOOL =":                                              "FLEETD_DATA_DIR is required",
		"FLEETD_LISTEN_ADDR = :8080":                                              "FLEETD_LISTEN_ADDR: give AUTH_SSL_SERVER_CERTFILE",
		"AUTH_SSL_SERVER_CERTFILE = c":                                            "AUTH_SSL_SERVER_CERTFILE and AUTH_SSL_SERVER_KEYFILE go together",
		"FLEETD_BEHIND_TLS_PROXY = maybe":                                         "FLEETD_BEHIND_TLS_PROXY = maybe",
		"FLEETD_TRUSTED_PROXIES = x":                                              `FLEETD_TRUSTED_PROXIES: "x"`,
		"FLEETD_SESSION_IDLE = 0":                                                 `"0" is not a duration`,
		"FLEETD_SESSION_IDLE = 0s":                                                "a duration must be more than 0",
		"FLEETD_SESSION_IDLE = 8H":                                                `"8H" is not a duration`,
		"FLEETD_SESSION_IDLE = 8 h":                                               `"8 h" is not a duration`,
		"FLEETD_SESSION_IDLE = 14d":                                               `"14d" is not a duration`,
		"FLEETD_SESSION_IDLE = 9999999999h":                                       "FLEETD_SESSION_IDLE = 9999999999h",
		"FLEETD_SESSION_LIFETIME = 744h":                                          "FLEETD_SESSION_LIFETIME must be between a minute and 30d",
		"FLEETD_SESSION_IDLE = -1h":                                               `"-1h" is not a duration`,
		"FLEETD_STAFF_GROUPS = ,":                                                 "FLEETD_STAFF_GROUPS is required",
		"FLEETD_OAUTH2_IDENTITY_CLAIM = email":                                    "FLEETD_OAUTH2_IDENTITY_CLAIM must not be email",
		"FLEETD_REPOSITORY = git@git.example.org:x":                               "needs FLEETD_REPOSITORY_SSH_KEY_FILE and FLEETD_REPOSITORY_SSH_KNOWN_HOSTS_FILE",
		"FLEETD_REPOSITORY_BRANCH = -x":                                           `FLEETD_REPOSITORY_BRANCH "-x"`,
		"FLEET_RELEASE_KEYS = x.pub":                                              "FLEET_RELEASE_KEYS: want the file",
		"FLEETD_POOL_TOKENS = True":                                               "pool tokens need FLEETD.SEC_TOKEN_ISSUER_KEY, the name of htc-fleetd's key",
		"FLEETD_POOL_TOKENS = True\nSEC_TOKEN_ISSUER_KEY = k":                     "SEC_TOKEN_ISSUER_KEY without FLEETD. is the pool's",
		"FLEETD_POOL_TOKENS = True\nFLEETD.SEC_TOKEN_ISSUER_KEY = a/b":            "FLEETD.SEC_TOKEN_ISSUER_KEY must name a file in SEC_PASSWORD_DIRECTORY",
		"FLEETD_POOL_TOKENS = True\nFLEETD.SEC_TOKEN_ISSUER_KEY = pool":           "FLEETD.SEC_TOKEN_ISSUER_KEY = pool would be the pool's signing key",
		"FLEETD.SEC_TOKEN_ISSUER_KEY = POOL":                                      "FLEETD.SEC_TOKEN_ISSUER_KEY = POOL would be the pool's signing key",
		"SEC_PASSWORD_DIRECTORY = /dev/null":                                      "SEC_PASSWORD_DIRECTORY: ",
		"AUTH_SSL_SERVER_CERTFILE = a.pem,b.pem\nAUTH_SSL_SERVER_KEYFILE = k.pem": "AUTH_SSL_SERVER_CERTFILE lists more than one file",
		"FLEETD_DATABASE_KEK_FILE = /none":                                        "FLEETD_DATABASE_KEK_FILE",
		"FLEETD_DATABASE_KEK_FILE = /srv/data_dir/oidc.issuer":                    "FLEETD_DATABASE_KEK_FILE: the KEK file /srv/data_dir/oidc.issuer does not",
		"FLEETD_AUDIT_MACHINE_MB = many":                                          "FLEETD_AUDIT_MACHINE_MB = many",
		"FLEETD_AUDIT_MACHINE_MB = -1":                                            "FLEETD_AUDIT_MACHINE_MB and FLEETD_MACHINE_LOGS_MACHINE_MB must be positive",
		"FLEETD_MACHINE_LOGS_TOTAL_MB = 1":                                        "FLEETD_MACHINE_LOGS_TOTAL_MB must be at least",
		"FLEETD_MACHINE_LOGS_KEEP = 5m":                                           "FLEETD_MACHINE_LOGS_KEEP must be at least",
		"FLEETD_APPROVAL_LIFETIME = -5m":                                          `FLEETD_APPROVAL_LIFETIME = -5m: "-5m" is not a duration`,
		"FLEETD_COMMAND_LISTEN_ADDR = 9618":                                       "FLEETD_COMMAND_LISTEN_ADDR",
		"FLEETD_AUDIT_TOTAL_MB = 3000000000":                                      "FLEETD_AUDIT_TOTAL_MB is too large",
		"include : /nonexistent/x.conf":                                           "x.conf",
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
	// So does a JSON file of another name: it starts with '{'.
	b, err := json.Marshal(good())
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "htc-fleetd.conf")
	if err := os.WriteFile(p, append([]byte("\n  "), b...), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err = Load(p); err != nil {
		t.Fatal(err)
	}
	if w := c.Warnings(); len(w) != 1 || !strings.Contains(w[0], "is in the JSON form") {
		t.Errorf("%q", w)
	}
}

// A name that looks like htc-fleetd's but is not one is a warning.
func TestUnknownKnob(t *testing.T) {
	// HTCondor's settings of every daemon are not.
	c, err := loadConf(t, minimal()+"FLEETD_OAUTH2_ISUSER = x\nFLEET_DEFAULT_PROFILE = demo\nSCHEDD_NAME = x\n"+
		"FLEETD_LOG = $(LOG)/FleetdLog\nFLEETD_DEBUG = D_FULLDEBUG\nFLEETD.FLEETD_ARGS = -f\nFLEETD_ADDRESS_FILE = a\n"+
		"FLEETD_ERROR_LOG = e\nFLEETD_USERID = 1\nFLEETD_ENVIRONMENT = A=1\n")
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
	if err := os.WriteFile(p, b, 0o600); err != nil { //nolint:gosec // in the test's own directory
		t.Fatal(err)
	}
	return p
}

// roundTrip loads the JSON file and its conversion, which must be the same,
// and returns them, the conversion and its warnings.
func roundTrip(t *testing.T, name, path string) (*Config, *Config, string, []string) {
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
	return a, b, string(text), warnings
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
		"database":   map[string]any{"kek_file": "kek", "signing_key_files": []string{"pool/old-key"}},
		"enrollment": map[string]any{"approval_lifetime": "36h", "per_minute": 3},
		"audit": map[string]any{"keep_routine": "30d", "keep_people": "100d", "keep_machines": "2h", "per_machine_mb": 5,
			"machines_mb": 50},
		"logs":            map[string]any{"keep": "7d", "per_machine_mb": 6, "total_mb": 60},
		"default_profile": "demo",
	}
	empty := good()
	empty["trusted_proxies"] = []string{}
	empty["oidc"].(map[string]any)["scopes"] = []string{}
	sample, err := os.ReadFile("../../../packaging/htc-fleetd.json")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := filepath.Abs("../../../keys")
	if err != nil {
		t.Fatal(err)
	}
	sample = bytes.ReplaceAll(sample, []byte("/usr/share/htc-fleet/keys"), []byte(keys))
	// With pool tokens off, the audit reader's trust domain and key
	// directory are its own.
	reader := good()
	reader["audit"] = map[string]any{"read_address": ":9618", "condor_config": "condor_config", "keep_routine": "30d"}
	if err := os.WriteFile(filepath.Join(dir, "condor_config"), []byte("TRUST_DOMAIN = cm.example.org\nSEC_PASSWORD_DIRECTORY = /etc/condor/passwords.d\n"+
		"SEC_ISSUED_TOKEN_EXPIRATION = 600\nALLOW_AUDIT = auditd@cm.example.org\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		v        any
		warnings []string
	}{
		"good": {v: good()},
		"full": {v: full, warnings: []string{"git.poll_interval is no longer", "enrollment.per_minute is no longer",
			"default_profile is left out: set FLEET_DEFAULT_PROFILE in the repository's fleet.conf"}},
		"empty lists":        {v: empty},
		"sample":             {v: sample, warnings: []string{"pool_tokens.signing_key_file is in /etc/htc-fleetd, which holds other files"}},
		"reader, tokens off": {v: reader, warnings: []string{"SEC_PASSWORD_DIRECTORY is /etc/condor/passwords.d for the audit reader; every key there"}},
	} {
		// Relative names are those of the configuration's own directory.
		_, b, _, warnings := roundTrip(t, name, writeJSON(t, dir, tc.v))
		if len(warnings) != len(tc.warnings) {
			t.Errorf("%s: %q", name, warnings)
			continue
		}
		for i, w := range tc.warnings {
			if !strings.HasPrefix(warnings[i], w) {
				t.Errorf("%s: %q, want %q", name, warnings[i], w)
			}
		}
		if name == "reader, tokens off" {
			cc, err := b.HTCondor()
			if err != nil {
				t.Fatal(err)
			}
			if td, _ := cc.Get("TRUST_DOMAIN"); td != "cm.example.org" {
				t.Errorf("TRUST_DOMAIN %q", td)
			}
		}
	}
}

// The audit reader's configuration comes first: a file that reads no other is
// copied in, and any other is included.
func TestConvertReaderFirst(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, "condor.d")
	if err := os.Mkdir(local, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, include := range []bool{false, true} {
		old := filepath.Join(dir, "condor_config")
		text := "ALLOW_AUDIT = auditd@cm.example.org\n"
		if include {
			text += "LOCAL_CONFIG_DIR = " + local + "\nFLEETD.AUTH_SSL_SERVER_CERTFILE =\nFLEETD.AUTH_SSL_SERVER_KEYFILE =\n"
		}
		if err := os.WriteFile(old, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		m := good()
		m["data_dir"] = "/var/lib/fleet"
		m["audit"] = map[string]any{"read_address": ":9618", "condor_config": old}
		_, _, conf, _ := roundTrip(t, fmt.Sprint("include ", include), writeJSON(t, dir, m))
		if i, j := strings.Index(conf, "ALLOW_AUDIT"), strings.Index(conf, "FLEETD_DATA_DIR"); include && !strings.Contains(conf, "include : "+old) ||
			!include && strings.Contains(conf, "include :") || i < 0 && !include || j < 0 || i > j {
			t.Errorf("include %v:\n%s", include, conf)
		}
	}
}

// laterValue is a value of k's type that differs from any that the tests
// convert.
func laterValue(t *testing.T, k knob) string {
	t.Helper()
	switch k.(type) {
	case condorconfig.StringKnob:
		return "elsewhere"
	case condorconfig.SecondsKnob:
		return "600"
	}
	t.Fatalf("%s: no value for a knob of type %T", k.Name(), k)
	return ""
}

// With the audit reader's configuration included, the files that it reads
// later, before or after htc-fleetd's own settings, change none of those
// that are HTCondor's, whether the JSON form set them or not.
func TestConvertIncludedLater(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "pool"), 0o700); err != nil {
		t.Fatal(err)
	}
	poolKey := filepath.Join(dir, "pool", "fleet-key")
	if err := mint.CreateKey(poolKey); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(dir, "condor.d")
	if err := os.Mkdir(local, 0o700); err != nil {
		t.Fatal(err)
	}
	// Each of htc-fleetd's settings that is HTCondor's, in the reader's
	// file, which comes first, and in its LOCAL_CONFIG_DIR, which HTCondor
	// reads last.
	later := func(skip string) (string, string) {
		var toOld, toLocal strings.Builder
		n := 0
		for _, k := range knobs {
			name := k.Name()
			if strings.HasPrefix(name, "FLEETD_") || strings.HasPrefix(name, "FLEET_") || name == skip {
				continue
			}
			n++
			v := laterValue(t, k)
			fmt.Fprintf(&toOld, "%s = %s\n%s.%s = %s\n", name, v, Subsystem, name, v)
			fmt.Fprintf(&toLocal, "%s = %s\n", name, v)
		}
		if n < 7 {
			t.Fatalf("%d of HTCondor's knobs", n)
		}
		return toOld.String(), toLocal.String()
	}
	for name, tc := range map[string]struct {
		tokens map[string]any
		old    string
	}{
		"pool tokens": {
			tokens: map[string]any{"enabled": true, "signing_key_file": poolKey, "trust_domain": "cm.example.org"},
			old:    "SEC_PASSWORD_DIRECTORY = " + filepath.Dir(poolKey) + "\nTRUST_DOMAIN = cm.example.org\n",
		},
		"no pool tokens": {},
	} {
		old := filepath.Join(dir, "condor_config")
		text := "ALLOW_AUDIT = auditd@cm.example.org\nLOCAL_CONFIG_DIR = " + local + "\n" +
			"FLEETD.AUTH_SSL_SERVER_CERTFILE =\nFLEETD.AUTH_SSL_SERVER_KEYFILE =\n" + tc.old
		if err := os.WriteFile(old, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		m := good()
		m["data_dir"] = "/var/lib/fleet"
		m["listen"], m["behind_tls_proxy"] = "0.0.0.0:8080", true
		m["audit"] = map[string]any{"read_address": ":9618", "condor_config": old}
		if tc.tokens != nil {
			m["pool_tokens"] = tc.tokens
		}
		_, b, conf, _ := roundTrip(t, name, writeJSON(t, dir, m))
		// Without a key of its own, htc-fleetd keeps the database under the
		// audit reader's keys, wherever they are.
		skip := ""
		if tc.tokens == nil {
			skip = knobPasswordDirectory.Name()
		}
		toOld, toLocal := later(skip)
		if err := os.WriteFile(old, []byte(text+toOld), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(local, "50-later"), []byte(toLocal), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load(filepath.Join(dir, "htc-fleetd.conf"))
		switch {
		case err != nil:
			t.Errorf("%s: %v\n%s", name, err, conf)
		case !reflect.DeepEqual(sameForms(b), sameForms(c)):
			t.Errorf("%s: later files change htc-fleetd's settings:\n%s\n%s", name, differ(sameForms(b), sameForms(c)), conf)
		}
		if err := os.Remove(filepath.Join(local, "50-later")); err != nil {
			t.Fatal(err)
		}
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
	a, b, text, warnings := roundTrip(t, "chtcdev", filepath.Join(dir, "htc-fleetd.json"))
	setOnce(t, "chtcdev", text)
	if a.DefaultProfile != "demo" || !strings.Contains(text, "default_profile (demo) is not carried over") {
		t.Errorf("default_profile: %q\n%s", a.DefaultProfile, text)
	}
	if len(warnings) != 1 || warnings[0] != "default_profile is left out: set FLEET_DEFAULT_PROFILE in the repository's fleet.conf" {
		t.Errorf("%q", warnings)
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
	reader := func(m map[string]any) { m["audit"] = map[string]any{"read_address": ":9618"} }
	for name, tc := range map[string]struct {
		change      func(m map[string]any, dir string)
		condor      string
		want, wantW string
	}{
		"a macro": {change: func(m map[string]any, _ string) { m["oidc"].(map[string]any)["client_id"] = "a$(B)" }, want: "convert by hand"},
		"a fraction": {change: func(m map[string]any, _ string) { m["pool_tokens"] = map[string]any{"lifetime": "1500ms"} },
			want: "not a whole number of seconds"},
		"a key elsewhere": {change: func(m map[string]any, dir string) {
			m["pool_tokens"] = map[string]any{"signing_key_file": filepath.Join(dir, "pool", "key")}
			m["database"] = map[string]any{"signing_key_files": []string{filepath.Join(dir, "old-key")}}
		}, want: "the database's key is kept under the keys in SEC_PASSWORD_DIRECTORY"},
		"a setting left out": {change: func(m map[string]any, _ string) { reader(m) },
			condor: "FLEETD_ZYGOTE_DIR = /z\n", want: "FLEETD_ZYGOTE_DIR in "},
		"one set for htc-fleetd": {change: func(m map[string]any, _ string) {
			reader(m)
			m["pool_tokens"] = map[string]any{"enabled": true, "signing_key_file": "/k/key", "trust_domain": "x"}
		}, condor: "SEC_PASSWORD_DIRECTORY = /k\nFLEETD.FLEETD_POOL_TOKEN_IDENTITY = a\n", want: `FLEETD.FLEETD_POOL_TOKEN_IDENTITY in `},
		"a certificate": {change: func(m map[string]any, _ string) { reader(m) },
			condor: "AUTH_SSL_SERVER_CERTFILE = /c.pem\n", want: "would also turn on https for htc-fleetd's web listener"},
		"another key directory": {change: func(m map[string]any, dir string) {
			reader(m)
			m["pool_tokens"] = map[string]any{"signing_key_file": filepath.Join(dir, "pool", "key")}
		}, condor: "SEC_PASSWORD_DIRECTORY = /etc/condor/passwords.d\n", want: `SEC_PASSWORD_DIRECTORY is "/etc/condor/passwords.d"`},
		"a new key directory": {change: func(m map[string]any, _ string) {
			reader(m)
			m["pool_tokens"] = map[string]any{"signing_key_file": "/k/key"}
		}, condor: "ALLOW_AUDIT = a@b\n", want: `SEC_PASSWORD_DIRECTORY is "/passwords.d" for the audit reader`},
		"a shared key directory": {change: func(m map[string]any, dir string) {
			reader(m)
			m["pool_tokens"] = map[string]any{"signing_key_file": filepath.Join(dir, "pool-key")}
		}, condor: "ALLOW_AUDIT = a@b\n", want: "which holds other files of htc-fleetd's"},
		"a shared key directory, no reader": {change: func(m map[string]any, dir string) {
			m["pool_tokens"] = map[string]any{"signing_key_file": filepath.Join(dir, "pool-key")}
		}, wantW: "pool_tokens.signing_key_file is in "},
		"a key named POOL": {change: func(m map[string]any, _ string) {
			m["pool_tokens"] = map[string]any{"signing_key_file": "/k/POOL"}
		}, want: "SEC_TOKEN_ISSUER_KEY = POOL would be the pool's signing key"},
	} {
		dir := t.TempDir()
		m := good()
		tc.change(m, dir)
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
		case tc.wantW != "" && (err != nil || len(warnings) == 0 || !strings.HasPrefix(warnings[0], tc.wantW)):
			t.Errorf("%s: %v %q", name, err, warnings)
		}
	}
}

// assignment is the name that a line of configuration sets.
var assignment = regexp.MustCompile(`^\s*([A-Za-z0-9_.]+)\s*=`)

// setOnce checks that conf sets each name once, and returns the line of each.
func setOnce(t *testing.T, name, conf string) map[string]int {
	t.Helper()
	seen := map[string]int{}
	for i, line := range strings.Split(conf, "\n") {
		if a := assignment.FindStringSubmatch(line); a != nil {
			key := strings.ToUpper(a[1])
			if j, ok := seen[key]; ok {
				t.Errorf("%s: %s is set at lines %d and %d:\n%s", name, a[1], j, i+1, conf)
			}
			seen[key] = i + 1
		}
	}
	return seen
}

// The converted file sets each name once, so that the line an administrator
// edits is the one that is read.
func TestConvertSetsOnce(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "pool"), 0o700); err != nil {
		t.Fatal(err)
	}
	poolKey := filepath.Join(dir, "pool", "fleet-key")
	if err := mint.CreateKey(poolKey); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(dir, "condor.d")
	if err := os.Mkdir(local, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, include := range []bool{false, true} {
		for _, tokens := range []bool{false, true} {
			name := fmt.Sprintf("include %v, tokens %v", include, tokens)
			old := filepath.Join(dir, "condor_config")
			text := "TRUST_DOMAIN = cm.example.org\nSEC_PASSWORD_DIRECTORY = " + filepath.Dir(poolKey) + "\n" +
				"SEC_ISSUED_TOKEN_EXPIRATION = 12 * $(HOUR)\nALLOW_AUDIT = auditd@cm.example.org\n"
			if include {
				text += "LOCAL_CONFIG_DIR = " + local + "\nFLEETD.AUTH_SSL_SERVER_CERTFILE =\nFLEETD.AUTH_SSL_SERVER_KEYFILE =\n"
			}
			if err := os.WriteFile(old, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			m := good()
			m["audit"] = map[string]any{"read_address": ":9618", "condor_config": old}
			m["pool_tokens"] = map[string]any{"enabled": tokens, "signing_key_file": poolKey, "trust_domain": "cm.example.org",
				"lifetime": "12h"}
			_, _, conf, _ := roundTrip(t, name, writeJSON(t, dir, m))
			seen := setOnce(t, name, conf)
			if !include && (seen["TRUST_DOMAIN"] == 0 || seen["SEC_PASSWORD_DIRECTORY"] == 0) {
				t.Errorf("%s: the reader's settings are not copied:\n%s", name, conf)
			}
		}
	}
}

// A setting of the audit reader that its configuration leaves to HTCondor's
// default is kept as well, and the error says how to give it htc-fleetd's.
func TestConvertReaderDefaults(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "pool"), 0o700); err != nil {
		t.Fatal(err)
	}
	poolKey := filepath.Join(dir, "pool", "fleet-key")
	if err := mint.CreateKey(poolKey); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "condor_config")
	text := "ETC = " + filepath.Join(dir, "etc") + "\nALLOW_AUDIT = auditd@cm.example.org\n"
	if err := os.WriteFile(old, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	m := good()
	m["audit"] = map[string]any{"read_address": ":9618", "condor_config": old}
	m["pool_tokens"] = map[string]any{"enabled": true, "signing_key_file": poolKey, "trust_domain": "cm.example.org"}
	path := writeJSON(t, dir, m)
	_, _, err := Convert(path)
	lines := []string{"FLEETD.SEC_PASSWORD_DIRECTORY = " + filepath.Dir(poolKey), "FLEETD.TRUST_DOMAIN = cm.example.org"}
	for _, want := range []string{
		fmt.Sprintf("SEC_PASSWORD_DIRECTORY is %q for the audit reader", filepath.Join(dir, "etc", "passwords.d")),
		fmt.Sprintf("add the line %q to %s", lines[0], old),
		"TRUST_DOMAIN is ", fmt.Sprintf("add the line %q to %s", lines[1], old),
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %q", err, want)
		}
	}
	// What the error says to do converts.
	if err := os.WriteFile(old, []byte(text+strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	roundTrip(t, "as advised", path)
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
		name := k.Name()
		switch k {
		case knobIssuerKey:
			name = issuerKey
		case knobTokenDirectory:
			name = tokenDirectory
		}
		def, ok := rows[name]
		want := defaultText(t, k)
		switch {
		case !ok:
			t.Errorf("%s is not in docs/fleetd.md", name)
		case want != "" && def != "`"+want+"`":
			t.Errorf("%s: docs/fleetd.md has %s for the default, want `%s`", name, def, want)
		case want == "" && required(t, name) != (def == "required"):
			t.Errorf("%s: docs/fleetd.md has %q for the default, and it is required: %v", name, def, required(t, name))
		case want == "" && def == "":
			t.Errorf("%s: docs/fleetd.md has no default", name)
		}
	}
}

// required reports whether a configuration without name is refused, for
// lack of it.
func required(t *testing.T, name string) bool {
	t.Helper()
	text, cut := "", false
	for line := range strings.Lines(minimal()) {
		if strings.HasPrefix(line, name+" ") {
			cut = true
			continue
		}
		text += line
	}
	if !cut {
		return false
	}
	_, err := loadConf(t, text)
	return err != nil && strings.Contains(err.Error(), name)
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
	case condorconfig.DurationKnob:
		return FormatDuration(k.Default())
	case condorconfig.ListKnob:
		return strings.Join(k.Default(), ", ")
	case condorconfig.CommaListKnob:
		return strings.Join(k.Default(), ", ")
	}
	t.Fatalf("%s: %T", k.Name(), k)
	return ""
}

// Errors name each setting as the form that was read does.
func TestSetting(t *testing.T) {
	c, err := loadConf(t, minimal())
	if err != nil {
		t.Fatal(err)
	}
	j, err := load(t, good())
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"database.kek_file": "FLEETD_DATABASE_KEK_FILE",
		"pool_tokens.signing_key_file": "FLEETD.SEC_TOKEN_ISSUER_KEY", "audit.read_address": "FLEETD_COMMAND_LISTEN_ADDR",
		"oidc.client_secret_file": "FLEETD_OAUTH2_CLIENT_SECRET_FILE", "git.token_file": "FLEETD_REPOSITORY_TOKEN_FILE"} {
		if got := c.Setting(name); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
		if got := j.Setting(name); got != name {
			t.Errorf("JSON %s: %s", name, got)
		}
	}
	// Each knob of a JSON setting is one of htc-fleetd's.
	known := map[string]bool{issuerKey: true}
	for _, k := range knobs {
		known[k.Name()] = true
	}
	for name, k := range knobNames {
		if !known[k] {
			t.Errorf("%s: %s is not a knob", name, k)
		}
	}
}

func TestPoolTokenScopesRefused(t *testing.T) {
	for _, scope := range []string{"DAEMON", "ADMINISTRATOR", "CONFIG", "NEGOTIATOR", "OWNER", "advertise_startd"} {
		_, err := loadConf(t, minimal()+"FLEETD_POOL_TOKEN_AUTHZ = ADVERTISE_STARTD, "+scope+"\n")
		if err == nil || !strings.Contains(err.Error(), "FLEETD_POOL_TOKEN_AUTHZ: scope") {
			t.Errorf("%s: %v", scope, err)
		}
		v := good()
		v["pool_tokens"] = map[string]any{"scopes": []string{scope}}
		if _, err := load(t, v); err == nil || !strings.Contains(err.Error(), "pool_tokens.scopes: scope") {
			t.Errorf("%s, in JSON: %v", scope, err)
		}
	}
	for _, scope := range []string{"ADVERTISE_STARTD", "ADVERTISE_MASTER", "READ", "WRITE"} {
		if _, err := loadConf(t, minimal()+"FLEETD_POOL_TOKEN_AUTHZ = "+scope+"\n"); err != nil {
			t.Errorf("%s: %v", scope, err)
		}
	}
}

// Times that earlier releases wrote in seconds, as HTCondor does, are read
// as seconds, with a warning that gives the duration.
func TestSecondsOfEarlierReleases(t *testing.T) {
	c, err := loadConf(t, minimal()+"FLEETD_SESSION_IDLE = 8 * $(HOUR)\nFLEETD_APPROVAL_LIFETIME = 5400\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.OIDC.SessionIdle.D() != 8*time.Hour || c.Enrollment.ApprovalLifetime.D() != 90*time.Minute {
		t.Errorf("idle %v, approval %v", c.OIDC.SessionIdle.D(), c.Enrollment.ApprovalLifetime.D())
	}
	w := strings.Join(c.Warnings(), "\n")
	for _, want := range []string{"FLEETD_SESSION_IDLE = 8 * 3600 is read as 28800 seconds; write it as 8h",
		"FLEETD_APPROVAL_LIFETIME = 5400 is read as 5400 seconds; write it as 90m"} {
		if !strings.Contains(w, want) {
			t.Errorf("warnings lack %q:\n%s", want, w)
		}
	}

	// The times that htc-fleetd convert-config of v0.1.0-rc.10 wrote. The
	// rest of its file names files on the host it was written for.
	data, err := os.ReadFile("testdata/rc10/htc-fleetd.conf")
	if err != nil {
		t.Fatal(err)
	}
	var times []string
	for line := range strings.Lines(string(data)) {
		if strings.Contains(line, "$(HOUR)") || strings.Contains(line, "$(MINUTE)") || strings.HasPrefix(line, "FLEETD_MACHINE_LOGS_KEEP") {
			times = append(times, line)
		}
	}
	if len(times) != 8 {
		t.Fatalf("times: %q", times)
	}
	c, err = loadConf(t, minimal()+strings.Join(times, ""))
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]time.Duration{
		"FLEETD_SESSION_IDLE": c.OIDC.SessionIdle.D(), "FLEETD_SESSION_LIFETIME": c.OIDC.SessionLifetime.D(),
		"FLEETD_APPROVAL_LIFETIME": c.Enrollment.ApprovalLifetime.D(), "FLEETD_AUDIT_KEEP_ROUTINE": c.Audit.KeepRoutine.D(),
		"FLEETD_AUDIT_KEEP_PEOPLE": c.Audit.KeepPeople.D(), "FLEETD_AUDIT_KEEP_MACHINES": c.Audit.KeepMachines.D(),
		"FLEETD_MACHINE_LOGS_KEEP": c.Logs.Keep.D(), "SEC_ISSUED_TOKEN_EXPIRATION": c.PoolTokens.Lifetime.D(),
	} {
		want := map[string]time.Duration{
			"FLEETD_SESSION_IDLE": 2 * time.Hour, "FLEETD_SESSION_LIFETIME": 48 * time.Hour,
			"FLEETD_APPROVAL_LIFETIME": 90 * time.Minute, "FLEETD_AUDIT_KEEP_ROUTINE": 180 * 24 * time.Hour,
			"FLEETD_AUDIT_KEEP_PEOPLE": 365 * 24 * time.Hour, "FLEETD_AUDIT_KEEP_MACHINES": 90 * 24 * time.Hour,
			"FLEETD_MACHINE_LOGS_KEEP": 100000 * time.Second, "SEC_ISSUED_TOKEN_EXPIRATION": 72 * time.Hour,
		}[name]
		if got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	if w := strings.Join(c.Warnings(), "\n"); !strings.Contains(w, "FLEETD_SESSION_LIFETIME = 48 * 3600 is read as 172800 seconds; write it as 48h") {
		t.Errorf("warnings:\n%s", w)
	}
}
