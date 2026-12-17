package config

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"

	condorconfig "github.com/htcondor/golang-htcondor/config"
)

// Subsystem is htc-fleetd's subsystem name in HTCondor's configuration, as
// in FLEETD.SPOOL and ALLOW_AUDIT_FLEETD.
const Subsystem = "FLEETD"

// Load reads and checks a configuration file. It is HTCondor configuration,
// unless its name ends in .json: then it is the JSON form of earlier
// releases. Relative file names are taken from the file's directory.
func Load(path string) (*Config, error) {
	if !strings.EqualFold(filepath.Ext(path), ".json") {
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

func loadCondor(path string) (*Config, error) {
	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	cc, err := condorconfig.NewWithOptions(condorconfig.ConfigOptions{ConfigFile: path, Subsystem: Subsystem})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c, err := fromCondor(cc, dir)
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

// reader reads knobs from one configuration and keeps their errors.
type reader struct {
	cc   *condorconfig.Config
	dir  string
	errs []error
}

// path is a file name, taken from the configuration file's directory.
func (r *reader) path(s string) string {
	if s != "" && !filepath.IsAbs(s) {
		return filepath.Join(r.dir, s)
	}
	return s
}

// own is k's value if the configuration sets it, and "" if HTCondor's
// default would apply.
func (r *reader) own(k condorconfig.StringKnob) string {
	if !configured(r.cc, k.Name()) {
		return ""
	}
	return k.Get(r.cc)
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
func fromCondor(cc *condorconfig.Config, dir string) (*Config, error) {
	r := &reader{cc: cc, dir: dir}
	cc.SetKnobErrorHandler(func(k condorconfig.Knob, raw string, err error) {
		r.errs = append(r.errs, fmt.Errorf("%s = %s: %w", k.Name(), raw, err))
	})
	defer cc.SetKnobErrorHandler(nil)
	c := &Config{
		PublicURL:      knobURL.Get(cc),
		Listen:         knobListen.Get(cc),
		TLSCertFile:    r.path(r.own(knobCertFile)),
		TLSKeyFile:     r.path(r.own(knobKeyFile)),
		BehindTLSProxy: knobBehindTLSProxy.Get(cc),
		TrustedProxies: knobTrustedProxies.Get(cc),
		DataDir:        r.path(r.own(knobSpool)),
		ZygoteDir:      r.path(knobZygoteDir.Get(cc)),
		OIDC: OIDC{
			Issuer:           knobIssuer.Get(cc),
			ClientID:         knobClientID.Get(cc),
			ClientSecretFile: r.path(knobClientSecretFile.Get(cc)),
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
			TokenFile:         r.path(knobTokenFile.Get(cc)),
			TokenUser:         knobTokenUser.Get(cc),
			SSHKeyFile:        r.path(knobSSHKeyFile.Get(cc)),
			SSHKnownHostsFile: r.path(knobSSHKnownHostsFile.Get(cc)),
			WebhookSecretFile: r.path(knobWebhookSecretFile.Get(cc)),
		},
		Database:   Database{KEKFile: r.path(knobKEKFile.Get(cc))},
		Enrollment: Enrollment{ApprovalLifetime: r.seconds(knobApprovalLifetime)},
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
	for _, k := range knobReleaseKeys.Get(cc) {
		// Base64 may look like a path, but a key's written form has a colon.
		if !strings.Contains(k, ":") {
			k = r.path(k)
		}
		c.ReleaseKeys = append(c.ReleaseKeys, k)
	}
	r.poolTokens(c)
	c.warnings = unknownKnobs(cc)
	return c, errors.Join(r.errs...)
}

// poolTokens reads the issuer of pool tokens, and the keys that keep the
// database's key.
func (r *reader) poolTokens(c *Config) {
	cc := r.cc
	p := &c.PoolTokens
	p.Enabled = knobPoolTokens.Get(cc)
	dir := knobPasswordDirectory.Get(cc)
	// The key signs tokens; if it is set, it also keeps the database's key,
	// as pool_tokens.signing_key_file did with pool tokens off. HTCondor's
	// default, POOL, is refused for tokens and is no database key.
	if p.Enabled || configured(cc, knobIssuerKey.Name()) {
		switch name := knobIssuerKey.Get(cc); {
		case name == "" || strings.Contains(name, "/"):
			r.errs = append(r.errs, fmt.Errorf("%s must name a file in %s, not %q", knobIssuerKey.Name(), knobPasswordDirectory.Name(), name))
		default:
			p.SigningKeyFile = r.path(filepath.Join(dir, name))
		}
	}
	if p.Enabled || configured(cc, knobTrustDomain.Name()) {
		p.TrustDomain = knobTrustDomain.Get(cc)
	}
	p.Identity = knobPoolTokenIdentity.Get(cc)
	p.Scopes = knobPoolTokenAuthz.Get(cc)
	p.Lifetime = r.seconds(knobTokenLifetime)
	for _, k := range knobDatabaseSigningKeys.Get(cc) {
		if !strings.Contains(k, "/") {
			k = filepath.Join(dir, k)
		}
		c.Database.SigningKeyFiles = append(c.Database.SigningKeyFiles, r.path(k))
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
		if (strings.HasPrefix(name, "FLEETD_") || strings.HasPrefix(name, "FLEET_")) && !known[name] && configured(cc, key) {
			out = append(out, key+" is not a setting of htc-fleetd, and is ignored")
		}
	}
	slices.Sort(out)
	return out
}

// condorNames turns the names of JSON settings in Finish's errors into the
// names of knobs. The longest come first: at each place, the first that
// matches wins.
var condorNames = strings.NewReplacer(
	"the sizes in audit and logs must be positive",
	knobAuditMachineMB.Name()+" and "+knobLogsMachineMB.Name()+" must be positive",
	"git: an ssh repository needs ssh_key_file and ssh_known_hosts_file",
	"an ssh repository needs "+knobSSHKeyFile.Name()+" and "+knobSSHKnownHostsFile.Name(),
	"oidc: a group has no name", knobStaffGroups.Name()+" or "+knobEnrollGroups.Name()+": a group has no name",
	"oidc.identity_claim", knobIdentityClaim.Name(),
	"oidc.session_lifetime", knobSessionLifetime.Name(),
	"oidc.staff_groups", knobStaffGroups.Name(),
	"oidc.session_idle", knobSessionIdle.Name(),
	"oidc.client_id", knobClientID.Name(),
	"oidc.issuer", knobIssuer.Name(),
	"git.repository", knobRepository.Name(),
	"git.token_file", knobTokenFile.Name(),
	"git.branch", knobBranch.Name(),
	"database.signing_key_files", knobDatabaseSigningKeys.Name(),
	"database.kek_file", knobKEKFile.Name(),
	"enrollment.approval_lifetime", knobApprovalLifetime.Name(),
	"audit.keep_routine", knobAuditKeepRoutine.Name(),
	"audit.keep_people", knobAuditKeepPeople.Name(),
	"audit.keep_machines", knobAuditKeepMachines.Name(),
	"audit.machines_mb", knobAuditTotalMB.Name(),
	"audit.read_address", knobCommandListen.Name(),
	"logs.total_mb", knobLogsTotalMB.Name(),
	"logs.keep", knobLogsKeep.Name(),
	"behind_tls_proxy", knobBehindTLSProxy.Name(),
	"trusted_proxies", knobTrustedProxies.Name(),
	"tls_cert_file", knobCertFile.Name(),
	"tls_key_file", knobKeyFile.Name(),
	"release_keys", knobReleaseKeys.Name(),
	"pool_tokens: ", "pool tokens: ",
	"public_url", knobURL.Name(),
	"data_dir", knobSpool.Name(),
	"listen: ", knobListen.Name()+": ",
)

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
