//go:build darwin

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	condorconfig "github.com/htcondor/golang-htcondor/config"
	"golang.org/x/sys/unix"

	"github.com/bbockelm/htc-fleet/internal/acl"
)

// The settings are HTCondor configuration in etc, beside the directory that
// holds this program: packageConf, and then the files of siteDir in name
// order. The place is fixed, and the environment is not read, so that a job
// cannot choose its own.
const (
	packageConf = "htc-mac.conf" // the package's, replaced by every upgrade
	siteDir     = "config.d"     // the lab's
)

// config is the settings.
type config struct {
	// What a lab decides
	AllowedUsers  []string
	WhileLoggedIn bool
	Proxy         int

	Execute string
	JobUser string

	Software     string
	GPU          bool
	MemoryMB     int
	MaxProcesses int
	Port         int

	GuardSocket  string
	OwnerFile    string
	IdleSeconds  int
	LeaveSeconds int
	FreeDiskMB   int64
	JobsDiskMB   int64
	SimulateIdle string

	CollectorRelay bool
}

// The settings. HTCondor's own names are used where one has the meaning.
// package/htc-mac.conf lists them all with these defaults; a test checks it.
var (
	knobUsers = condorconfig.DefineList("HTC_MAC_ALLOWED_USERS", nil, condorconfig.Startup,
		"Whose jobs may run, as name@domain; * alone for everybody's.")
	knobLoggedIn = condorconfig.DefineBool("HTC_MAC_WHILE_LOGGED_IN", false, condorconfig.Startup,
		"Jobs may run while somebody is logged in but idle.")
	knobProxy = condorconfig.DefineInt("HTC_MAC_PROXY_PORT", 0, condorconfig.Startup,
		"The local port of the proxy that leads to the network; 0 for no network.")
	knobExecute = condorconfig.DefineString("EXECUTE", "", condorconfig.Startup,
		"The directory that holds jobs' directories. Required.")
	knobJobUser = condorconfig.DefineString("SLOT1_USER", "", condorconfig.Startup,
		"The account jobs run under; empty in a pool without root.")
	knobSoftware = condorconfig.DefineString("HTC_MAC_SOFTWARE", "", condorconfig.Startup,
		"A directory of programs that every job may read.")
	knobGPU = condorconfig.DefineBool("HTC_MAC_GPU", true, condorconfig.Startup,
		"Jobs may use the GPU.")
	knobMaxProcesses = condorconfig.DefineInt("HTC_MAC_MAX_PROCESSES", 512, condorconfig.Startup,
		"How many processes a job may have; 0 for no limit.")
	knobPort = condorconfig.DefineInt("HTC_MAC_JOB_PORT", 0, condorconfig.Startup,
		"A local port for the job's own server; 0 for none.")
	knobGuardSocket = condorconfig.DefineString("HTC_MAC_GUARD_SOCKET", "", condorconfig.Startup,
		"Where the guard listens.")
	knobOwnerFile = condorconfig.DefineString("HTC_MAC_OWNER_FILE", "", condorconfig.Startup,
		"The guard's report, for HTCondor.")
	knobIdle = condorconfig.DefineInt("HTC_MAC_IDLE_SECONDS", 900, condorconfig.Startup,
		"How long the Mac must be unused before a job starts; at least 1.")
	knobLeave = condorconfig.DefineInt("HTC_MAC_LEAVE_SECONDS", 10, condorconfig.Startup,
		"How long a job has to leave before it is killed.")
	knobFreeDisk = condorconfig.DefineInt("HTC_MAC_FREE_DISK_MB", 10000, condorconfig.Startup,
		"No job starts with less free disk than this.")
	knobJobsDisk = condorconfig.DefineInt("HTC_MAC_JOBS_DISK_MB", 0, condorconfig.Startup,
		"The most disk that jobs may use, in MB; 0 for a third of the free disk when the jobs' volume is made.")
	knobSimulateIdle = condorconfig.DefineString("HTC_MAC_SIMULATE_IDLE", "", condorconfig.Startup,
		"For tests: a file that says how long the Mac has been unused.")
	knobCollectorRelay = condorconfig.DefineBool("HTC_MAC_COLLECTOR_RELAY", true, condorconfig.Startup,
		"The master and the startd advertise to htc-mac collector-relay, which passes their ads on to the pool's collector.")
)

// MEMORY is for the job, GPU included. Its default is five eighths of
// DETECTED_MEMORY, which is the Mac's memory in MB, as in HTCondor.
const (
	memoryName     = "MEMORY"
	detectedMemory = "DETECTED_MEMORY"
)

// conf is c as names and values in HTCondor's configuration, every one.
func (c *config) conf() [][2]string {
	tf := map[bool]string{true: "True", false: "False"}
	return [][2]string{
		{knobUsers.Name(), strings.Join(c.AllowedUsers, ", ")},
		{knobLoggedIn.Name(), tf[c.WhileLoggedIn]},
		{knobProxy.Name(), strconv.Itoa(c.Proxy)},
		{memoryName, strconv.Itoa(c.MemoryMB)},
		{knobGPU.Name(), tf[c.GPU]},
		{knobSoftware.Name(), c.Software},
		{knobPort.Name(), strconv.Itoa(c.Port)},
		{knobMaxProcesses.Name(), strconv.Itoa(c.MaxProcesses)},
		{knobFreeDisk.Name(), strconv.FormatInt(c.FreeDiskMB, 10)},
		{knobJobsDisk.Name(), strconv.FormatInt(c.JobsDiskMB, 10)},
		{knobIdle.Name(), strconv.Itoa(c.IdleSeconds)},
		{knobLeave.Name(), strconv.Itoa(c.LeaveSeconds)},
		{knobExecute.Name(), c.Execute},
		{knobJobUser.Name(), c.JobUser},
		{knobGuardSocket.Name(), c.GuardSocket},
		{knobOwnerFile.Name(), c.OwnerFile},
		{knobSimulateIdle.Name(), c.SimulateIdle},
		{knobCollectorRelay.Name(), tf[c.CollectorRelay]},
	}
}

func loadConfig() (*config, error) {
	program, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if program, err = filepath.EvalSymlinks(program); err != nil {
		return nil, err
	}
	return loadFrom(program, filepath.Join(filepath.Dir(program), "..", "etc"))
}

// loadFrom reads the settings in etc. They must be root's or program's owner's.
func loadFrom(program, etc string) (*config, error) {
	sources, err := readSources(program, etc)
	if err != nil {
		return nil, err
	}
	return parse(sources)
}

// source is the text of a file of settings.
type source struct {
	name string
	text []byte
}

// readSources reads the files of settings in the order in which they count.
func readSources(program, etc string) ([]source, error) {
	var us syscall.Stat_t
	if err := syscall.Stat(program, &us); err != nil {
		return nil, err
	}
	if err := trusted(etc, us.Uid, fs.ModeDir); err != nil {
		return nil, err
	}
	names := []string{filepath.Join(etc, packageConf)}
	dir := filepath.Join(etc, siteDir)
	switch err := trusted(dir, us.Uid, fs.ModeDir); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		pattern, _ := condorconfig.BuiltinDefault("LOCAL_CONFIG_DIR_EXCLUDE_REGEXP")
		exclude, err := regexp.Compile(pattern)
		if err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			name := filepath.Join(dir, e.Name())
			switch {
			case e.IsDir() || exclude.MatchString(e.Name()):
			case filepath.Ext(name) != ".conf":
				// Such as 50-site.conf.bak, which would win over 50-site.conf.
				return nil, fmt.Errorf("refusing the settings in %s: its name does not end in .conf; remove it or rename it", name)
			default:
				names = append(names, name)
			}
		}
	}
	var out []source
	for _, name := range names {
		if err := trusted(name, us.Uid, 0); err != nil {
			return nil, err
		}
		text, err := os.ReadFile(name) //nolint:gosec // checked above
		if err != nil {
			return nil, err
		}
		out = append(out, source{name, text})
	}
	return out, nil
}

// trusted refuses what others than root and uid, the program's owner, can
// change, and what is not of the kind wanted: a directory, or 0 for a file.
func trusted(name string, uid uint32, kind fs.FileMode) error {
	info, err := os.Lstat(name)
	if err != nil {
		return err
	}
	if info.Mode().Type() != kind {
		return fmt.Errorf("refusing the settings in %s: it is not a regular file or directory", name)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != 0 && st.Uid != uid || info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("refusing the settings in %s: users other than root can change it", name)
	}
	if err := acl.Check(name); err != nil {
		return fmt.Errorf("refusing the settings: %w", err)
	}
	return nil
}

// refRE finds the names that a value refers to.
var refRE = regexp.MustCompile(`\$[A-Za-z_]*\(\s*([A-Za-z0-9_.]+)`)

// parse reads the settings as HTCondor does, but nothing except the text: no
// include, no command, no environment.
func parse(sources []source) (*config, error) {
	cc := condorconfig.NewEmptyWithOptions(condorconfig.ConfigOptions{SkipDefaults: true, TimeConstants: true,
		NoEnvOverrides: true, NoLocalAccess: true})
	bytesOfMemory, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return nil, fmt.Errorf("hw.memsize: %w", err)
	}
	cc.Set(detectedMemory, strconv.FormatUint(bytesOfMemory>>20, 10))
	known := map[string]bool{detectedMemory: true}
	for _, kv := range (&config{}).conf() {
		known[kv[0]] = true
	}
	for _, s := range sources {
		// Without the end of the last line its number would be one too low.
		if err := cc.ReadSource(s.name, io.MultiReader(bytes.NewReader(s.text), strings.NewReader("\n"))); err != nil {
			return nil, err
		}
		// A lab may have names of its own, for use in other values.
		for _, name := range cc.AssignedNames() {
			value, _ := cc.RawValue(name)
			for _, m := range refRE.FindAllStringSubmatch(value, -1) {
				known[strings.ToUpper(m[1])] = true
			}
		}
	}

	r := &reader{cc: cc}
	cc.SetKnobErrorHandler(func(k condorconfig.Knob, _ string, err error) { r.bad(k.Name(), err) })
	// A misspelled setting must not pass for its default.
	for upper, name := range cc.AssignedNames() {
		if !known[upper] {
			r.bad(name, errors.New("not a setting of htc-mac"))
		} else if _, _, err := cc.GetChecked(name); err != nil {
			r.bad(name, err)
		}
	}
	c := &config{
		AllowedUsers:  knobUsers.Get(cc),
		WhileLoggedIn: knobLoggedIn.Get(cc),
		Proxy:         int(r.number(knobProxy, 0, math.MaxUint16)),
		Execute:       r.path(knobExecute),
		JobUser:       knobJobUser.Get(cc),
		Software:      r.path(knobSoftware),
		GPU:           knobGPU.Get(cc),
		MemoryMB:      r.memory(),
		MaxProcesses:  int(r.number(knobMaxProcesses, 0, math.MaxInt32)),
		Port:          int(r.number(knobPort, 0, math.MaxUint16)),
		GuardSocket:   r.path(knobGuardSocket),
		OwnerFile:     r.path(knobOwnerFile),
		IdleSeconds:   int(r.number(knobIdle, 1, math.MaxInt32)),
		LeaveSeconds:  int(r.number(knobLeave, 0, math.MaxInt32)),
		FreeDiskMB:    r.number(knobFreeDisk, 0, math.MaxInt32),
		JobsDiskMB:    r.number(knobJobsDisk, 0, math.MaxInt32),
		SimulateIdle:  r.path(knobSimulateIdle),

		CollectorRelay: knobCollectorRelay.Get(cc),
	}
	if c.Execute == "" {
		r.bad(knobExecute.Name(), errors.New("it must be set"))
	}
	if _, err := c.userListed(); err != nil {
		r.bad(knobUsers.Name(), err)
	}
	slices.Sort(r.errs)
	if len(r.errs) > 0 {
		return nil, errors.New(strings.Join(slices.Compact(r.errs), "\n"))
	}
	return c, nil
}

// reader reads settings and keeps what is wrong with them.
type reader struct {
	cc   *condorconfig.Config
	errs []string
}

// bad says what is wrong with a setting: its file and line, name and value.
func (r *reader) bad(name string, err error) {
	where := ""
	if o, ok := r.cc.Origin(name); ok && o.Kind == condorconfig.OriginText {
		where = fmt.Sprintf("%s:%d: ", o.Name, o.Line)
	}
	if raw, ok := r.cc.RawValue(name); ok {
		name += " = " + raw
	}
	r.errs = append(r.errs, fmt.Sprintf("%s%s: %v", where, name, err))
}

func (r *reader) number(k condorconfig.IntKnob, least, most int64) int64 {
	return r.inRange(k.Name(), k.Get(r.cc), least, most)
}

func (r *reader) inRange(name string, n, least, most int64) int64 {
	if n < least || n > most {
		r.bad(name, fmt.Errorf("want a number from %d to %d", least, most))
		return 0
	}
	return n
}

func (r *reader) memory() int {
	v, _ := r.cc.Get(memoryName)
	if strings.TrimSpace(v) == "" {
		detected, _ := r.cc.Get(detectedMemory)
		v = detected + " * 5 / 8"
	}
	n, err := condorconfig.ParseInteger(v)
	if err != nil {
		r.bad(memoryName, err)
		return 0
	}
	return int(r.inRange(memoryName, n, 0, math.MaxInt32))
}

func (r *reader) path(k condorconfig.StringKnob) string {
	v := k.Get(r.cc)
	if v != "" && !filepath.IsAbs(v) {
		r.bad(k.Name(), errors.New("want an absolute path"))
	}
	return v
}

var userRE = regexp.MustCompile(`^[A-Za-z0-9._+-]+@[A-Za-z0-9.-]+$`)

// userListed is the ClassAd expression for the allowed users. With nobody on
// the list it is false for every job.
func (c *config) userListed() (string, error) {
	if len(c.AllowedUsers) == 1 && c.AllowedUsers[0] == "*" {
		return "True", nil
	}
	for _, u := range c.AllowedUsers {
		if !userRE.MatchString(u) {
			return "", fmt.Errorf("%q is not name@domain", u)
		}
	}
	if len(c.AllowedUsers) == 0 {
		return "False", nil
	}
	return fmt.Sprintf(`stringListIMember(TARGET.User, "%s")`, strings.Join(c.AllowedUsers, ", ")), nil
}

// tellSettings prints the part of the settings that HTCondor has to know, as
// its configuration.
func tellSettings(c *config) error {
	listed, err := c.userListed()
	if err != nil {
		return err
	}
	fmt.Printf("UserListed = %s\nMEMORY = %d\n%s = %t\n%s = %d\n%s = %t\nNETWORK_HOSTNAME = %s\n", listed, c.MemoryMB, knobGPU.Name(), c.GPU,
		knobJobsDisk.Name(), c.JobsDiskMB, knobCollectorRelay.Name(), c.CollectorRelay, poolName(macName()))
	if name := privateNetwork(); name != "" {
		fmt.Printf("PRIVATE_NETWORK_NAME = %s\n", name)
	}
	return nil
}
