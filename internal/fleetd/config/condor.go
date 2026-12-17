package config

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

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
		return nil, fmt.Errorf("%s: %s", path, condorNames.Replace(err.Error()))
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
		DataDir:        r.own(knobSpool),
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
			SessionIdle:      r.seconds(knobSessionIdle),
			SessionLifetime:  r.seconds(knobSessionLifetime),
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
		Enrollment:  Enrollment{ApprovalLifetime: r.seconds(knobApprovalLifetime)},
		Audit: Audit{
			KeepRoutine:  r.seconds(knobAuditKeepRoutine),
			KeepPeople:   r.seconds(knobAuditKeepPeople),
			KeepMachines: r.seconds(knobAuditKeepMachines),
			PerMachineMB: r.mb(knobAuditMachineMB),
			MachinesMB:   r.mb(knobAuditTotalMB),
			ReadAddress:  knobCommandListen.Get(cc),
		},
		Logs: Logs{
			Keep:         r.seconds(knobLogsKeep),
			PerMachineMB: r.mb(knobLogsMachineMB),
			TotalMB:      r.mb(knobLogsTotalMB),
		},
		condor: cc,
	}
	r.poolTokens(c)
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
	for _, k := range knobDatabaseSigningKeys.Get(cc) {
		switch {
		case strings.EqualFold(k, "POOL"):
			r.errs = append(r.errs, fmt.Errorf("%s: POOL would be the pool's signing key, SEC_TOKEN_POOL_SIGNING_KEY_FILE: "+
				"give the path of a key file", knobDatabaseSigningKeys.Name()))
			continue
		case !strings.Contains(k, "/"):
			k = filepath.Join(dir, k)
		}
		c.Database.SigningKeyFiles = append(c.Database.SigningKeyFiles, k)
	}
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
		if (strings.HasPrefix(name, "FLEETD_") || strings.HasPrefix(name, "FLEET_")) && !known[name] && !daemonKnob(name) && configured(cc, key) {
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
	"trusted_proxies": knobTrustedProxies.Name(), "data_dir": knobSpool.Name(), "zygote_dir": knobZygoteDir.Name(),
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

	"database.kek_file": knobKEKFile.Name(), "database.signing_key_files": knobDatabaseSigningKeys.Name(),

	"enrollment.approval_lifetime": knobApprovalLifetime.Name(),

	"audit.keep_routine": knobAuditKeepRoutine.Name(), "audit.keep_people": knobAuditKeepPeople.Name(),
	"audit.keep_machines": knobAuditKeepMachines.Name(), "audit.per_machine_mb": knobAuditMachineMB.Name(),
	"audit.machines_mb": knobAuditTotalMB.Name(), "audit.read_address": knobCommandListen.Name(),

	"logs.keep": knobLogsKeep.Name(), "logs.per_machine_mb": knobLogsMachineMB.Name(), "logs.total_mb": knobLogsTotalMB.Name(),
}

// Setting is the name of the setting that the JSON form calls name, in the
// form that c was read from.
func (c *Config) Setting(name string) string {
	if k, ok := knobNames[name]; ok && c.condor != nil {
		return k
	}
	return name
}

// condorNames turns the names of JSON settings in Finish's errors into the
// names of knobs. At each place the first that matches wins, so the phrases
// come first and then the names, longest first. "listen" alone is also part
// of other words.
var condorNames = func() *strings.Replacer {
	pairs := []string{
		"the sizes in audit and logs must be positive",
		knobAuditMachineMB.Name() + " and " + knobLogsMachineMB.Name() + " must be positive",
		"git: an ssh repository needs ssh_key_file and ssh_known_hosts_file",
		"an ssh repository needs " + knobSSHKeyFile.Name() + " and " + knobSSHKnownHostsFile.Name(),
		"oidc: a group has no name", knobStaffGroups.Name() + " or " + knobEnrollGroups.Name() + ": a group has no name",
		"pool_tokens: ", "pool tokens: ",
		"listen: ", knobListen.Name() + ": ",
	}
	names := slices.Collect(maps.Keys(knobNames))
	slices.SortFunc(names, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	for _, n := range names {
		if n != "listen" {
			pairs = append(pairs, n, knobNames[n])
		}
	}
	return strings.NewReplacer(pairs...)
}()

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
