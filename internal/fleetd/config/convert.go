package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	condorconfig "github.com/htcondor/golang-htcondor/config"
)

// Convert reads a configuration file in JSON and returns the same
// configuration as HTCondor's, with warnings about what it leaves out. When
// the audit reader is on, the HTCondor configuration that
// audit.condor_config names comes first: the result is also the reader's
// configuration. Relative file names become absolute.
func Convert(path string) ([]byte, []string, error) {
	file, err := decodeJSON(path)
	if err != nil {
		return nil, nil, err
	}
	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, nil, err
	}
	c := file.config()
	c.resolve(dir)
	w := &confWriter{set: map[string]string{}, dbKeys: c.PoolTokens.SigningKeyFile != "" || len(c.Database.SigningKeyFiles) > 0}
	fmt.Fprintf(&w.b, "# htc-fleetd's configuration, converted from %s by htc-fleetd convert-config.\n", filepath.Base(path))
	w.b.WriteString("# docs/fleetd.md describes every setting.\n")
	var old *condorconfig.Config
	oldFile := c.Audit.CondorConfig
	if c.Audit.ReadAddress != "" {
		if oldFile == "" {
			oldFile = "/etc/condor/condor_config"
		}
		if old, err = condorconfig.NewWithOptions(condorconfig.ConfigOptions{Subsystem: Subsystem, ConfigFile: oldFile}); err != nil {
			return nil, nil, fmt.Errorf("audit.condor_config: %w", err)
		}
		if err := w.reader(old, oldFile); err != nil {
			return nil, nil, err
		}
	}
	w.write(c)
	for _, name := range file.removed() {
		w.warnings = append(w.warnings, name+" is no longer a setting, and is left out")
	}
	if c.DefaultProfile != "" {
		w.blank()
		w.commentText(fmt.Sprintf("default_profile (%s) is not carried over: set FLEET_DEFAULT_PROFILE in the repository's fleet.conf.", c.DefaultProfile))
		w.warnings = append(w.warnings, "default_profile is left out: set FLEET_DEFAULT_PROFILE in the repository's fleet.conf")
	}
	w.keyDirectory(c, dir, old != nil)
	if old != nil && len(w.errs) == 0 {
		w.check(old, oldFile, c.PoolTokens.Enabled)
	}
	if err := errors.Join(w.errs...); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return w.b.Bytes(), w.warnings, nil
}

// confWriter writes HTCondor configuration, and remembers what it set.
type confWriter struct {
	b        bytes.Buffer
	set      map[string]string    // the value of each knob written, as HTCondor would read it
	scope    bool                 // write HTCondor's own knobs as FLEETD.NAME
	copied   *condorconfig.Config // the reader's configuration, copied in above
	dbKeys   bool                 // the JSON form keeps the database's key under signing keys
	errs     []error
	warnings []string
}

func (w *confWriter) write(c *Config) {
	w.blank()
	w.comment(c.Text)
	w.blank()
	w.str(knobURL, c.PublicURL)
	w.str(knobListen, c.Listen)
	w.fileOrNone(knobCertFile, c.TLSCertFile)
	w.fileOrNone(knobKeyFile, c.TLSKeyFile)
	w.boolean(knobBehindTLSProxy, c.BehindTLSProxy)
	w.list(knobTrustedProxies.Name(), c.TrustedProxies, ", \t")
	w.str(knobDataDir, c.DataDir)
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
	w.duration(knobSessionIdle, o.SessionIdle)
	w.duration(knobSessionLifetime, o.SessionLifetime)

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
	w.duration(knobApprovalLifetime, c.Enrollment.ApprovalLifetime)

	a := c.Audit
	w.section(a.Text)
	w.duration(knobAuditKeepRoutine, a.KeepRoutine)
	w.duration(knobAuditKeepPeople, a.KeepPeople)
	w.duration(knobAuditKeepMachines, a.KeepMachines)
	w.integer(knobAuditMachineMB, a.PerMachineMB)
	w.integer(knobAuditTotalMB, a.MachinesMB)
	w.str(knobCommandListen, a.ReadAddress)

	l := c.Logs
	w.section(l.Text)
	w.duration(knobLogsKeep, l.Keep)
	w.integer(knobLogsMachineMB, l.PerMachineMB)
	w.integer(knobLogsTotalMB, l.TotalMB)
}

// poolTokens writes pool_tokens and database. The signing key's file becomes
// SEC_PASSWORD_DIRECTORY and FLEETD.SEC_TOKEN_ISSUER_KEY, and the database's
// other keys are named in that directory where they are in it. The trust
// domain is written only for pool tokens: it is the audit reader's too.
func (w *confWriter) poolTokens(c *Config) {
	p := c.PoolTokens
	w.section(p.Text)
	w.boolean(knobPoolTokens, p.Enabled)
	dir := ""
	if f := p.SigningKeyFile; f != "" {
		if strings.EqualFold(filepath.Base(f), "POOL") {
			w.errs = append(w.errs, fmt.Errorf("pool_tokens.signing_key_file %s: SEC_TOKEN_ISSUER_KEY = POOL would be the pool's "+
				"signing key, SEC_TOKEN_POOL_SIGNING_KEY_FILE; give the key another name, or list it in database.signing_key_files", f))
		}
		dir = filepath.Dir(f)
		w.str(knobPasswordDirectory, dir)
		w.literalAs(knobIssuerKey.Name(), issuerKey, filepath.Base(f))
	} else if w.scope {
		w.lineAs(knobIssuerKey.Name(), issuerKey, "", "")
	}
	if p.Enabled {
		w.str(knobTrustDomain, p.TrustDomain)
	}
	if p.Identity != "" {
		if rest, ok := strings.CutSuffix(p.Identity, "@"+p.TrustDomain); ok && p.Enabled && p.TrustDomain != "" {
			w.line(knobPoolTokenIdentity.Name(), rest+"@$(TRUST_DOMAIN)", p.Identity)
		} else {
			w.str(knobPoolTokenIdentity, p.Identity)
		}
	}
	w.list(knobPoolTokenAuthz.Name(), p.Scopes, ", \t")
	if p.Lifetime == 0 && w.scope {
		p.Lifetime = Duration(knobTokenLifetime.Default())
	}
	w.seconds(knobTokenLifetime, p.Lifetime)

	d := c.Database
	w.section(d.Text)
	w.str(knobKEKFile, d.KEKFile)
	w.databaseKeys(c, dir)
}

// databaseKeys writes database.signing_key_files, which in the HTCondor form
// are every key in SEC_PASSWORD_DIRECTORY. Each must be in that directory,
// which is the signing key's if there is one.
func (w *confWriter) databaseKeys(c *Config, dir string) {
	files := c.Database.SigningKeyFiles
	if len(files) == 0 {
		return
	}
	if dir == "" {
		dir = filepath.Dir(files[0])
		w.str(knobPasswordDirectory, dir)
	}
	listed := map[string]bool{c.PoolTokens.SigningKeyFile: true}
	for _, f := range files {
		listed[f] = true
		if filepath.Dir(f) != dir {
			w.errs = append(w.errs, fmt.Errorf("database.signing_key_files %s: the database's key is kept under the keys in "+
				"SEC_PASSWORD_DIRECTORY, %s; move the file there, and convert again", f, dir))
		}
	}
	d := Database{SigningKeyDir: dir}
	others, err := d.DirectoryKeys()
	if err != nil {
		w.errs = append(w.errs, fmt.Errorf("database.signing_key_files: %w", err))
		return
	}
	for _, f := range others {
		if !listed[f] {
			w.warnings = append(w.warnings, fmt.Sprintf("%s in SEC_PASSWORD_DIRECTORY will keep the database's key as well", f))
		}
	}
}

// reader writes the configuration of the audit reader, which comes first so
// that htc-fleetd's settings take the place of any of the same name. A file
// that reads no other is copied in, and any other is included. HTCondor reads
// the files of an included LOCAL_CONFIG_DIR or LOCAL_CONFIG_FILE after the
// whole of this one, so each of HTCondor's own knobs that htc-fleetd reads
// is then written as FLEETD.NAME, with its default where the JSON form has
// none: those files change it only by setting FLEETD.NAME.
func (w *confWriter) reader(old *condorconfig.Config, file string) error {
	w.blank()
	if len(old.Files()) != 1 || len(old.Commands()) != 0 || configured(old, "LOCAL_CONFIG_DIR") || configured(old, "LOCAL_CONFIG_FILE") {
		w.scope = true
		w.commentText(fmt.Sprintf("The audit reader's security settings (audit.condor_config). They come first, so that the "+
			"settings below take the place of any of the same name. Those that are also HTCondor's are written as FLEETD.NAME: "+
			"the files that %s reads after this file change them only by setting FLEETD.NAME.", file))
		fmt.Fprintf(&w.b, "include : %s\n", file)
		return nil
	}
	data, err := os.ReadFile(file) //nolint:gosec // the operator names the file
	if err != nil {
		return err
	}
	w.copied = old
	w.commentText(fmt.Sprintf("The audit reader's security settings, from %s (audit.condor_config). They come first, so "+
		"that the settings below take the place of any of the same name; those that they already give are not repeated.", file))
	w.b.Write(data)
	if len(data) > 0 && data[len(data)-1] != '\n' {
		w.b.WriteByte('\n')
	}
	return nil
}

// keyDirectory checks that the signing key's directory, which becomes
// SEC_PASSWORD_DIRECTORY, holds no other file of htc-fleetd's: the audit
// reader takes each file in it for a signing key.
func (w *confWriter) keyDirectory(c *Config, configDir string, reader bool) {
	if c.PoolTokens.SigningKeyFile == "" {
		return
	}
	dir := filepath.Dir(c.PoolTokens.SigningKeyFile)
	others := []string{configDir, c.DataDir, c.ZygoteDir}
	for _, f := range []string{c.TLSCertFile, c.TLSKeyFile, c.OIDC.ClientSecretFile, c.Git.TokenFile, c.Git.SSHKeyFile,
		c.Git.SSHKnownHostsFile, c.Git.WebhookSecretFile, c.Database.KEKFile, c.Audit.CondorConfig} {
		if f != "" {
			others = append(others, filepath.Dir(f))
		}
	}
	if !slices.Contains(others, dir) {
		return
	}
	msg := fmt.Sprintf("pool_tokens.signing_key_file is in %s, which holds other files of htc-fleetd's; as "+
		"SEC_PASSWORD_DIRECTORY it is where the audit reader looks for signing keys, and it takes each file there for one. "+
		"Move the key to a directory of its own, such as %s", dir, filepath.Join(dir, "pool")+string(filepath.Separator))
	if reader {
		w.errs = append(w.errs, errors.New(msg+", and convert again"))
		return
	}
	w.warnings = append(w.warnings, msg+", before FLEETD_COMMAND_LISTEN_ADDR is set")
}

// check reads the result as htc-fleetd and its audit reader will. Every
// setting of htc-fleetd's must be the value written, and every one that was
// left out must not be set, but for those of pool tokens while they are off.
// The audit reader's settings must be those of old, whether old set them or
// left them to HTCondor's defaults.
func (w *confWriter) check(old *condorconfig.Config, oldFile string, tokens bool) {
	tmp, err := os.MkdirTemp("", "htc-fleetd-convert-")
	if err != nil {
		w.errs = append(w.errs, err)
		return
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	f := filepath.Join(tmp, "htc-fleetd.conf")
	if err := os.WriteFile(f, w.b.Bytes(), 0o600); err != nil {
		w.errs = append(w.errs, err)
		return
	}
	res, err := condorconfig.NewWithOptions(condorconfig.ConfigOptions{ConfigFile: f, Subsystem: Subsystem})
	if err != nil {
		w.errs = append(w.errs, err)
		return
	}
	for _, k := range knobs {
		name := k.Name()
		ours, have := w.set[name]
		got, _ := res.Get(name)
		set, o := configured(res, name), origin(res, name)
		if name == knobIssuerKey.Name() {
			set = scoped(res, name)
		}
		switch {
		case have && !sameValue(ours, got):
			w.errs = append(w.errs, fmt.Errorf("%s in %s would be %q, not %q; convert by hand", o.Param, o, got, ours))
		case have:
		case name == knobSpool.Name() && w.set[knobDataDir.Name()] != "":
			// FLEETD_DATA_DIR wins over it.
		case set && strings.HasPrefix(name, "AUTH_SSL_"):
			w.errs = append(w.errs, fmt.Errorf("%s in %s would also turn on https for htc-fleetd's web listener, "+
				"which the JSON configuration does not; convert by hand", o.Param, o))
		case set && (tokens || !forTokens(name)):
			w.errs = append(w.errs, fmt.Errorf("%s in %s would be a setting of htc-fleetd's as well; convert by hand", o.Param, o))
		}
	}
	names := map[string]bool{}
	for _, cc := range []*condorconfig.Config{old, res} {
		for _, key := range cc.Keys() {
			if key = strings.TrimPrefix(strings.ToUpper(key), Subsystem+"."); readerSetting(key) {
				names[key] = true
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		was, _ := old.Get(name)
		now, _ := res.Get(name)
		if sameValue(was, now) {
			continue
		}
		msg := fmt.Sprintf("%s is %q for the audit reader with %s, and would be %q", name, was, oldFile, now)
		if _, ok := w.set[name]; ok {
			line := strings.TrimSpace(fmt.Sprintf("%s.%s = %s", Subsystem, name, now))
			w.errs = append(w.errs, fmt.Errorf("%s: if the audit reader is to have %q as well, add the line %q to %s and "+
				"convert again; otherwise convert by hand", msg, now, line, oldFile))
		} else {
			w.errs = append(w.errs, fmt.Errorf("%s, from the settings written; convert by hand", msg))
		}
	}
	c, err := fromCondor(res)
	if err != nil {
		w.errs = append(w.errs, err)
		return
	}
	w.warnings = append(w.warnings, c.warnings...)
	if dir := c.Database.SigningKeyDir; dir != "" && !w.dbKeys {
		w.warnings = append(w.warnings, fmt.Sprintf("SEC_PASSWORD_DIRECTORY is %s for the audit reader; every key there "+
			"will keep the database's key as well", dir))
	}
}

// origin is where name's value comes from.
func origin(cc *condorconfig.Config, name string) condorconfig.Origin {
	o, _ := cc.Origin(name)
	return o
}

// forTokens reports whether name matters to htc-fleetd only for pool tokens.
func forTokens(name string) bool {
	return name == knobTrustDomain.Name() || name == knobPasswordDirectory.Name() || name == knobTokenLifetime.Name()
}

// readerSetting reports whether the audit reader reads name, as
// golang-htcondor's server and authorization do.
func readerSetting(name string) bool {
	switch name {
	case knobIssuerKey.Name(), knobTokenLifetime.Name():
		// Settings for issuing tokens, which the reader does not.
		return false
	case "TRUST_DOMAIN", "UID_DOMAIN", "CERTIFICATE_MAPFILE":
		return true
	}
	for _, p := range []string{"SEC_", "ALLOW_", "DENY_", "AUTH_", "SCITOKENS_"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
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

// line writes knob = text, where text is HTCondor's spelling of value.
func (w *confWriter) line(knob, text, value string) {
	name := knob
	if w.scope && !strings.HasPrefix(knob, "FLEETD_") && !strings.HasPrefix(knob, "FLEET_") {
		name = Subsystem + "." + knob
	}
	w.lineAs(knob, name, text, value)
}

// lineAs writes knob as name, unless the reader's configuration, copied in
// above, already gives it value.
func (w *confWriter) lineAs(knob, name, text, value string) {
	w.set[knob] = value
	if w.given(knob, name, value) {
		return
	}
	fmt.Fprintln(&w.b, strings.TrimSpace(name+" = "+text))
}

// given reports whether the copied configuration sets knob to value, as
// htc-fleetd reads it: as FLEETD.knob if name is.
func (w *confWriter) given(knob, name, value string) bool {
	if w.copied == nil || !configured(w.copied, knob) ||
		(strings.HasPrefix(strings.ToUpper(name), Subsystem+".") && !scoped(w.copied, knob)) {
		return false
	}
	v, _ := w.copied.Get(knob)
	return sameValue(v, value)
}

// literal writes a value that HTCondor must read as written.
func (w *confWriter) literal(knob, v string) {
	if w.writable(knob, v) {
		w.line(knob, v, v)
	}
}

// literalAs writes knob as name, with a value that HTCondor must read as
// written.
func (w *confWriter) literalAs(knob, name, v string) {
	if w.writable(knob, v) {
		w.lineAs(knob, name, v, v)
	}
}

func (w *confWriter) writable(knob, v string) bool {
	if strings.ContainsAny(v, "\r\n") || strings.HasSuffix(v, `\`) || v != strings.TrimSpace(v) || macro.MatchString(v) {
		w.errs = append(w.errs, fmt.Errorf("%s: %q cannot be written as it is in HTCondor's configuration; convert by hand", knob, v))
		return false
	}
	return true
}

func (w *confWriter) str(k condorconfig.StringKnob, v string) {
	if v != "" {
		w.literal(k.Name(), v)
	}
}

// fileOrNone writes a file name or, with the reader's configuration included,
// that there is none, so that no file read later names one.
func (w *confWriter) fileOrNone(k condorconfig.StringKnob, v string) {
	if v == "" && w.scope {
		w.line(k.Name(), "", "")
		return
	}
	w.str(k, v)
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

func (w *confWriter) duration(k condorconfig.DurationKnob, d Duration) {
	if d == 0 {
		return
	}
	text := FormatDuration(d.D())
	w.line(k.Name(), text, text)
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
