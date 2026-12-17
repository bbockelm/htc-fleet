package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	condorconfig "github.com/htcondor/golang-htcondor/config"
)

// Convert reads a configuration file in JSON and returns the same
// configuration as HTCondor's, with warnings about what it leaves out. The
// HTCondor configuration that audit.condor_config names is taken in too, when
// the audit reader is on. Relative file names stay relative: the result
// belongs in the same directory.
func Convert(path string) ([]byte, []string, error) {
	file, err := decodeJSON(path)
	if err != nil {
		return nil, nil, err
	}
	w := &confWriter{set: map[string]string{}}
	fmt.Fprintf(&w.b, "# htc-fleetd's configuration, converted from %s by htc-fleetd convert-config.\n", filepath.Base(path))
	w.b.WriteString("# docs/fleetd.md describes every setting.\n")
	c := file.config()
	w.write(c)
	for _, name := range file.removed() {
		w.warnings = append(w.warnings, name+" is no longer a setting, and is left out")
	}
	if c.DefaultProfile != "" {
		w.blank()
		w.commentText(fmt.Sprintf("default_profile (%s) is not carried over: set default_profile in the repository's fleet.json.", c.DefaultProfile))
		w.warnings = append(w.warnings, "default_profile is left out: set default_profile in the repository's fleet.json")
	}
	if c.Audit.ReadAddress != "" {
		dir, err := filepath.Abs(filepath.Dir(path))
		if err != nil {
			return nil, nil, err
		}
		if err := w.security(c.Audit.CondorConfig, dir, c.PoolTokens.Enabled); err != nil {
			w.errs = append(w.errs, err)
		}
	}
	if err := errors.Join(w.errs...); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return w.b.Bytes(), w.warnings, nil
}

// confWriter writes HTCondor configuration, and remembers what it set.
type confWriter struct {
	b        bytes.Buffer
	set      map[string]string // the value of each name written, as HTCondor would read it
	errs     []error
	warnings []string
}

func (w *confWriter) write(c *Config) {
	w.comment(c.Text)
	w.blank()
	w.str(knobURL, c.PublicURL)
	w.str(knobListen, c.Listen)
	w.str(knobCertFile, c.TLSCertFile)
	w.str(knobKeyFile, c.TLSKeyFile)
	w.boolean(knobBehindTLSProxy, c.BehindTLSProxy)
	w.list(knobTrustedProxies.Name(), c.TrustedProxies, ", \t")
	w.str(knobSpool, c.DataDir)
	w.str(knobZygoteDir, c.ZygoteDir)

	o := c.OIDC
	w.section(o.Text)
	w.str(knobIssuer, o.Issuer)
	w.str(knobClientID, o.ClientID)
	w.str(knobClientSecretFile, o.ClientSecretFile)
	w.list(knobScopes.Name(), o.Scopes, ", \t")
	w.str(knobIdentityClaim, o.IdentityClaim)
	w.str(knobGroupsClaim, o.GroupsClaim)
	w.list(knobStaffGroups.Name(), o.StaffGroups, ",")
	w.list(knobEnrollGroups.Name(), o.EnrollGroups, ",")
	w.seconds(knobSessionIdle, o.SessionIdle)
	w.seconds(knobSessionLifetime, o.SessionLifetime)

	g := c.Git
	w.section(g.Text)
	w.str(knobRepository, g.Repository)
	w.str(knobBranch, g.Branch)
	w.str(knobTokenFile, g.TokenFile)
	w.str(knobTokenUser, g.TokenUser)
	w.str(knobSSHKeyFile, g.SSHKeyFile)
	w.str(knobSSHKnownHostsFile, g.SSHKnownHostsFile)
	w.str(knobWebhookSecretFile, g.WebhookSecretFile)

	w.blank()
	w.list(knobReleaseKeys.Name(), c.ReleaseKeys, ", \t")

	w.poolTokens(c)

	w.section(c.Enrollment.Text)
	w.seconds(knobApprovalLifetime, c.Enrollment.ApprovalLifetime)

	a := c.Audit
	w.section(a.Text)
	w.seconds(knobAuditKeepRoutine, a.KeepRoutine)
	w.seconds(knobAuditKeepPeople, a.KeepPeople)
	w.seconds(knobAuditKeepMachines, a.KeepMachines)
	w.integer(knobAuditMachineMB, a.PerMachineMB)
	w.integer(knobAuditTotalMB, a.MachinesMB)
	w.str(knobCommandListen, a.ReadAddress)

	l := c.Logs
	w.section(l.Text)
	w.seconds(knobLogsKeep, l.Keep)
	w.integer(knobLogsMachineMB, l.PerMachineMB)
	w.integer(knobLogsTotalMB, l.TotalMB)
}

// poolTokens writes pool_tokens and database. The signing key's file becomes
// SEC_PASSWORD_DIRECTORY and SEC_TOKEN_ISSUER_KEY, and the database's other
// keys are named in that directory where they are in it.
func (w *confWriter) poolTokens(c *Config) {
	p := c.PoolTokens
	w.section(p.Text)
	w.boolean(knobPoolTokens, p.Enabled)
	dir := ""
	if p.SigningKeyFile != "" {
		dir = filepath.Dir(p.SigningKeyFile)
		w.str(knobPasswordDirectory, dir)
		w.str(knobIssuerKey, filepath.Base(p.SigningKeyFile))
	}
	w.str(knobTrustDomain, p.TrustDomain)
	if p.Identity != "" {
		if rest, ok := strings.CutSuffix(p.Identity, "@"+p.TrustDomain); ok && p.TrustDomain != "" {
			w.line(knobPoolTokenIdentity.Name(), rest+"@$(TRUST_DOMAIN)", p.Identity)
		} else {
			w.str(knobPoolTokenIdentity, p.Identity)
		}
	}
	w.list(knobPoolTokenAuthz.Name(), p.Scopes, ", \t")
	w.seconds(knobTokenLifetime, p.Lifetime)

	d := c.Database
	w.section(d.Text)
	w.str(knobKEKFile, d.KEKFile)
	if d.SigningKeyFiles != nil {
		names := make([]string, len(d.SigningKeyFiles))
		for i, f := range d.SigningKeyFiles {
			switch {
			case dir != "" && filepath.Dir(f) == dir:
				names[i] = filepath.Base(f)
			case !strings.Contains(f, "/"):
				// Without a slash it would be a name in SEC_PASSWORD_DIRECTORY.
				names[i] = "./" + f
			default:
				names[i] = f
			}
		}
		w.list(knobDatabaseSigningKeys.Name(), names, ", \t")
	}
}

// security takes in the HTCondor configuration of the audit reader, which in
// the condor form is this configuration itself. A setting that the two would
// give different values is an error.
func (w *confWriter) security(file, dir string, tokens bool) error {
	if file == "" {
		file = "/etc/condor/condor_config"
	} else if !filepath.IsAbs(file) {
		file = filepath.Join(dir, file)
	}
	old, err := condorconfig.NewWithOptions(condorconfig.ConfigOptions{Subsystem: Subsystem, ConfigFile: file})
	if err != nil {
		return fmt.Errorf("audit.condor_config: %w", err)
	}
	var errs []error
	for _, k := range knobs {
		name := k.Name()
		ours, have := w.set[name]
		theirs, _ := old.Get(name)
		switch {
		case configured(old, name) && !have && (tokens || !forTokens(name)):
			errs = append(errs, fmt.Errorf("%s sets %s, which would then be a setting of htc-fleetd as well; "+
				"set it in the result with FLEETD.%s, or convert by hand", file, name, name))
		case configured(old, name) && !sameValue(ours, theirs):
			errs = append(errs, fmt.Errorf("%s is %q here and %q in %s, and the result has one value; convert by hand",
				name, ours, theirs, file))
		case have && isSecurity(name) && !sameValue(ours, theirs):
			w.warnings = append(w.warnings, fmt.Sprintf("%s = %s applies to the audit reader as well, for which it was %q",
				name, ours, theirs))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	w.blank()
	if files := old.Files(); len(files) != 1 || len(old.Commands()) != 0 {
		w.commentText("The security settings of the audit reader, which were audit.condor_config.")
		fmt.Fprintf(&w.b, "include : %s\n", file)
		return nil
	}
	data, err := os.ReadFile(file) //nolint:gosec // the operator names the file
	if err != nil {
		return err
	}
	w.commentText(fmt.Sprintf("The security settings of the audit reader, from %s (audit.condor_config).", file))
	w.b.Write(data)
	if len(data) > 0 && data[len(data)-1] != '\n' {
		w.b.WriteByte('\n')
	}
	return nil
}

// forTokens reports whether name matters to htc-fleetd only for pool tokens.
func forTokens(name string) bool {
	return name == knobTrustDomain.Name() || name == knobPasswordDirectory.Name() || name == knobTokenLifetime.Name()
}

// isSecurity reports whether name is a setting with which the audit reader
// authenticates.
func isSecurity(name string) bool {
	return name == knobPasswordDirectory.Name() || name == knobTrustDomain.Name() || strings.HasPrefix(name, "AUTH_SSL_")
}

// sameValue compares values as numbers if both are numbers.
func sameValue(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if x, err := condorconfig.ParseInteger(a); err == nil {
		if y, err := condorconfig.ParseInteger(b); err == nil {
			return x == y
		}
	}
	return a == b
}

func (w *confWriter) blank() {
	if w.b.Len() > 0 && !bytes.HasSuffix(w.b.Bytes(), []byte("\n\n")) {
		w.b.WriteByte('\n')
	}
}

// section starts the settings of a part of the JSON form.
func (w *confWriter) section(comment json.RawMessage) {
	w.blank()
	w.comment(comment)
}

// comment writes a "//" member as comments.
func (w *confWriter) comment(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var one string
	var many []string
	switch {
	case json.Unmarshal(raw, &one) == nil:
		w.commentText(one)
	case json.Unmarshal(raw, &many) == nil:
		for _, s := range many {
			w.commentText(s)
		}
	default:
		w.commentText(string(raw))
	}
}

// commentText writes s as comment lines of at most about 100 columns.
func (w *confWriter) commentText(s string) {
	line := "#"
	for _, word := range strings.Fields(s) {
		if len(line)+1+len(word) > 100 && line != "#" {
			w.b.WriteString(line + "\n")
			line = "#"
		}
		line += " " + word
	}
	w.b.WriteString(line + "\n")
}

// macro is the start of anything HTCondor would expand in a value.
var macro = regexp.MustCompile(`\$[A-Za-z_]*\(`)

// line writes name = text, where text is HTCondor's spelling of value.
func (w *confWriter) line(name, text, value string) {
	w.set[name] = value
	fmt.Fprintf(&w.b, "%s = %s\n", name, text)
}

// literal writes a value that HTCondor must read as written.
func (w *confWriter) literal(name, v string) {
	switch {
	case strings.ContainsAny(v, "\r\n"), strings.HasSuffix(v, `\`), v != strings.TrimSpace(v), macro.MatchString(v):
		w.errs = append(w.errs, fmt.Errorf("%s: %q cannot be written as it is in HTCondor's configuration; convert by hand", name, v))
	default:
		w.line(name, v, v)
	}
}

func (w *confWriter) str(k condorconfig.StringKnob, v string) {
	if v != "" {
		w.literal(k.Name(), v)
	}
}

func (w *confWriter) boolean(k condorconfig.BoolKnob, v bool) {
	if v {
		w.line(k.Name(), "True", "True")
	}
}

func (w *confWriter) integer(k condorconfig.IntKnob, v int) {
	if v != 0 {
		w.line(k.Name(), strconv.Itoa(v), strconv.Itoa(v))
	}
}

func (w *confWriter) seconds(k condorconfig.SecondsKnob, d Duration) {
	if d == 0 {
		return
	}
	text, err := secondsText(d.D())
	if err != nil {
		w.errs = append(w.errs, fmt.Errorf("%s: %w", k.Name(), err))
		return
	}
	w.line(k.Name(), text, strconv.FormatInt(int64(d.D()/time.Second), 10))
}

// secondsText writes a time as HTCondor does: seconds, by the hour or minute
// where they are whole, and by the day from three days. HTCondor defines only
// $(MINUTE) and $(HOUR).
func secondsText(d time.Duration) (string, error) {
	if d%time.Second != 0 {
		return "", fmt.Errorf("%v is not a whole number of seconds", d)
	}
	s := int64(d / time.Second)
	switch {
	case s == 0:
		return "0", nil
	case s%(24*3600) == 0 && s >= 3*24*3600:
		return fmt.Sprintf("%d * 24 * $(HOUR)", s/(24*3600)), nil
	case s%3600 == 0:
		return fmt.Sprintf("%d * $(HOUR)", s/3600), nil
	case s%60 == 0:
		return fmt.Sprintf("%d * $(MINUTE)", s/60), nil
	}
	return strconv.FormatInt(s, 10), nil
}

// list writes a list. HTCondor splits it at any of seps; a list whose
// entries could not be split back is written as a JSON array, which the
// list knobs also read.
func (w *confWriter) list(name string, v []string, seps string) {
	switch {
	case v == nil:
		return
	case len(v) == 0:
		w.line(name, "[]", "[]")
		return
	}
	plain := !strings.HasPrefix(v[0], "[")
	for _, s := range v {
		if s == "" || s != strings.TrimSpace(s) || strings.ContainsAny(s, seps) {
			plain = false
		}
	}
	if plain {
		w.literal(name, strings.Join(v, ", "))
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		w.errs = append(w.errs, err)
		return
	}
	w.literal(name, string(b))
}
