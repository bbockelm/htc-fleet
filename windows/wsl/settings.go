// Package wsl holds what htc-wsl, the Windows service beside the htc-fleet
// WSL distribution, decides without Windows: its settings, the files it
// writes for WSL, the reports it sends into the distribution, who is using
// the PC, and which of Windows' networks jobs may not reach.
package wsl

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	condorconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htc-fleet/release"
)

// Prefix starts the names of htc-wsl's own settings.
const Prefix = "ZYGOTE_WSL_"

// The settings of htc-wsl. FLEETD_URL and AUTH_SSL_CLIENT_CAFILE are
// htc-zygote's, which htc-wsl reads too.
const (
	KnobURL                 = "FLEETD_URL"
	KnobCAFile              = "AUTH_SSL_CLIENT_CAFILE"
	KnobWhileLoggedIn       = "ZYGOTE_WSL_WHILE_LOGGED_IN"
	KnobOnBattery           = "ZYGOTE_WSL_ON_BATTERY"
	KnobKeepAwake           = "ZYGOTE_WSL_KEEP_AWAKE"
	KnobUsersMayPause       = "ZYGOTE_WSL_USERS_MAY_PAUSE"
	KnobSelfUpdate          = "ZYGOTE_WSL_SELF_UPDATE"
	KnobMemoryMB            = "ZYGOTE_WSL_MEMORY_MB"
	KnobProcessors          = "ZYGOTE_WSL_PROCESSORS"
	KnobSwapMB              = "ZYGOTE_WSL_SWAP_MB"
	KnobDiskGB              = "ZYGOTE_WSL_DISK_GB"
	KnobMemoryReclaim       = "ZYGOTE_WSL_MEMORY_RECLAIM"
	KnobVMIdleTimeout       = "ZYGOTE_WSL_VM_IDLE_TIMEOUT"
	KnobInstanceIdleTimeout = "ZYGOTE_WSL_INSTANCE_IDLE_TIMEOUT"
)

// Knobs are htc-wsl's settings, in the order that status lists them.
var Knobs = []string{KnobURL, KnobCAFile, KnobWhileLoggedIn, KnobOnBattery, KnobKeepAwake, KnobUsersMayPause, KnobSelfUpdate,
	KnobMemoryMB, KnobProcessors, KnobSwapMB, KnobDiskGB, KnobMemoryReclaim, KnobVMIdleTimeout, KnobInstanceIdleTimeout}

// Defaults are the values of the settings when the files do not give one.
// An empty MEMORY_MB is half the PC's memory, and an empty PROCESSORS all
// of its processors.
var Defaults = map[string]string{
	KnobURL:                 "",
	KnobCAFile:              "",
	KnobWhileLoggedIn:       "True",
	KnobOnBattery:           "False",
	KnobKeepAwake:           "True",
	KnobUsersMayPause:       "True",
	KnobSelfUpdate:          "False",
	KnobMemoryMB:            "",
	KnobProcessors:          "",
	KnobSwapMB:              "0",
	KnobDiskGB:              "64",
	KnobMemoryReclaim:       "dropCache",
	KnobVMIdleTimeout:       "60000",
	KnobInstanceIdleTimeout: "-1",
}

// Settings are htc-wsl's settings, read and checked.
type Settings struct {
	URL string
	// CAFile is the file of AUTH_SSL_CLIENT_CAFILE, and CA the certificate
	// authorities in it, in PEM: trusted for the service besides Windows'.
	CAFile              string
	CA                  []byte
	WhileLoggedIn       bool
	OnBattery           bool
	KeepAwake           bool
	UsersMayPause       bool
	SelfUpdate          bool
	MemoryMB            int // 0: half the PC's memory
	Processors          int // 0: all
	SwapMB              int
	DiskGB              int
	MemoryReclaim       string
	VMIdleTimeout       int
	InstanceIdleTimeout int

	// Files are the files read, in order. Origins says for each setting
	// that a file gives where it was set.
	Files   []string
	Origins map[string]string
}

// Places are where the settings are: the first file, and the directory of
// the others.
type Places struct {
	Conf string // C:\ProgramData\htc-fleet\htc-fleet.conf
	Dir  string // C:\ProgramData\htc-fleet\config.d
	// Check refuses a file or directory that anybody but the system and the
	// administrators could change. Nil checks nothing.
	Check func(path string, dir bool) error
}

// excludeRE is HTCondor's LOCAL_CONFIG_DIR_EXCLUDE_REGEXP.
var excludeRE = regexp.MustCompile(`^((\..*)|(.*\.pl)|(.*\.py)|(.*\.sh)|(.*~)|(#.*)|(.*\.rpmsave)|(.*\.rpmnew)|(.*\.dpkg-old)|(.*\.dpkg-dist)|(.*\.cfsaved))$`)

// functionRE finds HTCondor's $ functions, such as $ENV(HOME).
var functionRE = regexp.MustCompile(`\$[A-Za-z_]+\(`)

// ConfigFiles lists the files of the configuration in the order they are
// read: the first file, if it is there, then those of the directory by name.
func (p Places) ConfigFiles() ([]string, error) {
	var files []string
	if _, err := os.Lstat(p.Conf); err == nil {
		files = append(files, p.Conf)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	entries, err := os.ReadDir(p.Dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return files, nil
	case err != nil:
		return nil, err
	}
	if p.Check != nil {
		if err := p.Check(p.Dir, true); err != nil {
			return nil, fmt.Errorf("refusing the settings in %s: %w", p.Dir, err)
		}
	}
	for _, e := range entries {
		if e.IsDir() || excludeRE.MatchString(e.Name()) {
			continue
		}
		files = append(files, filepath.Join(p.Dir, e.Name()))
	}
	return files, nil
}

// newConf is an empty configuration that reads nothing but the text it is
// given.
func newConf() *condorconfig.Config {
	return condorconfig.NewEmptyWithOptions(condorconfig.ConfigOptions{Subsystem: "ZYGOTE", SkipDefaults: true,
		TimeConstants: true, NoEnvOverrides: true, NoLocalAccess: true})
}

// Load reads the settings. A file that is not a regular file, that a check
// refuses, that uses a $ function, or that names a ZYGOTE_WSL_ setting that
// does not exist, is refused.
func Load(p Places) (*Settings, error) {
	files, err := p.ConfigFiles()
	if err != nil {
		return nil, err
	}
	cc := newConf()
	for _, path := range files {
		if err := readFile(cc, p, path); err != nil {
			return nil, err
		}
	}
	s, err := fromConf(cc, files)
	if err != nil {
		return nil, err
	}
	if s.CAFile != "" {
		if s.CA, err = readCA(p, s.CAFile); err != nil {
			return nil, fmt.Errorf("%s: %w", KnobCAFile, err)
		}
	}
	return s, nil
}

// maxCA is the largest file of certificate authorities that is read.
const maxCA = 1 << 20

// readCA reads a file of certificate authorities in PEM, which only the
// system and the administrators may change, as the settings.
func readCA(p Places, path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%q is not the absolute path of a file", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing the certificates in %s: not a regular file", path)
	}
	if p.Check != nil {
		if err := p.Check(path, false); err != nil {
			return nil, fmt.Errorf("refusing the certificates in %s: %w", path, err)
		}
	}
	f, err := os.Open(path) //nolint:gosec // checked above
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxCA+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCA {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxCA)
	}
	if err := checkCA(data); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return data, nil
}

// checkCA checks that PEM holds certificates, and nothing else.
func checkCA(data []byte) error {
	n := 0
	for rest := data; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return fmt.Errorf("it holds a %s; only certificates belong there", block.Type)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return err
		}
		n++
	}
	if n == 0 {
		return errors.New("it has no certificate in PEM")
	}
	return nil
}

// Roots are the certificate authorities trusted for the service: Windows'
// and those of AUTH_SSL_CLIENT_CAFILE. They are nil without that setting,
// for Windows' alone.
func (s *Settings) Roots() (*x509.CertPool, error) {
	if len(s.CA) == 0 {
		return nil, nil //nolint:nilnil // nil roots are the system's
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	if !roots.AppendCertsFromPEM(s.CA) {
		return nil, fmt.Errorf("%s has no certificate in PEM", s.CAFile)
	}
	return roots, nil
}

// readFile reads one file into cc.
func readFile(cc *condorconfig.Config, p Places, path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refusing the settings in %s: not a regular file", path)
	}
	if p.Check != nil {
		if err := p.Check(path, false); err != nil {
			return fmt.Errorf("refusing the settings in %s: %w", path, err)
		}
	}
	f, err := os.Open(path) //nolint:gosec // a file of the configuration, checked above
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return cc.ReadSource(path, f)
}

// bare is a setting's name without a subsystem or local name before it, in
// upper case.
func bare(name string) string {
	upper := strings.ToUpper(name)
	if _, rest, ok := strings.Cut(upper, "."); ok {
		return rest
	}
	return upper
}

func fromConf(cc *condorconfig.Config, files []string) (*Settings, error) {
	s := &Settings{Files: files, Origins: map[string]string{}}
	var unknown []string
	for _, name := range cc.Keys() {
		if raw, _ := cc.RawValue(name); functionRE.MatchString(raw) {
			return nil, fmt.Errorf("%s, %s: $ENV() and HTCondor's other $ functions are not read here", where(cc, name), name)
		}
		if b := bare(name); strings.HasPrefix(b, Prefix) && !slices.Contains(Knobs, b) {
			unknown = append(unknown, where(cc, name)+": "+name)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return nil, fmt.Errorf("not settings of htc-wsl: %s", strings.Join(unknown, ", "))
	}
	get := func(knob string) string {
		v, ok := cc.Get(knob)
		if v = strings.TrimSpace(v); !ok || v == "" {
			return Defaults[knob]
		}
		if o, ok := cc.Origin(knob); ok {
			s.Origins[knob] = location(o)
		}
		return v
	}
	var errs []error
	boolean := func(knob string, to *bool) {
		switch v := get(knob); strings.ToLower(v) {
		case "true":
			*to = true
		case "false":
			*to = false
		default:
			errs = append(errs, fmt.Errorf("%s = %s: want True or False", knob, v))
		}
	}
	number := func(knob string, to *int, low, high int, emptyOK bool) {
		v := get(knob)
		if v == "" && emptyOK {
			*to = 0
			return
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < low || n > high {
			errs = append(errs, fmt.Errorf("%s = %s: want a whole number from %d to %d", knob, v, low, high))
			return
		}
		*to = n
	}
	s.URL = get(KnobURL)
	if s.URL != "" && !strings.HasPrefix(s.URL, "https://") {
		errs = append(errs, fmt.Errorf("%s = %s: want an https address", KnobURL, s.URL))
	}
	s.CAFile = get(KnobCAFile)
	boolean(KnobWhileLoggedIn, &s.WhileLoggedIn)
	boolean(KnobOnBattery, &s.OnBattery)
	boolean(KnobKeepAwake, &s.KeepAwake)
	boolean(KnobUsersMayPause, &s.UsersMayPause)
	boolean(KnobSelfUpdate, &s.SelfUpdate)
	number(KnobMemoryMB, &s.MemoryMB, 1024, 1<<24, true)
	number(KnobProcessors, &s.Processors, 1, 1024, true)
	number(KnobSwapMB, &s.SwapMB, 0, 1<<24, false)
	number(KnobDiskGB, &s.DiskGB, 8, 1<<16, false)
	number(KnobVMIdleTimeout, &s.VMIdleTimeout, -1, 1<<31-1, false)
	number(KnobInstanceIdleTimeout, &s.InstanceIdleTimeout, -1, 1<<31-1, false)
	switch r := get(KnobMemoryReclaim); strings.ToLower(r) {
	case "disabled":
		s.MemoryReclaim = "disabled"
	case "gradual":
		s.MemoryReclaim = "gradual"
	case "dropcache":
		s.MemoryReclaim = "dropCache"
	default:
		errs = append(errs, fmt.Errorf("%s = %s: want disabled, gradual or dropCache", KnobMemoryReclaim, r))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return s, nil
}

// where says where a setting was set.
func where(cc *condorconfig.Config, name string) string {
	o, _ := cc.Origin(name)
	return location(o)
}

func location(o condorconfig.Origin) string {
	if o.Line > 0 {
		return o.Name + ":" + strconv.Itoa(o.Line)
	}
	return o.Name
}

// Text lists the settings in effect as configuration, each after a comment
// that says where it was set.
func (s *Settings) Text() string {
	values := map[string]string{
		KnobURL:                 s.URL,
		KnobCAFile:              s.CAFile,
		KnobWhileLoggedIn:       titleBool(s.WhileLoggedIn),
		KnobOnBattery:           titleBool(s.OnBattery),
		KnobKeepAwake:           titleBool(s.KeepAwake),
		KnobUsersMayPause:       titleBool(s.UsersMayPause),
		KnobSelfUpdate:          titleBool(s.SelfUpdate),
		KnobMemoryMB:            emptyZero(s.MemoryMB),
		KnobProcessors:          emptyZero(s.Processors),
		KnobSwapMB:              strconv.Itoa(s.SwapMB),
		KnobDiskGB:              strconv.Itoa(s.DiskGB),
		KnobMemoryReclaim:       s.MemoryReclaim,
		KnobVMIdleTimeout:       strconv.Itoa(s.VMIdleTimeout),
		KnobInstanceIdleTimeout: strconv.Itoa(s.InstanceIdleTimeout),
	}
	var b strings.Builder
	for _, k := range Knobs {
		from := s.Origins[k]
		if from == "" {
			from = "the default"
		}
		fmt.Fprintf(&b, "# from %s\n%s = %s\n", from, k, values[k])
	}
	return b.String()
}

func titleBool(v bool) string {
	if v {
		return "True"
	}
	return "False"
}

func emptyZero(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// InstallConf is config.d\00-install.conf, from the installer's properties
// FLEETD_URL and FLEET_RELEASE_KEYS. Either may be empty.
func InstallConf(fleetd, keys string) (string, error) {
	var b strings.Builder
	b.WriteString("# Written by the installer from its properties; it writes this file again on each install.\n")
	// The setup program passes on what a person typed.
	fleetd = strings.TrimRight(strings.TrimSpace(fleetd), "/")
	if fleetd != "" {
		u, err := url.Parse(fleetd)
		if err != nil || u.Scheme != "https" || u.Host == "" || strings.ContainsAny(fleetd, " \t\r\n\\$") {
			return "", fmt.Errorf("FLEETD_URL %q is not an https address", fleetd)
		}
		fmt.Fprintf(&b, "%s = %s\n", KnobURL, fleetd)
	}
	if keys != "" {
		var list []string
		for k := range strings.FieldsFuncSeq(keys, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
			if _, err := release.ParsePublicKey(k); err != nil {
				return "", fmt.Errorf("FLEET_RELEASE_KEYS: %w", err)
			}
			list = append(list, k)
		}
		fmt.Fprintf(&b, "FLEET_RELEASE_KEYS = %s\n", strings.Join(list, ", "))
	}
	return b.String(), nil
}
