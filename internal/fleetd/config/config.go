// Package config reads the service's configuration file.
package config

import (
	"bytes"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	condorconfig "github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/mint"
	"github.com/htcondor/htc-fleet/internal/fleetd/seal"
	"github.com/htcondor/htc-fleet/release"
)

// Comment is a member named "//", which may hold anything and is ignored.
type Comment struct {
	Text json.RawMessage `json:"//,omitempty"`
}

// Config is the configuration. Its file is HTCondor configuration (knobs.go)
// or, from earlier releases, JSON (these tags).
type Config struct {
	Comment
	// PublicURL is the origin that browsers and hosts use.
	PublicURL string `json:"public_url"`
	// Listen is the address to serve on. Without a certificate it is plain
	// HTTP, which is refused on an address that is not loopback unless
	// BehindTLSProxy says that a proxy terminates TLS.
	Listen         string `json:"listen"`
	TLSCertFile    string `json:"tls_cert_file"`
	TLSKeyFile     string `json:"tls_key_file"`
	BehindTLSProxy bool   `json:"behind_tls_proxy"`
	// TrustedProxies are addresses or prefixes whose X-Forwarded-For is
	// believed. It is used for rate limits and shown as a host's address.
	TrustedProxies []string `json:"trusted_proxies"`
	// DataDir holds everything the service stores.
	DataDir string `json:"data_dir"`

	OIDC OIDC `json:"oidc"`
	Git  Git  `json:"git"`
	// ReleaseKeys are the public keys that may sign a release or an update:
	// each is the written form, "ml-dsa-87:...", or the name of its file.
	ReleaseKeys []string `json:"release_keys"`
	// DefaultProfile was the profile of a new host. It is now default_profile
	// in the repository's fleet.conf, and this is used only while that has none.
	DefaultProfile string     `json:"default_profile"`
	PoolTokens     PoolTokens `json:"pool_tokens"`
	Database       Database   `json:"database"`
	Enrollment     Enrollment `json:"enrollment"`
	Audit          Audit      `json:"audit"`
	Logs           Logs       `json:"logs"`
	Activity       Activity   `json:"activity"`
	// ZygoteDir holds htc-zygote-linux-<arch> files for machines to install.
	ZygoteDir string `json:"zygote_dir"`
	// Advertise is set only by the HTCondor form.
	Advertise Advertise `json:"-"`
	// PoolCheck is set only by the HTCondor form; the JSON form has none.
	PoolCheck PoolCheck `json:"-"`
	// PublicLeaderboard serves the leaderboard to anybody, without signing
	// in. Set only by the HTCondor form.
	PublicLeaderboard bool `json:"-"`
	// MCP serves the MCP endpoint, for apps that read as a person. Set only
	// by the HTCondor form; the JSON form has the defaults.
	MCP MCP `json:"-"`
	// SlackWebhookFile holds the address of a Slack incoming webhook that
	// staff are told through. Set only by the HTCondor form.
	SlackWebhookFile string `json:"-"`

	// AllowPlainHTTP permits an http public URL that is not loopback. Only
	// the demo sets it.
	AllowPlainHTTP bool `json:"-"`

	releaseKeys []*mldsa.PublicKey
	proxies     []netip.Prefix
	warnings    []string
	condor      *condorconfig.Config // the configuration, if it is HTCondor's
}

// OIDC is how people sign in and who may do what.
type OIDC struct {
	Comment
	Issuer           string   `json:"issuer"`
	ClientID         string   `json:"client_id"`
	ClientSecretFile string   `json:"client_secret_file"`
	Scopes           []string `json:"scopes"`
	IdentityClaim    string   `json:"identity_claim"`
	GroupsClaim      string   `json:"groups_claim"`
	StaffGroups      []string `json:"staff_groups"`
	EnrollGroups     []string `json:"enroll_groups"`
	// A session ends SessionIdle after its last use and SessionLifetime after
	// the sign-in. A person's groups are re-read only when they sign in
	// again, so someone who leaves a group keeps its rights for at most
	// SessionLifetime.
	SessionIdle     Duration `json:"session_idle"`
	SessionLifetime Duration `json:"session_lifetime"`
}

// MCP is the endpoint at /mcp, where apps such as Claude read what a person
// may see, with the person's consent.
type MCP struct {
	Enabled bool
	// ClientDomains, if any, are the domains whose apps may ask: each is a
	// domain with its subdomains, or only the subdomains if it begins with a
	// dot.
	ClientDomains []string
	// An app's access ends AppIdle after its last use and AppLifetime after
	// the person allowed it, whatever becomes of the browser session.
	AppIdle, AppLifetime Duration
}

// Git is the repository of releases and profiles.
type Git struct {
	Comment
	Repository        string `json:"repository"` // an absolute path, or an https or ssh URL
	Branch            string `json:"branch"`
	TokenFile         string `json:"token_file"` // for https
	TokenUser         string `json:"token_user"`
	SSHKeyFile        string `json:"ssh_key_file"`
	SSHKnownHostsFile string `json:"ssh_known_hosts_file"`
	// WebhookSecretFile turns on the webhook, which prompts a poll.
	WebhookSecretFile string `json:"webhook_secret_file"`
}

// PoolTokens is the optional issuer of HTCondor IDTOKENs.
type PoolTokens struct {
	Comment
	Enabled        bool     `json:"enabled"`
	SigningKeyFile string   `json:"signing_key_file"`
	TrustDomain    string   `json:"trust_domain"`
	Identity       string   `json:"identity"`
	Scopes         []string `json:"scopes"`
	Lifetime       Duration `json:"lifetime"`
}

// Database is the keys that sessions and sign-ins in flight are encrypted
// with in the database. pool_tokens.signing_key_file is one of them if it is
// set.
type Database struct {
	Comment
	// KEKFile is a key of 32 bytes, or 64 hexadecimal digits, that the
	// operator makes. It is never created.
	KEKFile string `json:"kek_file"`
	// SigningKeyFiles are other HTCondor signing keys, such as the one that
	// pool_tokens.signing_key_file named before, under which the database's
	// key is also kept. They sign nothing. Only the JSON form has them.
	SigningKeyFiles []string `json:"signing_key_files"`
	// SigningKeyDir is SEC_PASSWORD_DIRECTORY, in the HTCondor form: every
	// key in it keeps the database's key. It is empty if the configuration
	// neither names the directory nor names a key in it.
	SigningKeyDir string `json:"-"`
	dirRequired   bool   // pool tokens are on, so SigningKeyDir must be there
}

// DirectoryKeys are the files in SigningKeyDir, as HTCondor takes them for
// signing keys: all but directories and names that start with '.'. A
// directory that is not there has none while pool tokens are off.
func (d *Database) DirectoryKeys() ([]string, error) {
	if d.SigningKeyDir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(d.SigningKeyDir)
	switch {
	case errors.Is(err, fs.ErrNotExist) && !d.dirRequired:
		return nil, nil
	case err != nil:
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		out = append(out, filepath.Join(d.SigningKeyDir, e.Name()))
	}
	return out, nil
}

// Enrollment is about machines nobody has authorized yet.
type Enrollment struct {
	Comment
	ApprovalLifetime Duration `json:"approval_lifetime"` // how long a claim waits for approval
	// MaxAppointment is the longest that admins and approvers are appointed
	// for at once.
	MaxAppointment Duration `json:"max_appointment"`
}

// Audit is how much is kept of the audit log and of machines' audit trails.
type Audit struct {
	Comment
	// KeepRoutine is for sign-ins, refusals, tokens and the like. Entries
	// about changes are kept for good.
	KeepRoutine Duration `json:"keep_routine"`
	// KeepPeople is how long the name, email and ePPN of a person who has
	// not signed in are kept, unless they own a machine or have a grant.
	KeepPeople Duration `json:"keep_people"`
	// What machines send.
	KeepMachines Duration `json:"keep_machines"`
	PerMachineMB int      `json:"per_machine_mb"`
	MachinesMB   int      `json:"machines_mb"` // all together
	// ReadAddress serves the journal to HTCondor's audit collector, with the
	// security settings of the configuration (HTCondor), or those of
	// CondorConfig (JSON). It is off if empty.
	ReadAddress  string `json:"read_address"`
	CondorConfig string `json:"condor_config"`
}

// Logs is how much is kept of machines' logs.
type Logs struct {
	Comment
	Keep         Duration `json:"keep"`
	PerMachineMB int      `json:"per_machine_mb"`
	TotalMB      int      `json:"total_mb"`
}

// Activity is how much is kept of what machines did. Each machine's days
// are kept for good.
type Activity struct {
	Comment
	Keep         Duration `json:"keep"` // intervals and hours
	PerMachineMB int      `json:"per_machine_mb"`
}

// Advertise is how machines are advertised to HTCondor's collectors.
type Advertise struct {
	// Collectors are those of COLLECTOR_HOST, as Collector.String writes
	// them. Without any, nothing is advertised.
	Collectors []string
	Interval   Duration
	// TokenDir holds the token with which htc-fleetd authenticates to the
	// collectors. It is used for nothing else.
	TokenDir string
}

// PoolCheck is how htc-fleetd asks the collectors of the machines' pools
// for the machines' ads.
type PoolCheck struct {
	Enabled  bool
	Interval Duration
	// TokenDir is that of Advertise: FLEETD.SEC_TOKEN_DIRECTORY.
	TokenDir string
}

// Duration is a time.Duration written as "90s", "8h" or "14d".
type Duration time.Duration

// UnmarshalJSON reads a duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New(`a duration is a string such as "90s", "8h" or "14d"`)
	}
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.ParseUint(n, 10, 16)
		if err != nil {
			return fmt.Errorf("%q is not a number of days", s)
		}
		*d = Duration(time.Duration(days) * 24 * time.Hour) //nolint:gosec // 16 bits
		return nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// MarshalJSON writes a duration string.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// D is d as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// loadJSON reads and checks a configuration file in JSON. Relative file names
// are taken from the file's directory.
func loadJSON(path string) (*Config, error) {
	file, err := decodeJSON(path)
	if err != nil {
		return nil, err
	}
	c := file.config()
	c.MCP.Enabled = knobMCP.Default()
	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	c.resolve(dir)
	if err := c.Finish(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// resolve takes relative file names from dir, as the JSON form does.
func (c *Config) resolve(dir string) {
	for _, f := range []*string{&c.TLSCertFile, &c.TLSKeyFile, &c.DataDir, &c.OIDC.ClientSecretFile, &c.Git.TokenFile,
		&c.Git.SSHKeyFile, &c.Git.SSHKnownHostsFile, &c.Git.WebhookSecretFile, &c.PoolTokens.SigningKeyFile, &c.ZygoteDir, &c.Audit.CondorConfig,
		&c.Database.KEKFile} {
		if *f != "" && !filepath.IsAbs(*f) {
			*f = filepath.Join(dir, *f)
		}
	}
	for i, f := range c.Database.SigningKeyFiles {
		if f != "" && !filepath.IsAbs(f) {
			c.Database.SigningKeyFiles[i] = filepath.Join(dir, f)
		}
	}
	for i, k := range c.ReleaseKeys {
		// Base64 may look like a path, but a key's written form has a colon.
		if k != "" && !filepath.IsAbs(k) && !strings.Contains(k, ":") {
			c.ReleaseKeys[i] = filepath.Join(dir, k)
		}
	}
}

// decodeJSON reads a configuration file in JSON, as it is written.
func decodeJSON(path string) (*withRemoved, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the operator names the file
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var file withRemoved
	if err := dec.Decode(&file); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: trailing data", path)
	}
	return &file, nil
}

func setDefault[T comparable](p *T, v T) {
	var zero T
	if *p == zero {
		*p = v
	}
}

// maxSessionLifetime is the longest oidc.session_lifetime, and its default.
const maxSessionLifetime = 30 * 24 * time.Hour

// Finish fills in defaults and checks the result.
func (c *Config) Finish() error {
	setDefault(&c.Listen, "127.0.0.1:8080")
	setDefault(&c.OIDC.IdentityClaim, "sub")
	setDefault(&c.OIDC.GroupsClaim, "groups")
	setDefault(&c.OIDC.SessionIdle, Duration(2*24*time.Hour))
	setDefault(&c.OIDC.SessionLifetime, Duration(maxSessionLifetime))
	setDefault(&c.Git.Branch, "main")
	setDefault(&c.Git.TokenUser, "x-access-token")
	setDefault(&c.PoolTokens.Identity, "{host}@"+c.PoolTokens.TrustDomain)
	setDefault(&c.PoolTokens.Lifetime, Duration(4*time.Hour))
	setDefault(&c.Enrollment.ApprovalLifetime, Duration(14*24*time.Hour))
	setDefault(&c.Enrollment.MaxAppointment, Duration(365*24*time.Hour))
	setDefault(&c.MCP.AppIdle, Duration(14*24*time.Hour))
	setDefault(&c.MCP.AppLifetime, Duration(90*24*time.Hour))
	if c.PoolCheck.Enabled {
		setDefault(&c.PoolCheck.Interval, Duration(5*time.Minute))
	}
	const day = 24 * time.Hour
	setDefault(&c.Audit.KeepRoutine, Duration(90*day))
	setDefault(&c.Audit.KeepPeople, Duration(400*day))
	setDefault(&c.Audit.KeepMachines, Duration(400*day))
	setDefault(&c.Audit.PerMachineMB, 20)
	setDefault(&c.Audit.MachinesMB, 10_000)
	setDefault(&c.Audit.CondorConfig, "/etc/condor/condor_config")
	setDefault(&c.Logs.Keep, Duration(14*day))
	setDefault(&c.Logs.PerMachineMB, 50)
	setDefault(&c.Logs.TotalMB, 20_000)
	setDefault(&c.Activity.Keep, Duration(90*day))
	setDefault(&c.Activity.PerMachineMB, 10)
	if c.OIDC.Scopes == nil {
		c.OIDC.Scopes = []string{"openid", "profile", "email"}
	}
	if c.PoolTokens.Scopes == nil {
		c.PoolTokens.Scopes = []string{"ADVERTISE_STARTD"}
	}
	if c.TrustedProxies == nil {
		c.TrustedProxies = []string{"127.0.0.1", "::1"}
	}
	return errors.Join(c.checkWeb(), c.checkOIDC(), c.checkGit(), c.checkKeys(), c.checkRest())
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (c *Config) checkWeb() error {
	var errs []error
	n := c.Setting
	origin, err := Origin(c.PublicURL)
	if err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", n("public_url"), err))
	} else {
		u, _ := url.Parse(origin)
		if u.Scheme != "https" && !isLoopback(u.Hostname()) && !c.AllowPlainHTTP {
			errs = append(errs, errors.New(n("public_url")+" must be https"))
		}
		c.PublicURL = origin
	}
	if (c.TLSCertFile == "") != (c.TLSKeyFile == "") {
		errs = append(errs, fmt.Errorf("%s and %s go together", n("tls_cert_file"), n("tls_key_file")))
	}
	host, _, err := net.SplitHostPort(c.Listen)
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("%s: %w", n("listen"), err))
	case c.TLSCertFile == "" && !isLoopback(host) && !c.BehindTLSProxy && !c.AllowPlainHTTP:
		errs = append(errs, fmt.Errorf("%s: give %s and %s, a loopback address, or %s", n("listen"), n("tls_cert_file"), n("tls_key_file"), n("behind_tls_proxy")))
	}
	for _, v := range c.TrustedProxies {
		p, err := netip.ParsePrefix(v)
		if err != nil {
			a, aerr := netip.ParseAddr(v)
			if aerr != nil {
				errs = append(errs, fmt.Errorf("%s: %q is not an address or prefix", n("trusted_proxies"), v))
				continue
			}
			a = a.Unmap()
			p = netip.PrefixFrom(a, a.BitLen())
		}
		c.proxies = append(c.proxies, p.Masked())
	}
	if c.DataDir == "" {
		errs = append(errs, errors.New(n("data_dir")+" is required"))
	}
	return errors.Join(errs...)
}

// Origin returns raw's origin as a browser writes it: scheme and host in
// lower case, without a "." at the end of the host or the scheme's own port.
// raw must have nothing more. An https origin is the service's address as
// release.FleetAddress writes it, which endorsements are compared with.
func Origin(raw string) (string, error) {
	bad := fmt.Errorf("want a scheme and host only, like https://fleet.example.org, not %q", raw)
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil {
		return "", bad
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", bad
	}
	scheme, port := strings.ToLower(u.Scheme), u.Port()
	switch scheme {
	case "https":
		return release.FleetAddress(u.String())
	case "http":
	default:
		return "", fmt.Errorf("want https, not %q", raw)
	}
	if port == "80" {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return scheme + "://" + host, nil
}

func (c *Config) checkOIDC() error {
	var errs []error
	n := c.Setting
	o := &c.OIDC
	if u, err := url.Parse(o.Issuer); err != nil || u.Host == "" || (u.Scheme != "https" && !isLoopback(u.Hostname())) {
		errs = append(errs, fmt.Errorf("%s must be an https URL, not %q", n("oidc.issuer"), o.Issuer))
	}
	if o.ClientID == "" {
		errs = append(errs, errors.New(n("oidc.client_id")+" is required"))
	}
	// An address can be reassigned, and a provider may not have verified it.
	if strings.EqualFold(strings.TrimSpace(o.IdentityClaim), "email") {
		errs = append(errs, errors.New(n("oidc.identity_claim")+" must not be email: use sub, or another identifier that is never reassigned"))
	}
	if len(o.StaffGroups) == 0 {
		errs = append(errs, errors.New(n("oidc.staff_groups")+" is required"))
	}
	for _, g := range append(append([]string{}, o.StaffGroups...), o.EnrollGroups...) {
		if strings.TrimSpace(g) == "" {
			errs = append(errs, fmt.Errorf("%s or %s: a group has no name", n("oidc.staff_groups"), n("oidc.enroll_groups")))
		}
	}
	if o.SessionLifetime.D() < time.Minute || o.SessionLifetime.D() > maxSessionLifetime {
		errs = append(errs, errors.New(n("oidc.session_lifetime")+" must be between a minute and 30d: "+
			"a person's groups, and so staff rights, are re-read only when they sign in again"))
	}
	if o.SessionIdle <= 0 {
		errs = append(errs, errors.New(n("oidc.session_idle")+" must be positive"))
	}
	return errors.Join(errs...)
}

var sshURL = regexp.MustCompile(`^(ssh://|[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:)`)

// SSH reports whether the repository is reached over ssh.
func (g *Git) SSH() bool { return sshURL.MatchString(g.Repository) }

func (c *Config) checkGit() error {
	var errs []error
	n := c.Setting
	g := &c.Git
	u, err := url.Parse(g.Repository)
	https := err == nil && u.Host != "" && (u.Scheme == "https" || (u.Scheme == "http" && isLoopback(u.Hostname())))
	switch {
	case https:
		if u.User != nil {
			errs = append(errs, fmt.Errorf("%s must not carry a name or password: use %s", n("git.repository"), n("git.token_file")))
		}
	case g.SSH():
		if g.SSHKeyFile == "" || g.SSHKnownHostsFile == "" {
			errs = append(errs, fmt.Errorf("%s: an ssh repository needs %s and %s", n("git.repository"), n("git.ssh_key_file"), n("git.ssh_known_hosts_file")))
		}
	case !filepath.IsAbs(g.Repository):
		errs = append(errs, fmt.Errorf("%s must be an absolute path, or an https or ssh URL, not %q", n("git.repository"), g.Repository))
	}
	if g.TokenFile != "" && !https {
		errs = append(errs, errors.New(n("git.token_file")+" is only for an https repository"))
	}
	if !ValidBranch(g.Branch) {
		errs = append(errs, fmt.Errorf("%s %q", n("git.branch"), g.Branch))
	}
	return errors.Join(errs...)
}

var branchRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/+-]{0,200}$`)

// ValidBranch reports whether s is a branch name this service will pass to
// git. It is narrower than git's own rule.
func ValidBranch(s string) bool {
	return branchRE.MatchString(s) && !strings.Contains(s, "..") && !strings.Contains(s, "//") &&
		!strings.HasSuffix(s, "/") && !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, ".lock")
}

// FinishRepository is Finish for a Config that names only a repository and
// the keys trusted with it.
func (c *Config) FinishRepository() error {
	setDefault(&c.Git.Branch, "main")
	setDefault(&c.Git.TokenUser, "x-access-token")
	return errors.Join(c.checkGit(), c.checkKeys())
}

func (c *Config) checkKeys() error {
	var errs []error
	if len(c.ReleaseKeys) == 0 {
		errs = append(errs, errors.New(c.Setting("release_keys")+" is required"))
	}
	for _, k := range c.ReleaseKeys {
		pub, err := releaseKey(k)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: want the file that htc-release keygen names KEYFILE.pub, or its content: %w", c.Setting("release_keys"), err))
			continue
		}
		c.releaseKeys = append(c.releaseKeys, pub)
	}
	return errors.Join(errs...)
}

func (c *Config) checkRest() error {
	var errs []error
	n := c.Setting
	if c.MCP.AppIdle.D() < time.Minute || c.MCP.AppLifetime.D() < time.Minute {
		errs = append(errs, fmt.Errorf("%s and %s must be at least a minute", knobMCPAppIdle.Name(), knobMCPAppLifetime.Name()))
	}
	for _, scope := range c.PoolTokens.Scopes {
		if err := mint.CheckScope(scope); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n("pool_tokens.scopes"), err))
		}
	}
	if c.PoolTokens.Enabled && len(errs) == 0 {
		section := "pool_tokens"
		if c.condor != nil {
			section = knobPoolTokens.Name()
		}
		if err := c.Minter().Check(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", section, err))
		}
	}
	if c.Database.KEKFile != "" {
		key, err := seal.LoadKEKFile(c.Database.KEKFile)
		clear(key)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n("database.kek_file"), err))
		}
	}
	for _, f := range c.Database.SigningKeyFiles {
		if f == "" {
			errs = append(errs, errors.New(n("database.signing_key_files")+": an entry is empty"))
			continue
		}
		key, err := mint.ReadKey(f)
		clear(key)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n("database.signing_key_files"), err))
		}
	}
	if _, err := c.Database.DirectoryKeys(); err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", n("database.signing_key_files"), err))
	}
	if c.Enrollment.ApprovalLifetime <= 0 {
		errs = append(errs, errors.New(n("enrollment.approval_lifetime")+" must be positive"))
	}
	if c.Enrollment.MaxAppointment <= 0 {
		errs = append(errs, errors.New(n("enrollment.max_appointment")+" must be positive"))
	}
	a, l := c.Audit, c.Logs
	if a.KeepRoutine.D() < time.Hour || a.KeepPeople.D() < time.Hour || a.KeepMachines.D() < time.Hour || l.Keep.D() < time.Hour {
		errs = append(errs, fmt.Errorf("%s, %s, %s and %s must be at least 1h", n("audit.keep_routine"), n("audit.keep_people"), n("audit.keep_machines"), n("logs.keep")))
	}
	if a.PerMachineMB < 1 || l.PerMachineMB < 1 {
		errs = append(errs, fmt.Errorf("%s and %s must be positive", n("audit.per_machine_mb"), n("logs.per_machine_mb")))
	}
	if a.MachinesMB < a.PerMachineMB || l.TotalMB < l.PerMachineMB {
		errs = append(errs, fmt.Errorf("%s and %s must be at least as much as one machine may have", n("audit.machines_mb"), n("logs.total_mb")))
	}
	if c.Activity.Keep.D() < 24*time.Hour || c.Activity.PerMachineMB < 1 {
		errs = append(errs, fmt.Errorf("%s must be at least 1d, and %s positive", n("activity.keep"), n("activity.per_machine_mb")))
	}
	if a.ReadAddress != "" {
		if _, _, err := net.SplitHostPort(a.ReadAddress); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n("audit.read_address"), err))
		}
	}
	return errors.Join(errs...)
}

// maxKeyFile bounds what is read as a public key.
const maxKeyFile = 16 << 10

// releaseKey reads a public key as htc-release writes it, or the file of that
// name.
func releaseKey(s string) (*mldsa.PublicKey, error) {
	if !filepath.IsAbs(s) {
		return release.ParsePublicKey(s)
	}
	f, err := os.Open(s) //nolint:gosec // the operator names the file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxKeyFile))
	if err != nil {
		return nil, err
	}
	pub, err := release.ParsePublicKey(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s, err)
	}
	return pub, nil
}

// Warnings are about settings in the file that are no longer read.
func (c *Config) Warnings() []string { return c.warnings }

// Keys are the parsed release keys.
func (c *Config) Keys() []*mldsa.PublicKey { return c.releaseKeys }

// Proxies are the parsed trusted proxies.
func (c *Config) Proxies() []netip.Prefix { return c.proxies }

// Minter is the issuer that PoolTokens describes.
func (c *Config) Minter() *mint.Minter {
	p := c.PoolTokens
	return &mint.Minter{KeyFile: p.SigningKeyFile, TrustDomain: p.TrustDomain, Identity: p.Identity,
		Scopes: p.Scopes, Lifetime: p.Lifetime.D()}
}

// ReadSecret reads a file that holds one secret.
func ReadSecret(path string) (string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the operator names the file
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return s, nil
}
