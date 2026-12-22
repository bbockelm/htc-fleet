package agent

import (
	"crypto/sha256"
	"crypto/x509"
	_ "embed" // for the defaults
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
	condorconfig "github.com/htcondor/golang-htcondor/config"
)

// The configuration in HTCondor's language. ConfigFile names ConfigDir in
// LOCAL_CONFIG_DIR; install writes InstallConf there, and the release keys it
// was given to KeysDir.
const (
	ConfigFile  = "/etc/htc-zygote/htc-zygote.conf"
	ConfigDir   = "/etc/htc-zygote/config.d"
	InstallConf = ConfigDir + "/00-install.conf"
	KeysDir     = "/etc/htc-zygote/keys"
)

// rootConf is ConfigFile as install writes it.
func rootConf(dir string) string {
	return `# htc-zygote reads this file, then each file in LOCAL_CONFIG_DIR in name order.
# A setting in a later file wins. docs/zygote.md describes every setting;
# "sudo htc-zygote status" shows where each one in effect was set.
LOCAL_CONFIG_DIR = ` + dir + "\n"
}

//go:embed defaults.conf
var defaultsConf string

// defaultsName is the name under which defaults.conf is read.
const defaultsName = "(built in)"

// The settings in HTCondor's configuration.
const (
	knobURL            = "FLEETD_URL"
	knobReleaseKeys    = "FLEET_RELEASE_KEYS"
	knobCAFile         = "AUTH_SSL_CLIENT_CAFILE"
	knobImages         = "ZYGOTE_ALLOWED_IMAGES"
	knobDockerSocket   = "ZYGOTE_ALLOW_DOCKER_SOCKET"
	knobDockerJobs     = "ZYGOTE_ALLOW_DOCKER_JOBS"
	knobHostPID        = "ZYGOTE_ALLOW_HOST_PID"
	knobHostNetwork    = "ZYGOTE_ALLOW_HOST_NETWORK"
	knobGPUs           = "ZYGOTE_ALLOW_GPUS"
	knobCgroups        = "ZYGOTE_ALLOW_WRITABLE_CGROUPS"
	knobProfiles       = "ZYGOTE_ALLOW_CUSTOM_PROFILES"
	knobCapabilities   = "ZYGOTE_ALLOWED_CAPABILITIES"
	knobDevices        = "ZYGOTE_ALLOWED_DEVICES"
	knobBinds          = "ZYGOTE_ALLOWED_BINDS"
	knobWritableBinds  = "ZYGOTE_ALLOWED_WRITABLE_BINDS"
	knobNetworkDrivers = "ZYGOTE_ALLOWED_NETWORK_DRIVERS"
	knobIsolation      = "ZYGOTE_REQUIRE_ISOLATION"
	knobOpenNets       = "ZYGOTE_ALLOWED_OPEN_NETWORKS"
	knobPrograms       = "ZYGOTE_ALLOWED_PROGRAMS"
	knobConfigDirs     = "ZYGOTE_ALLOWED_CONFIG_DIRS"
	knobEnvironment    = "ZYGOTE_ALLOWED_ENVIRONMENT"
	knobUsers          = "ZYGOTE_ALLOWED_USERS"
	knobCondorSettings = "ZYGOTE_ALLOWED_CONDOR_SETTINGS"
	knobCondorExprs    = "ZYGOTE_ALLOWED_CONDOR_EXPRESSIONS"
	knobSelfUpdate     = "ZYGOTE_SELF_UPDATE"
	knobSendLogs       = "ZYGOTE_SEND_LOGS"
	knobLogBuffer      = "ZYGOTE_LOG_BUFFER_MB"
)

// Knobs are the settings, in the order that status lists them.
var Knobs = []string{knobURL, knobReleaseKeys, knobCAFile, knobImages, knobDockerSocket, knobDockerJobs, knobHostPID, knobHostNetwork, knobGPUs,
	knobCgroups, knobProfiles, knobCapabilities, knobDevices, knobBinds, knobWritableBinds, knobNetworkDrivers,
	knobIsolation, knobOpenNets, knobPrograms, knobConfigDirs, knobEnvironment, knobUsers, knobCondorSettings, knobCondorExprs,
	knobSelfUpdate, knobSendLogs, knobLogBuffer}

// policyKnobs are the knobs that make the allow policy.
var policyKnobs = []string{knobImages, knobDockerSocket, knobDockerJobs, knobHostPID, knobHostNetwork, knobGPUs, knobCgroups, knobProfiles,
	knobCapabilities, knobDevices, knobBinds, knobWritableBinds, knobNetworkDrivers, knobIsolation, knobOpenNets, knobPrograms,
	knobConfigDirs, knobEnvironment, knobUsers, knobCondorSettings, knobCondorExprs}

// jsonKnobs are the knobs of each setting of the JSON form.
var jsonKnobs = map[string][]string{
	"service": {knobURL}, "release_keys": {knobReleaseKeys}, "allow": policyKnobs,
	"self_update": {knobSelfUpdate}, "send_logs": {knobSendLogs}, "log_buffer_mb": {knobLogBuffer},
}

// excludeRE is HTCondor's LOCAL_CONFIG_DIR_EXCLUDE_REGEXP, for files in a
// LOCAL_CONFIG_DIR that are not read.
const excludeRE = `^((\..*)|(.*\.pl)|(.*\.py)|(.*\.sh)|(.*~)|(#.*)|(.*\.rpmsave)|(.*\.rpmnew)|(.*\.dpkg-old)|(.*\.dpkg-dist)|(.*\.cfsaved))$`

// newConf is an empty configuration that reads nothing but the text it is
// given: no include, no command, no environment.
func newConf() *condorconfig.Config {
	return condorconfig.NewEmptyWithOptions(condorconfig.ConfigOptions{Subsystem: "ZYGOTE", SkipDefaults: true, TimeConstants: true,
		NoEnvOverrides: true, NoLocalAccess: true})
}

// readChain reads defaults.conf, then the root file and the files of its
// LOCAL_CONFIG_DIR and LOCAL_CONFIG_FILE, as HTCondor does. Each file, and
// each directory above it, must be root's and changeable by root alone, and
// none may be a symbolic link. It returns the files it read.
func readChain(root string) (*condorconfig.Config, []string, error) {
	cc := newConf()
	if err := cc.ReadSource(defaultsName, strings.NewReader(defaultsConf)); err != nil {
		return nil, nil, err
	}
	var files []string
	read := func(path string) error {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return fmt.Errorf("%s is not a clean absolute path", path)
		}
		if err := checkRootFile(path); err != nil {
			return fmt.Errorf("refusing the settings in %s: %w", path, err)
		}
		f, err := os.Open(path) //nolint:gosec // checked above
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		files = append(files, path)
		return cc.ReadSource(path, f)
	}
	if err := read(root); err != nil {
		return nil, nil, err
	}
	// Each directory of LOCAL_CONFIG_DIR, then each file of
	// LOCAL_CONFIG_FILE, and then each directory of LOCAL_CONFIG_DIR again if
	// the files changed it, as HTCondor reads them.
	dirs := func(list string) error {
		pattern, ok := cc.Get("LOCAL_CONFIG_DIR_EXCLUDE_REGEXP")
		if !ok {
			pattern = excludeRE
		}
		exclude, err := regexp.Compile(pattern)
		if err != nil {
			return fmt.Errorf("LOCAL_CONFIG_DIR_EXCLUDE_REGEXP: %w", err)
		}
		for _, dir := range condorconfig.SplitConfigList(list) {
			if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
				return fmt.Errorf("LOCAL_CONFIG_DIR: %s is not a clean absolute path", dir)
			}
			switch err := checkOwnedByRoot(dir, true); {
			case errors.Is(err, fs.ErrNotExist):
				continue
			case err != nil:
				return fmt.Errorf("refusing the settings in %s: %w", dir, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			for _, e := range entries {
				if e.IsDir() || exclude.MatchString(e.Name()) {
					continue
				}
				if err := read(filepath.Join(dir, e.Name())); err != nil {
					return err
				}
			}
		}
		return nil
	}
	firstDirs, _ := cc.Get("LOCAL_CONFIG_DIR")
	if err := dirs(firstDirs); err != nil {
		return nil, nil, err
	}
	if err := localFiles(cc, read); err != nil {
		return nil, nil, err
	}
	if list, _ := cc.Get("LOCAL_CONFIG_DIR"); list != firstDirs {
		if err := dirs(list); err != nil {
			return nil, nil, err
		}
	}
	for _, k := range cc.Keys() {
		if raw, _ := cc.RawValue(k); functionRE.MatchString(raw) {
			o, _ := cc.Origin(k)
			return nil, nil, fmt.Errorf("%s, %s: $ENV() and HTCondor's other $ functions are not read here", location(o), k)
		}
	}
	return cc, files, nil
}

// localFiles reads the files of LOCAL_CONFIG_FILE in order. When a file
// changes the list, the files of the new list that are not yet read are read
// in its order, as HTCondor does.
func localFiles(cc *condorconfig.Config, read func(string) error) error {
	list, _ := cc.Get("LOCAL_CONFIG_FILE")
	var done []string
	todo := condorconfig.SplitConfigList(list)
	for len(todo) > 0 {
		if strings.HasSuffix(strings.TrimSpace(list), "|") {
			return fmt.Errorf("LOCAL_CONFIG_FILE: %s is a command, which htc-zygote does not run", list)
		}
		file := todo[0]
		todo = todo[1:]
		if err := read(file); err != nil {
			return err
		}
		done = append(done, file)
		if now, _ := cc.Get("LOCAL_CONFIG_FILE"); now != list {
			list = now
			todo = slices.DeleteFunc(condorconfig.SplitConfigList(list), func(f string) bool { return slices.Contains(done, f) })
		}
	}
	if strings.HasSuffix(strings.TrimSpace(list), "|") {
		return fmt.Errorf("LOCAL_CONFIG_FILE: %s is a command, which htc-zygote does not run", list)
	}
	return nil
}

// functionRE finds HTCondor's $ functions, such as $ENV(HOME).
var functionRE = regexp.MustCompile(`\$[A-Za-z_]+\(`)

// fromConf fills c from the configuration, and says where each setting came
// from.
func (c *Config) fromConf(cc *condorconfig.Config) error {
	get := func(name string) string {
		if v := raw(cc, name); v != "" || !slices.Contains(scalarKnobs, name) {
			return v
		}
		return builtIn(name)
	}
	var errs []error
	c.Service = get(knobURL)
	keys, err := readKeys(condorconfig.SplitConfigList(get(knobReleaseKeys)))
	if err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", knobReleaseKeys, err))
	}
	c.ReleaseKeys = keys
	if err := c.readCAFile(get(knobCAFile)); err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", knobCAFile, err))
	}
	p, err := policyFrom(get)
	if err != nil {
		errs = append(errs, err)
	}
	c.Allow = p
	c.SelfUpdate, err = knobAuto(knobSelfUpdate, get(knobSelfUpdate))
	errs = append(errs, err)
	b, err := knobBool(knobSendLogs, get(knobSendLogs))
	errs = append(errs, err)
	c.SendLogs = &b
	n, err := condorconfig.ParseInteger(get(knobLogBuffer))
	switch {
	case err != nil || n < -1<<31 || n > 1<<31-1:
		errs = append(errs, fmt.Errorf("%s = %s is not an integer", knobLogBuffer, get(knobLogBuffer)))
	default:
		errs = append(errs, checkLogBuffer(int(n)))
	}
	c.LogBufferMB = int(n)
	c.origins = map[string]string{}
	for _, name := range Knobs {
		c.origins[name] = api.FromDefault
		if o, ok := cc.Origin(name); ok && o.Name != defaultsName && (raw(cc, name) != "" || !slices.Contains(scalarKnobs, name)) {
			c.origins[name] = location(o)
		}
	}
	return errors.Join(errs...)
}

// scalarKnobs are the settings that are True or False, or a number. As in
// HTCondor, an empty value of one is its default; an empty list is a list of
// nothing.
var scalarKnobs = []string{knobDockerSocket, knobDockerJobs, knobHostPID, knobHostNetwork, knobGPUs, knobCgroups, knobProfiles, knobIsolation,
	knobSelfUpdate, knobSendLogs, knobLogBuffer}

// builtInValues are the values of defaults.conf.
var builtInValues = sync.OnceValue(func() map[string]string {
	out := map[string]string{}
	cc := newConf()
	if err := cc.ReadSource(defaultsName, strings.NewReader(defaultsConf)); err != nil {
		return out // readChain reports it
	}
	for _, name := range Knobs {
		v, _ := cc.Get(name)
		out[name] = strings.TrimSpace(v)
	}
	return out
})

// builtIn is the value of name in defaults.conf.
func builtIn(name string) string { return builtInValues()[name] }

// raw is the value of name in cc, trimmed.
func raw(cc *condorconfig.Config, name string) string {
	v, _ := cc.Get(name)
	return strings.TrimSpace(v)
}

// location says where a setting was set: the file, and the line if it is
// known.
func location(o condorconfig.Origin) string {
	if o.Line > 0 {
		return o.Name + ":" + strconv.Itoa(o.Line)
	}
	return o.Name
}

// windowsPrefix starts the settings of htc-wsl, the Windows service beside a
// WSL distribution. It copies its configuration files into the distribution,
// and htc-zygote leaves these settings to it.
const windowsPrefix = "ZYGOTE_WSL_"

// unknownKnobs are names that look like settings of htc-zygote but are not.
func unknownKnobs(cc *condorconfig.Config) []string {
	var out []string
	for _, name := range cc.Keys() {
		upper := strings.ToUpper(name)
		if _, rest, ok := strings.Cut(upper, "."); ok {
			upper = rest
		}
		if strings.HasPrefix(upper, windowsPrefix) {
			continue
		}
		if (strings.HasPrefix(upper, "ZYGOTE_") || strings.HasPrefix(upper, "FLEET_") || strings.HasPrefix(upper, "FLEETD_")) &&
			!slices.Contains(Knobs, upper) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// knobAuto reads True, False or Auto, in any case; Auto is nil.
func knobAuto(name, v string) (*bool, error) {
	if strings.EqualFold(v, "auto") {
		return nil, nil
	}
	b, err := knobBool(name, v)
	if err != nil {
		return nil, fmt.Errorf("%s = %s: want True, False or Auto", name, v)
	}
	return &b, nil
}

// knobBool reads a boolean: True or False, in any case.
func knobBool(name, v string) (bool, error) {
	switch strings.ToLower(v) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("%s = %s: want True or False", name, v)
}

// policyFrom makes the allow policy from the knobs.
func policyFrom(get func(string) string) (*Policy, error) {
	list := func(name string) []string {
		l := condorconfig.SplitConfigList(get(name))
		if len(l) == 0 {
			return nil
		}
		return l
	}
	p := &Policy{Images: list(knobImages), Capabilities: list(knobCapabilities), Devices: list(knobDevices),
		NetworkDrivers: list(knobNetworkDrivers)}
	if p.Images == nil {
		p.Images = []string{}
	}
	var errs []error
	for name, f := range map[string]*bool{knobDockerSocket: &p.DockerSocket, knobDockerJobs: &p.DockerJobs, knobHostPID: &p.HostPID, knobHostNetwork: &p.HostNetwork,
		knobGPUs: &p.GPUs, knobCgroups: &p.WritableCgroups, knobProfiles: &p.CustomProfiles, knobIsolation: &p.Isolation.Required} {
		var err error
		*f, err = knobBool(name, get(name))
		errs = append(errs, err)
	}
	binds := map[string]bool{}
	for _, b := range list(knobBinds) {
		binds[b] = binds[b] || false
	}
	for _, b := range list(knobWritableBinds) {
		binds[b] = true
	}
	for _, path := range slices.Sorted(maps.Keys(binds)) {
		p.Binds = append(p.Binds, Bind{Path: path, Writable: binds[path]})
	}
	p.Isolation.OpenNets = list(knobOpenNets)
	p.Programs, p.ConfigDirs, p.Environment = list(knobPrograms), list(knobConfigDirs), list(knobEnvironment)
	p.Users, p.CondorSettings, p.CondorExpressions = list(knobUsers), list(knobCondorSettings), list(knobCondorExprs)
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return p, nil
}

// policyConf writes p as the knobs that make it, every one of them.
func policyConf(p *Policy) [][2]string {
	tf := func(b bool) string {
		if b {
			return "True"
		}
		return "False"
	}
	var ro, rw []string
	for _, b := range p.Binds {
		if b.Writable {
			rw = append(rw, b.Path)
		} else {
			ro = append(ro, b.Path)
		}
	}
	return [][2]string{
		{knobImages, strings.Join(p.Images, ", ")},
		{knobDockerSocket, tf(p.DockerSocket)},
		{knobDockerJobs, tf(p.DockerJobs)},
		{knobHostPID, tf(p.HostPID)},
		{knobHostNetwork, tf(p.HostNetwork)},
		{knobGPUs, tf(p.GPUs)},
		{knobCgroups, tf(p.WritableCgroups)},
		{knobProfiles, tf(p.CustomProfiles)},
		{knobCapabilities, strings.Join(p.Capabilities, ", ")},
		{knobDevices, strings.Join(p.Devices, ", ")},
		{knobBinds, strings.Join(ro, ", ")},
		{knobWritableBinds, strings.Join(rw, ", ")},
		{knobNetworkDrivers, strings.Join(p.NetworkDrivers, ", ")},
		{knobIsolation, tf(p.Isolation.Required)},
		{knobOpenNets, strings.Join(p.Isolation.OpenNets, ", ")},
		{knobPrograms, strings.Join(p.Programs, ", ")},
		{knobConfigDirs, strings.Join(p.ConfigDirs, ", ")},
		{knobEnvironment, strings.Join(p.Environment, ", ")},
		{knobUsers, strings.Join(p.Users, ", ")},
		{knobCondorSettings, strings.Join(p.CondorSettings, ", ")},
		{knobCondorExprs, strings.Join(p.CondorExpressions, ", ")},
	}
}

// readKeys reads release keys: each entry is a key, "ml-dsa-87:...", or the
// absolute path of a file with a key on each line.
func readKeys(entries []string) ([]string, error) {
	var out []string
	for _, e := range entries {
		if _, err := release.ParsePublicKey(e); err == nil {
			out = append(out, e)
			continue
		}
		if !filepath.IsAbs(e) {
			return nil, fmt.Errorf("%q is neither a key nor the absolute path of a file", e)
		}
		if err := checkRootFile(e); err != nil {
			return nil, fmt.Errorf("refusing the keys in %s: %w", e, err)
		}
		data, err := os.ReadFile(e) //nolint:gosec // checked above
		if err != nil {
			return nil, err
		}
		n := 0
		for line := range strings.Lines(string(data)) {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if _, err := release.ParsePublicKey(line); err != nil {
				return nil, fmt.Errorf("%s: %w", e, err)
			}
			out = append(out, line)
			n++
		}
		if n == 0 {
			return nil, fmt.Errorf("%s has no key", e)
		}
	}
	return out, nil
}

// readCAFile reads the certificate authorities in path, if it names a file,
// which the service's certificate may chain to besides those the system
// trusts.
func (c *Config) readCAFile(path string) error {
	c.caFile, c.caPEM, c.roots = path, nil, nil
	if path == "" {
		return nil
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%q is not the absolute path of a file", path)
	}
	if err := checkRootFile(path); err != nil {
		return fmt.Errorf("refusing the certificates in %s: %w", path, err)
	}
	data, err := os.ReadFile(path) //nolint:gosec // checked above
	if err != nil {
		return err
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return err
	}
	if !roots.AppendCertsFromPEM(data) {
		return fmt.Errorf("%s has no certificate in PEM", path)
	}
	c.caPEM, c.roots = data, roots
	return nil
}

// defaultPolicy is the policy of defaults.conf.
func defaultPolicy() (*Policy, error) {
	cc := newConf()
	if err := cc.ReadSource(defaultsName, strings.NewReader(defaultsConf)); err != nil {
		return nil, err
	}
	return policyFrom(func(name string) string {
		v, _ := cc.Get(name)
		return strings.TrimSpace(v)
	})
}

// JSONAsConf writes the settings of the JSON settings file in HTCondor's
// configuration language. The policy is written whole, since what allow
// left out was not allowed. It is empty if no JSON file was read.
func (c *Config) JSONAsConf() string {
	var b strings.Builder
	line := func(name, value string) { fmt.Fprintf(&b, "%s = %s\n", name, value) }
	set := func(name string) bool { return c.jsonFile != "" && c.origins[name] == c.jsonFile }
	if set(knobURL) {
		line(knobURL, c.Service)
	}
	if set(knobReleaseKeys) {
		line(knobReleaseKeys, strings.Join(c.ReleaseKeys, ", "))
	}
	if set(knobImages) && c.Allow != nil {
		for _, kv := range policyConf(c.Allow) {
			line(kv[0], kv[1])
		}
	}
	tf := map[bool]string{true: "True", false: "False"}
	if set(knobSelfUpdate) {
		v := "Auto"
		if c.SelfUpdate != nil {
			v = tf[*c.SelfUpdate]
		}
		line(knobSelfUpdate, v)
	}
	if set(knobSendLogs) {
		line(knobSendLogs, tf[c.sendsLogs()])
	}
	if set(knobLogBuffer) {
		line(knobLogBuffer, strconv.Itoa(c.LogBufferMB))
	}
	return b.String()
}

// PolicyText writes the policy as the knobs that make it, each after a
// comment that says where it was set.
func (c *Config) PolicyText() string {
	var b strings.Builder
	for _, kv := range policyConf(c.Allow) {
		from := c.origins[kv[0]]
		switch from {
		case FromDefault, "":
			from = "the default"
		}
		fmt.Fprintf(&b, "# from %s\n%s = %s\n", from, kv[0], kv[1])
	}
	return b.String()
}

// WriteInstallConf writes what install was given as the configuration in
// HTCondor's language: each key to a file in KeysDir, and InstallConf naming
// the service and those files. It writes ConfigFile last, and only if it is
// not there. Other files in KeysDir that end in .pub are removed.
func WriteInstallConf(service string, keys []string) error {
	return writeInstallConf(defaultPlaces(ConfigFile), service, keys)
}

func writeInstallConf(p places, service string, keys []string) error {
	c := Config{Service: service, ReleaseKeys: keys, stateDir: stateDir, runDir: runDir}
	if err := c.complete(); err != nil {
		return err
	}
	for _, d := range []string{filepath.Dir(p.conf), p.dir, p.keys} {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // configuration, readable by all
			return err
		}
	}
	var paths []string
	for _, k := range c.keys {
		path := filepath.Join(p.keys, release.KeyID(k)+".pub")
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
		if err := writeFile(p.keys, path, []byte(release.FormatPublicKey(k)+"\n"), 0o644); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(p.keys)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if path := filepath.Join(p.keys, e.Name()); e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".pub") && !slices.Contains(paths, path) {
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	text := "# Written by \"htc-zygote install\". Files after this one win over it.\n" +
		knobURL + " = " + c.Service + "\n" + knobReleaseKeys + " = " + strings.Join(paths, ", ") + "\n"
	var inst installed
	kept, err := readInstalled(p.installed, &inst)
	if err != nil {
		return err
	}
	if kept != nil {
		text += installedHashPrefix + installedHash(kept) + "\n"
	}
	if err := writeFile(p.dir, filepath.Join(p.dir, filepath.Base(InstallConf)), []byte(text), 0o644); err != nil {
		return err
	}
	switch _, err := os.Lstat(p.conf); {
	case errors.Is(err, fs.ErrNotExist):
		return writeFile(filepath.Dir(p.conf), p.conf, []byte(rootConf(p.dir)), 0o644)
	default:
		return err
	}
}

// ConvertInstalled writes the configuration in HTCondor's language from what
// an earlier release of install kept: when there is no ConfigFile and
// settings.json is there, and again when settings.json is not what InstallConf
// was written from, as after an earlier version's install. settings.json
// stays, for an earlier version. It says what it wrote, if anything.
func ConvertInstalled() (string, error) { return convertInstalled(defaultPlaces(ConfigFile)) }

func convertInstalled(p places) (string, error) {
	var inst installed
	kept, err := readInstalled(p.installed, &inst)
	if err != nil || kept == nil || inst.Service == "" || len(inst.ReleaseKeys) == 0 {
		return "", err
	}
	install := filepath.Join(p.dir, filepath.Base(InstallConf))
	switch _, err := os.Lstat(p.conf); {
	case errors.Is(err, fs.ErrNotExist):
		return "wrote " + p.conf + " and " + install + " from what htc-zygote install kept", writeInstallConf(p, inst.Service, inst.ReleaseKeys)
	case err != nil:
		return "", err
	}
	switch err := checkRootFile(install); {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("refusing the settings in %s: %w", install, err)
	}
	data, err := os.ReadFile(install) //nolint:gosec // checked above
	if err != nil {
		return "", err
	}
	var from string
	for line := range strings.Lines(string(data)) {
		if h, ok := strings.CutPrefix(strings.TrimSpace(line), installedHashPrefix); ok {
			from = h
		}
	}
	if from == "" || from == installedHash(kept) {
		return "", nil
	}
	return "wrote " + install + " again: " + p.installed + " changed after it was written, as when an earlier version's install runs",
		writeInstallConf(p, inst.Service, inst.ReleaseKeys)
}

// installedHashPrefix begins the line of InstallConf that names the
// settings.json it was written from.
const installedHashPrefix = "# Written from settings.json, sha256 "

// installedHash is the hash of settings.json.
func installedHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
