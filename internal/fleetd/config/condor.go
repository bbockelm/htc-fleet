package config

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	condorconfig "github.com/htcondor/golang-htcondor/config"
)

// Subsystem is htc-fleetd's subsystem name in HTCondor's configuration, as
// in FLEETD.SPOOL and ALLOW_AUDIT_FLEETD.
const Subsystem = "FLEETD"

// Load reads and checks a configuration file. It is HTCondor configuration,
// unless its name ends in .json or it starts with '{': then it is the JSON
// form of earlier releases. In HTCondor configuration file names are used as
// they are written, as HTCondor uses them; in the JSON form relative ones are
// taken from the file's directory.
func Load(path string) (*Config, error) {
	if !strings.EqualFold(filepath.Ext(path), ".json") && !looksLikeJSON(path) {
		return loadCondor(path)
	}
	c, err := loadJSON(path)
	if err != nil {
		return nil, err
	}
	c.warnings = append([]string{fmt.Sprintf("%s is in the JSON form, which the next release does not read; "+
		"htc-fleetd convert-config %s prints it as HTCondor configuration", path, path)}, c.warnings...)
	return c, nil
}

// looksLikeJSON reports whether the file starts with '{', which no HTCondor
// configuration does.
func looksLikeJSON(path string) bool {
	f, err := os.Open(path) //nolint:gosec // the operator names the file
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	b, err := bufio.NewReader(f).Peek(512)
	if err != nil && !errors.Is(err, io.EOF) && len(b) == 0 {
		return false
	}
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	b = bytes.TrimLeft(b, " \t\r\n")
	return len(b) > 0 && b[0] == '{'
}

func loadCondor(path string) (*Config, error) {
	cc, err := condorconfig.NewWithOptions(condorconfig.ConfigOptions{ConfigFile: path, Subsystem: Subsystem})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c, err := fromCondor(cc)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.Audit.CondorConfig, err = filepath.Abs(path); err != nil {
		return nil, err
	}
	if err := c.Finish(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// configured reports whether the configuration sets name, rather than
// leaving it to HTCondor's default.
func configured(cc *condorconfig.Config, name string) bool {
	o, ok := cc.Origin(name)
	return ok && o.Kind != condorconfig.OriginDefault && o.Kind != condorconfig.OriginDetected
}

// scoped reports whether the configuration sets name for htc-fleetd alone,
// as FLEETD.name.
func scoped(cc *condorconfig.Config, name string) bool {
	o, ok := cc.Origin(name)
	return ok && configured(cc, name) && strings.HasPrefix(strings.ToUpper(o.Param), Subsystem+".")
}

// reader reads knobs from one configuration and keeps their errors.
type reader struct {
	cc       *condorconfig.Config
	errs     []error
	warnings []string
}

// own is k's value if the configuration sets it, and "" if HTCondor's
// default would apply.
func (r *reader) own(k condorconfig.StringKnob) string {
	if !configured(r.cc, k.Name()) {
		return ""
	}
	return k.Get(r.cc)
}

// oneFile is k's value, which HTCondor reads as a list of files, if it lists
// one.
func (r *reader) oneFile(k condorconfig.StringKnob) string {
	v := r.own(k)
	if strings.Contains(v, ",") {
		r.errs = append(r.errs, fmt.Errorf("%s lists more than one file; htc-fleetd serves https with one", k.Name()))
		return ""
	}
	return strings.TrimSpace(v)
}

func (r *reader) seconds(k condorconfig.SecondsKnob) Duration { return Duration(k.Get(r.cc)) }

// duration reads a Go duration, which must be positive.
func (r *reader) duration(k condorconfig.DurationKnob) Duration {
	raw, ok := r.cc.Get(k.Name())
	if raw = strings.TrimSpace(raw); !ok || raw == "" {
		return Duration(k.Default())
	}
	d, err := ParseDuration(raw)
	if err != nil {
		// Earlier releases wrote seconds, as HTCondor does: 48 * $(HOUR).
		n, nerr := condorconfig.ParseInteger(raw)
		if nerr != nil || n <= 0 || n > math.MaxInt64/int64(time.Second) {
			r.errs = append(r.errs, fmt.Errorf("%s = %s: %w", k.Name(), raw, err))
			return Duration(k.Default())
		}
		d = time.Duration(n) * time.Second
		r.warnings = append(r.warnings, fmt.Sprintf("%s = %s is read as %d seconds; write it as %s", k.Name(), raw, n, FormatDuration(d)))
	}
	return Duration(d)
}

func (r *reader) mb(k condorconfig.IntKnob) int {
	n := k.Get(r.cc)
	if n < math.MinInt32 || n > math.MaxInt32 {
		r.errs = append(r.errs, fmt.Errorf("%s is too large", k.Name()))
		return 0
	}
	return int(n)
}

// fromCondor makes a Config of the knobs in cc. It is not finished.
func fromCondor(cc *condorconfig.Config) (*Config, error) {
	r := &reader{cc: cc}
	cc.SetKnobErrorHandler(func(k condorconfig.Knob, raw string, err error) {
		r.errs = append(r.errs, fmt.Errorf("%s = %s: %w", k.Name(), raw, err))
	})
	defer cc.SetKnobErrorHandler(nil)
	c := &Config{
		PublicURL:      knobURL.Get(cc),
		Listen:         knobListen.Get(cc),
		TLSCertFile:    r.oneFile(knobCertFile),
		TLSKeyFile:     r.oneFile(knobKeyFile),
		BehindTLSProxy: knobBehindTLSProxy.Get(cc),
		TrustedProxies: knobTrustedProxies.Get(cc),
		DataDir:        cmp.Or(r.own(knobDataDir), r.own(knobSpool)),
		ZygoteDir:      knobZygoteDir.Get(cc),
		OIDC: OIDC{
			Issuer:           knobIssuer.Get(cc),
			ClientID:         knobClientID.Get(cc),
			ClientSecretFile: knobClientSecretFile.Get(cc),
			Scopes:           knobScopes.Get(cc),
			IdentityClaim:    knobIdentityClaim.Get(cc),
			GroupsClaim:      knobGroupsClaim.Get(cc),
			StaffGroups:      knobStaffGroups.Get(cc),
			EnrollGroups:     knobEnrollGroups.Get(cc),
			SessionIdle:      r.duration(knobSessionIdle),
			SessionLifetime:  r.duration(knobSessionLifetime),
		},
		Git: Git{
			Repository:        knobRepository.Get(cc),
			Branch:            knobBranch.Get(cc),
			TokenFile:         knobTokenFile.Get(cc),
			TokenUser:         knobTokenUser.Get(cc),
			SSHKeyFile:        knobSSHKeyFile.Get(cc),
			SSHKnownHostsFile: knobSSHKnownHostsFile.Get(cc),
			WebhookSecretFile: knobWebhookSecretFile.Get(cc),
		},
		ReleaseKeys: knobReleaseKeys.Get(cc),
		Database:    Database{KEKFile: knobKEKFile.Get(cc)},
		Enrollment:  Enrollment{ApprovalLifetime: r.duration(knobApprovalLifetime), MaxAppointment: r.duration(knobMaxAppointment)},
		Audit: Audit{
			KeepRoutine:  r.duration(knobAuditKeepRoutine),
			KeepPeople:   r.duration(knobAuditKeepPeople),
			KeepMachines: r.duration(knobAuditKeepMachines),
			PerMachineMB: r.mb(knobAuditMachineMB),
			MachinesMB:   r.mb(knobAuditTotalMB),
			ReadAddress:  knobCommandListen.Get(cc),
		},
		Logs: Logs{
			Keep:         r.duration(knobLogsKeep),
			PerMachineMB: r.mb(knobLogsMachineMB),
			TotalMB:      r.mb(knobLogsTotalMB),
		},
		Activity: Activity{
			Keep:         r.duration(knobActivityKeep),
			PerMachineMB: r.mb(knobActivityMachineMB),
		},
		PublicLeaderboard: knobPublicLeaderboard.Get(cc),
		MCP: MCP{Enabled: knobMCP.Get(cc), ClientDomains: knobMCPClientDomains.Get(cc), AppIdle: r.duration(knobMCPAppIdle),
			AppLifetime: r.duration(knobMCPAppLifetime)},
		SlackWebhookFile: knobSlackWebhookFile.Get(cc),
		condor:           cc,
	}
	r.poolTokens(c)
	r.advertise(c)
	r.poolCheck(c)
	c.warnings = slices.Concat(r.warnings, unknownKnobs(cc))
	return c, errors.Join(r.errs...)
}

// issuerKey is the knob that names htc-fleetd's signing key. Without
// FLEETD., SEC_TOKEN_ISSUER_KEY is the pool's setting, as in a central
// manager's own configuration, and htc-fleetd does not use it.
const issuerKey = Subsystem + ".SEC_TOKEN_ISSUER_KEY"

// poolTokens reads the issuer of pool tokens, and the keys that keep the
// database's key.
func (r *reader) poolTokens(c *Config) {
	cc := r.cc
	p := &c.PoolTokens
	p.Enabled = knobPoolTokens.Get(cc)
	dir := knobPasswordDirectory.Get(cc)
	// The key signs tokens. If it is set, it also keeps the database's key,
	// as pool_tokens.signing_key_file did with pool tokens off.
	// FLEETD.SEC_TOKEN_ISSUER_KEY set empty is no key, whatever the pool's.
	name := knobIssuerKey.Get(cc)
	own := scoped(cc, knobIssuerKey.Name())
	pools := configured(cc, knobIssuerKey.Name()) && !own
	switch {
	case own && name == "":
	case own && strings.Contains(name, "/"):
		r.errs = append(r.errs, fmt.Errorf("%s must name a file in %s, not %q", issuerKey, knobPasswordDirectory.Name(), name))
	case own && strings.EqualFold(name, "POOL"):
		r.errs = append(r.errs, fmt.Errorf("%s = %s would be the pool's signing key, SEC_TOKEN_POOL_SIGNING_KEY_FILE: "+
			"name a key of htc-fleetd's own", issuerKey, name))
	case own:
		p.SigningKeyFile = filepath.Join(dir, name)
	case p.Enabled && pools:
		r.errs = append(r.errs, fmt.Errorf("pool tokens need %s, the name of htc-fleetd's key in %s; "+
			"SEC_TOKEN_ISSUER_KEY without FLEETD. is the pool's, and htc-fleetd does not use it", issuerKey, knobPasswordDirectory.Name()))
	case p.Enabled:
		r.errs = append(r.errs, fmt.Errorf("pool tokens need %s, the name of htc-fleetd's key in %s", issuerKey, knobPasswordDirectory.Name()))
	case pools:
		r.warnings = append(r.warnings, fmt.Sprintf("SEC_TOKEN_ISSUER_KEY = %s is the pool's setting, and htc-fleetd does not use it; "+
			"htc-fleetd's own key is %s", name, issuerKey))
	}
	if p.Enabled {
		p.TrustDomain = knobTrustDomain.Get(cc)
	}
	p.Identity = knobPoolTokenIdentity.Get(cc)
	p.Scopes = knobPoolTokenAuthz.Get(cc)
	p.Lifetime = r.seconds(knobTokenLifetime)
	// Every key in the directory keeps the database's key. The directory is
	// htc-fleetd's if the configuration names it, or if it holds the issuer's
	// key.
	if configured(cc, knobPasswordDirectory.Name()) || p.SigningKeyFile != "" {
		c.Database.SigningKeyDir, c.Database.dirRequired = dir, p.Enabled
	}
	if configured(cc, "FLEETD_DATABASE_SIGNING_KEYS") {
		r.warnings = append(r.warnings, "FLEETD_DATABASE_SIGNING_KEYS is no longer read, and is ignored: "+
			"every key in SEC_PASSWORD_DIRECTORY keeps the database's key")
	}
}

// tokenDirectory is the knob that names the directory of the token for the
// collectors. Without FLEETD., SEC_TOKEN_DIRECTORY is the pool's setting, and
// htc-fleetd does not use it.
const tokenDirectory = Subsystem + ".SEC_TOKEN_DIRECTORY"

// advertise reads where machines are advertised. Without
// FLEETD_ADVERTISE_HOSTS, nothing is read: a pool's configuration that
// htc-fleetd includes may set COLLECTOR_HOST for its own daemons.
func (r *reader) advertise(c *Config) {
	cc := r.cc
	if !knobAdvertise.Get(cc) {
		return
	}
	a := &c.Advertise
	hosts := r.own(knobCollectorHost)
	if len(SplitCollectors(hosts)) == 0 {
		r.errs = append(r.errs, fmt.Errorf("%s needs %s", knobAdvertise.Name(), knobCollectorHost.Name()))
	}
	for _, e := range SplitCollectors(hosts) {
		c, err := ParseCollector(e)
		if err != nil {
			r.errs = append(r.errs, fmt.Errorf("%s: %w", knobCollectorHost.Name(), err))
		} else if !slices.Contains(a.Collectors, c.String()) {
			a.Collectors = append(a.Collectors, c.String())
		}
	}
	a.Interval = r.seconds(knobUpdateInterval)
	if a.Interval < Duration(time.Second) {
		r.errs = append(r.errs, fmt.Errorf("%s must be at least 1", knobUpdateInterval.Name()))
	}
	if !scoped(cc, knobTokenDirectory.Name()) && configured(cc, knobTokenDirectory.Name()) {
		r.errs = append(r.errs, fmt.Errorf("the token for the collectors is read only from %s; "+
			"%s without FLEETD. is the pool's, and htc-fleetd does not use it", tokenDirectory, knobTokenDirectory.Name()))
	}
	a.TokenDir = r.collectorToken(c)
}

// poolCheck reads whether and how often the collectors of the machines'
// pools are asked for the machines' ads.
func (r *reader) poolCheck(c *Config) {
	p := &c.PoolCheck
	if p.Enabled = knobPoolCheck.Get(r.cc); !p.Enabled {
		return
	}
	p.Interval = r.duration(knobPoolCheckInterval)
	if p.Interval < Duration(time.Minute) {
		r.errs = append(r.errs, fmt.Errorf("%s must be at least a minute", knobPoolCheckInterval.Name()))
	}
	if knobAdvertise.Get(r.cc) {
		p.TokenDir = c.Advertise.TokenDir // read and checked there
	} else {
		p.TokenDir = r.collectorToken(c)
	}
}

// collectorToken reads FLEETD.SEC_TOKEN_DIRECTORY, the directory of the
// token for the collectors.
func (r *reader) collectorToken(c *Config) string {
	cc := r.cc
	if !scoped(cc, knobTokenDirectory.Name()) {
		return ""
	}
	dir := strings.TrimSpace(knobTokenDirectory.Get(cc))
	for _, other := range []struct{ name, dir string }{
		{knobPasswordDirectory.Name(), knobPasswordDirectory.Get(cc)}, {dataDirKnob(cc), c.DataDir}, {knobZygoteDir.Name(), c.ZygoteDir},
	} {
		if overlap(dir, other.dir) {
			r.errs = append(r.errs, fmt.Errorf("%s must be a directory of its own, apart from %s", tokenDirectory, other.name))
		}
	}
	return dir
}

// dataDirKnob names the knob that gives the data directory.
func dataDirKnob(cc *condorconfig.Config) string {
	if !configured(cc, knobDataDir.Name()) && configured(cc, knobSpool.Name()) {
		return knobSpool.Name()
	}
	return knobDataDir.Name()
}

// overlap reports whether one directory is the other or is inside it.
func overlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, errA := filepath.Abs(a)
	b, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return true
	}
	inside := func(x, y string) bool {
		rel, err := filepath.Rel(y, x)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return inside(a, b) || inside(b, a)
}

// unknownKnobs warns of settings that look like htc-fleetd's but are not.
func unknownKnobs(cc *condorconfig.Config) []string {
	known := map[string]bool{}
	for _, k := range knobs {
		known[k.Name()] = true
	}
	var out []string
	for _, key := range cc.Keys() {
		name := strings.ToUpper(key)
		name = strings.TrimPrefix(name, Subsystem+".")
		if (strings.HasPrefix(name, "FLEETD_") || strings.HasPrefix(name, "FLEET_")) && !known[name] && !daemonKnob(name) &&
			name != "FLEETD_DATABASE_SIGNING_KEYS" && configured(cc, key) {
			out = append(out, key+" is not a setting of htc-fleetd, and is ignored")
		}
	}
	slices.Sort(out)
	return out
}

// daemonSettings are the settings that HTCondor has for every daemon, as
// <SUBSYS>_LOG, which condor_master and HTCondor's daemons read.
var daemonSettings = []string{"ADDRESS_FILE", "ADMIN_EMAIL", "ARGS", "ATTRS", "CLASSAD_USER_MAP_NAMES", "DAEMON_AD_FILE",
	"DAEMON_HISTORY", "DEBUG", "DEBUG_WAIT", "ENVIRONMENT", "FLAG", "KILL_CHILDREN_ON_EXIT", "LOCK", "LOG", "LOG_KEEP_OPEN",
	"MAX_FILE_DESCRIPTORS", "NOT_RESPONDING_TIMEOUT", "SUPER_ADDRESS_FILE", "TIMEOUT_MULTIPLIER", "USERID", "WAIT_FOR_DEBUGGER",
	"WATCH_FILE"}

// daemonKnob reports whether name is one of HTCondor's settings of the
// daemon FLEETD, including FLEETD_<LEVEL>_LOG.
func daemonKnob(name string) bool {
	rest, ok := strings.CutPrefix(name, Subsystem+"_")
	return ok && (slices.Contains(daemonSettings, rest) || strings.HasSuffix(rest, "_LOG"))
}

// knobNames are the knobs of the settings of the JSON form, by the settings'
// names.
var knobNames = map[string]string{
	"public_url": knobURL.Name(), "listen": knobListen.Name(), "tls_cert_file": knobCertFile.Name(),
	"tls_key_file": knobKeyFile.Name(), "behind_tls_proxy": knobBehindTLSProxy.Name(),
	"trusted_proxies": knobTrustedProxies.Name(), "data_dir": knobDataDir.Name(), "zygote_dir": knobZygoteDir.Name(),
	"release_keys": knobReleaseKeys.Name(),

	"oidc.issuer": knobIssuer.Name(), "oidc.client_id": knobClientID.Name(),
	"oidc.client_secret_file": knobClientSecretFile.Name(), "oidc.scopes": knobScopes.Name(),
	"oidc.identity_claim": knobIdentityClaim.Name(), "oidc.groups_claim": knobGroupsClaim.Name(),
	"oidc.staff_groups": knobStaffGroups.Name(), "oidc.enroll_groups": knobEnrollGroups.Name(),
	"oidc.session_idle": knobSessionIdle.Name(), "oidc.session_lifetime": knobSessionLifetime.Name(),

	"git.repository": knobRepository.Name(), "git.branch": knobBranch.Name(), "git.token_file": knobTokenFile.Name(),
	"git.token_user": knobTokenUser.Name(), "git.ssh_key_file": knobSSHKeyFile.Name(),
	"git.ssh_known_hosts_file": knobSSHKnownHostsFile.Name(), "git.webhook_secret_file": knobWebhookSecretFile.Name(),

	"pool_tokens.enabled": knobPoolTokens.Name(), "pool_tokens.signing_key_file": issuerKey,
	"pool_tokens.trust_domain": knobTrustDomain.Name(), "pool_tokens.identity": knobPoolTokenIdentity.Name(),
	"pool_tokens.scopes": knobPoolTokenAuthz.Name(), "pool_tokens.lifetime": knobTokenLifetime.Name(),

	"database.kek_file": knobKEKFile.Name(), "database.signing_key_files": knobPasswordDirectory.Name(),

	"enrollment.approval_lifetime": knobApprovalLifetime.Name(), "enrollment.max_appointment": knobMaxAppointment.Name(),

	"audit.keep_routine": knobAuditKeepRoutine.Name(), "audit.keep_people": knobAuditKeepPeople.Name(),
	"audit.keep_machines": knobAuditKeepMachines.Name(), "audit.per_machine_mb": knobAuditMachineMB.Name(),
	"audit.machines_mb": knobAuditTotalMB.Name(), "audit.read_address": knobCommandListen.Name(),

	"logs.keep": knobLogsKeep.Name(), "logs.per_machine_mb": knobLogsMachineMB.Name(), "logs.total_mb": knobLogsTotalMB.Name(),

	"activity.keep": knobActivityKeep.Name(), "activity.per_machine_mb": knobActivityMachineMB.Name(),
}

// Setting is the name of the setting that the JSON form calls name, in the
// form that c was read from.
func (c *Config) Setting(name string) string {
	if k, ok := knobNames[name]; ok && c.condor != nil {
		return k
	}
	return name
}

// HTCondor is the configuration with which the audit reader serves: the
// configuration itself, or for the JSON form the file audit.condor_config,
// read now with the subsystem FLEETD.
func (c *Config) HTCondor() (*condorconfig.Config, error) {
	if c.condor != nil {
		return c.condor, nil
	}
	cc, err := condorconfig.NewWithOptions(condorconfig.ConfigOptions{Subsystem: Subsystem, ConfigFile: c.Audit.CondorConfig})
	if err != nil {
		return nil, fmt.Errorf("audit.condor_config: %w", err)
	}
	return cc, nil
}
