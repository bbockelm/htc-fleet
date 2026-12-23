package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const (
	shippedConf = "../../package/htc-mac.conf"
	siteConf    = "50-site.conf" // the package makes it, once
)

// shippedText is the package's file.
func shippedText(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(shippedConf)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeFile(t *testing.T, name, text string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(name, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(name, mode); err != nil { // whatever the umask
		t.Fatal(err)
	}
}

// newEtc is a directory of settings with the package's file.
func newEtc(t *testing.T) (program, etc string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	program, etc = filepath.Join(dir, "bin", "htc-mac"), filepath.Join(dir, "etc")
	for _, d := range []string{filepath.Dir(program), filepath.Join(etc, siteDir)} {
		if err := os.MkdirAll(d, 0o755); err != nil { //nolint:gosec // as the package makes them
			t.Fatal(err)
		}
	}
	writeFile(t, program, "", 0o755)
	writeFile(t, filepath.Join(etc, packageConf), shippedText(t), 0o644)
	return program, etc
}

func shipped(t *testing.T) config {
	t.Helper()
	memory, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		t.Fatal(err)
	}
	const v = "/private/var/htc-mac"
	return config{Execute: v + "/execute/execute", JobUser: "_htcjob1", GPU: true, MemoryMB: int(memory >> 20 * 5 / 8), MaxProcesses: 512, //nolint:gosec // a Mac's
		GuardSocket: v + "/run/guard", OwnerFile: v + "/run/owner", IdleSeconds: 900, LeaveSeconds: 10, FreeDiskMB: 10000, CollectorRelay: true}
}

// The package's file lets nobody's jobs run, and says the defaults.
func TestShippedSettings(t *testing.T) {
	want := shipped(t)
	text := shippedText(t)
	commented := regexp.MustCompile(`(?m)^# ([A-Z][A-Z0-9_]+ =)`)
	for what, text := range map[string]string{"as shipped": text, "with each default set": commented.ReplaceAllString(text, "$1")} {
		c, err := parse([]source{{packageConf, []byte(text)}})
		if err != nil {
			t.Fatal(what, err)
		}
		if !reflect.DeepEqual(*c, want) {
			t.Errorf("%s: %+v, want %+v", what, *c, want)
		}
	}
	for _, kv := range want.conf() {
		if n := len(regexp.MustCompile(`(?m)^(# )?`+kv[0]+` =`).FindAllString(text, -1)); n != 1 {
			t.Errorf("%s is there %d times", kv[0], n)
		}
	}
}

func TestSettings(t *testing.T) {
	base := shippedText(t)
	for text, change := range map[string]func(*config){
		"":                                     func(*config) {},
		"HTC_MAC_ALLOWED_USERS = a@x.edu, b@y": func(c *config) { c.AllowedUsers = []string{"a@x.edu", "b@y"} },
		"HTC_MAC_ALLOWED_USERS = a@x.edu b@y":  func(c *config) { c.AllowedUsers = []string{"a@x.edu", "b@y"} },
		"HTC_MAC_ALLOWED_USERS = a@x.edu, \\\n  b@y,":                      func(c *config) { c.AllowedUsers = []string{"a@x.edu", "b@y"} },
		"LAB = a@x.edu\nhtc_mac_allowed_users = $(LAB), b@y":               func(c *config) { c.AllowedUsers = []string{"a@x.edu", "b@y"} },
		"HTC_MAC_ALLOWED_USERS = *\nHTC_MAC_WHILE_LOGGED_IN = true":        func(c *config) { c.AllowedUsers, c.WhileLoggedIn = []string{"*"}, true },
		"HTC_MAC_ALLOWED_USERS = *\nHTC_MAC_ALLOWED_USERS =":               func(*config) {},
		"HTC_MAC_PROXY_PORT = 3128\nHTC_MAC_JOB_PORT = 8000":               func(c *config) { c.Proxy, c.Port = 3128, 8000 },
		"HTC_MAC_IDLE_SECONDS = 2 * $(MINUTE)\nHTC_MAC_LEAVE_SECONDS = 20": func(c *config) { c.IdleSeconds, c.LeaveSeconds = 120, 20 },
		"MEMORY = 2 * 1024\nHTC_MAC_GPU = False":                           func(c *config) { c.MemoryMB, c.GPU = 2048, false },
		"HTC_MAC_MAX_PROCESSES = 0\nHTC_MAC_IDLE_SECONDS =":                func(c *config) { c.MaxProcesses = 0 },
		"MEMORY =\nHTC_MAC_WHILE_LOGGED_IN =":                              func(*config) {},
		"HTC_MAC_JOBS_DISK_MB = 100 * 1024":                                func(c *config) { c.JobsDiskMB = 102400 },
	} {
		want := shipped(t)
		change(&want)
		c, err := parse([]source{{packageConf, []byte(base)}, {siteConf, []byte(text)}})
		if err != nil {
			t.Errorf("%s: %v", text, err)
		} else if !reflect.DeepEqual(*c, want) {
			t.Errorf("%s: %+v, want %+v", text, *c, want)
		}
	}
}

// A wrong value stops the program, with the setting's file and name.
func TestWrongSettings(t *testing.T) {
	base := shippedText(t)
	for text, want := range map[string]string{
		"\nHTC_MAC_ALLOWED_USERS = alice":                    "50-site.conf:2: HTC_MAC_ALLOWED_USERS = alice: \"alice\" is not name@domain",
		"HTC_MAC_ALLOWED_USERS = *, a@x.edu":                 "50-site.conf:1: HTC_MAC_ALLOWED_USERS",
		"HTC_MAC_ALLOWED_USERS = *@x.edu":                    "50-site.conf:1: HTC_MAC_ALLOWED_USERS",
		"HTC_MAC_ALLOWED_USERS = a@x\") || (True == True":    "50-site.conf:1: HTC_MAC_ALLOWED_USERS",
		"HTC_MAC_ALLOWED_USERS = [\"a@x.edu\"":               "50-site.conf:1: HTC_MAC_ALLOWED_USERS",
		"HTC_MAC_ALLOWED_USERS = $ENV(USER)@x.edu":           "50-site.conf:1: HTC_MAC_ALLOWED_USERS",
		"HTC_MAC_ALLOWED_USER = a@x.edu":                     "50-site.conf:1: HTC_MAC_ALLOWED_USER = a@x.edu: not a setting of htc-mac",
		"HTC_MAC_USERS_ALLOWED = $(HTC_MAC_USERS_ALLOWED) x": "not a setting of htc-mac",
		"START = False":                                  "50-site.conf:1: START = False: not a setting of htc-mac",
		"HTC_MAC_JOBS_DISK_MB = -1":                      "50-site.conf:1: HTC_MAC_JOBS_DISK_MB",
		"LOCAL_CONFIG_DIR = /tmp":                        "50-site.conf:1: LOCAL_CONFIG_DIR",
		"include : /tmp/x":                               "50-site.conf",
		"include command : /bin/echo X = 1":              "50-site.conf",
		"HTC_MAC_WHILE_LOGGED_IN = perhaps":              "50-site.conf:1: HTC_MAC_WHILE_LOGGED_IN = perhaps",
		"HTC_MAC_WHILE_LOGGED_IN = falsely":              "50-site.conf:1: HTC_MAC_WHILE_LOGGED_IN = falsely",
		"HTC_MAC_PROXY_PORT = http":                      "50-site.conf:1: HTC_MAC_PROXY_PORT = http",
		"HTC_MAC_PROXY_PORT = 70000":                     "50-site.conf:1: HTC_MAC_PROXY_PORT = 70000: want a number from 0 to 65535",
		"HTC_MAC_IDLE_SECONDS = -1":                      "50-site.conf:1: HTC_MAC_IDLE_SECONDS = -1",
		"HTC_MAC_IDLE_SECONDS = 15m":                     "50-site.conf:1: HTC_MAC_IDLE_SECONDS = 15m",
		"HTC_MAC_IDLE_SECONDS = 0":                       "50-site.conf:1: HTC_MAC_IDLE_SECONDS = 0: want a number from 1 to 2147483647",
		"HTC_MAC_IDLE_SECONDS = 1 / 2":                   "50-site.conf:1: HTC_MAC_IDLE_SECONDS = 1 / 2: want a number from 1",
		"HTC_MAC_SOFTWARE = /opt/$ENV(USER)":             "50-site.conf:1: HTC_MAC_SOFTWARE = /opt/$ENV(USER): $ENV() is not allowed",
		"A = /$(B)\nB = /$(A)\nHTC_MAC_SOFTWARE = /$(A)": "50-site.conf:3: HTC_MAC_SOFTWARE",
		"MEMORY = lots":                                  "50-site.conf:1: MEMORY = lots",
		"MEMORY = -5":                                    "50-site.conf:1: MEMORY = -5",
		"EXECUTE = execute":                              "50-site.conf:1: EXECUTE = execute: want an absolute path",
		"EXECUTE =":                                      "50-site.conf:1: EXECUTE = : it must be set",
		"HTC_MAC_PROXY_PORT = x\nHTC_MAC_JOB_PORT = y":   "50-site.conf:1: HTC_MAC_PROXY_PORT = x",
		`{"allowed_users": ["*"]}`:                       "50-site.conf",
	} {
		_, err := parse([]source{{packageConf, []byte(base)}, {siteConf, []byte(text)}})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s", text, err, want)
		}
	}
}

func TestSettingsOfSeveralFiles(t *testing.T) {
	program, etc := newEtc(t)
	users := func() string {
		t.Helper()
		c, err := loadFrom(program, etc)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(c.AllowedUsers, " ")
	}
	if got := users(); got != "" {
		t.Error("a new installation allows", got)
	}
	site := filepath.Join(etc, siteDir)
	writeFile(t, filepath.Join(site, "60-more.conf"), "HTC_MAC_ALLOWED_USERS = $(HTC_MAC_ALLOWED_USERS) b@x", 0o644)
	writeFile(t, filepath.Join(site, siteConf), "HTC_MAC_ALLOWED_USERS = a@x", 0o644)
	// HTCondor does not read these either.
	for _, name := range []string{".70-x.conf", "70-x.conf~", "70-x.conf.rpmsave"} {
		writeFile(t, filepath.Join(site, name), "HTC_MAC_ALLOWED_USERS = c@x", 0o644)
	}
	// Nor does it look into directories.
	if err := os.Mkdir(filepath.Join(site, "80-dir.conf"), 0o755); err != nil { //nolint:gosec // as config.d is
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(site, "80-dir.conf", "x.conf"), "HTC_MAC_ALLOWED_USERS = c@x", 0o644)
	if got := users(); got != "a@x b@x" {
		t.Errorf("got %q", got)
	}
	// What an editor or sed leaves behind would win over the file itself.
	for _, name := range []string{"50-site.conf.bak", "50-site.conf.orig", "50-site.conf.save", "50-site.conf.old", "50-site", "README"} {
		writeFile(t, filepath.Join(site, name), "HTC_MAC_ALLOWED_USERS = c@x", 0o644)
		if _, err := loadFrom(program, etc); err == nil || !strings.Contains(err.Error(), filepath.Join(site, name)+":") {
			t.Errorf("%s: %v", name, err)
		}
		if err := os.Remove(filepath.Join(site, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(site); err != nil {
		t.Fatal(err)
	}
	if got := users(); got != "" {
		t.Error("without config.d:", got)
	}
	if err := os.Remove(filepath.Join(etc, packageConf)); err != nil {
		t.Fatal(err)
	}
	if _, err := loadFrom(program, etc); err == nil {
		t.Error("settings without the package's file were accepted")
	}
}

// Settings that other users can change are refused.
func TestSettingsMustBeOurs(t *testing.T) {
	for _, what := range []string{"", packageConf, siteDir, siteDir + "/" + siteConf} {
		for _, how := range []string{"", "g+w", "o+w", "+a everyone allow write", "link"} {
			if what == "" && how == "link" {
				continue // etc is found by its name, whatever it leads to
			}
			program, etc := newEtc(t)
			writeFile(t, filepath.Join(etc, siteDir, siteConf), "HTC_MAC_ALLOWED_USERS = a@x.edu", 0o644)
			name := filepath.Join(etc, what)
			switch how {
			case "":
			case "link":
				if err := os.Rename(name, name+".real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(name+".real", name); err != nil {
					t.Fatal(err)
				}
			default:
				flag, rest, _ := strings.Cut(how, " ")
				args := []string{flag, name}
				if rest != "" {
					args = []string{flag, rest, name}
				}
				if out, err := exec.CommandContext(t.Context(), "/bin/chmod", args...).CombinedOutput(); err != nil { //nolint:gosec // the test's own
					t.Fatal(err, string(out))
				}
			}
			_, err := loadFrom(program, etc)
			if (err != nil) != (how != "") || err != nil && !strings.Contains(err.Error(), "refusing the settings") {
				t.Errorf("%q %q: %v", what, how, err)
			}
		}
	}
}

// Settings that belong neither to root nor to the program's owner are refused.
func TestSettingsOfAnotherOwner(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("the test's files are root's")
	}
	program, etc := newEtc(t)
	if _, err := loadFrom(program, etc); err != nil {
		t.Fatal(err)
	}
	if _, err := loadFrom("/usr/bin/true", etc); err == nil || !strings.Contains(err.Error(), "refusing the settings") {
		t.Error("a program of root's took the settings of another:", err)
	}
	if err := trusted("/private/etc/hosts", uint32(os.Getuid()), 0); err != nil { //nolint:gosec // a uid
		t.Error("a file of root's was refused:", err)
	}
}

func TestJudge(t *testing.T) {
	for _, c := range []struct {
		idle, wanted int
		away, unused bool
	}{
		{0, 900, false, false}, {30, 900, false, false}, {60, 900, true, false}, {900, 900, true, true},
		{4, 5, false, false}, {5, 5, true, true}, {1, 1, true, true},
		{0, 1, false, false}, {0, 0, false, false}, // somebody is there
	} {
		if away, unused := judge(c.idle, c.wanted); away != c.away || unused != c.unused {
			t.Errorf("idle %d of %d: away %v, unused %v", c.idle, c.wanted, away, unused)
		}
	}
}

func TestReady(t *testing.T) {
	for _, c := range []struct {
		unused     bool
		free, want int64
		metered    bool
		ready      bool
	}{
		{true, 10000, 10000, false, true},
		{false, 10000, 10000, false, false},
		{true, 9999, 10000, false, false},
		{true, 10000, 10000, true, false}, // no job starts on a metered network
	} {
		if got := ready(c.unused, c.free, c.want, c.metered); got != c.ready {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

// settings runs the program as HTCondor does when it reads its configuration.
func (b *bench) settings(env ...string) (string, error) {
	cmd := exec.Command(filepath.Join(b.dir, "bin", "htc-mac"), "settings") //nolint:gosec,noctx // the test's own build
	cmd.Env = append(bare(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestWhatHTCondorIsTold(t *testing.T) {
	if !regexp.MustCompile(`^htc-mac-[0-9A-F-]{36}$`).MatchString(privateNetwork()) {
		t.Errorf("the private network is %q", privateNetwork())
	}
	b := newBench(t, config{})
	site := filepath.Join(b.dir, "etc", siteDir, siteConf)
	for text, want := range map[string]string{
		"":                                       "UserListed = False\nMEMORY = 0\nHTC_MAC_GPU = false\nHTC_MAC_JOBS_DISK_MB = 0\nHTC_MAC_COLLECTOR_RELAY = false\n",
		"MEMORY = 5\nHTC_MAC_ALLOWED_USERS = *":  "UserListed = True\nMEMORY = 5\nHTC_MAC_GPU = false\nHTC_MAC_JOBS_DISK_MB = 0\nHTC_MAC_COLLECTOR_RELAY = false\n",
		"HTC_MAC_ALLOWED_USERS = a@x.edu b@y":    "UserListed = stringListIMember(TARGET.User, \"a@x.edu, b@y\")\nMEMORY = 0\nHTC_MAC_GPU = false\nHTC_MAC_JOBS_DISK_MB = 0\nHTC_MAC_COLLECTOR_RELAY = false\n",
		"HTC_MAC_GPU = True":                     "UserListed = False\nMEMORY = 0\nHTC_MAC_GPU = true\nHTC_MAC_JOBS_DISK_MB = 0\nHTC_MAC_COLLECTOR_RELAY = false\n",
		"HTC_MAC_COLLECTOR_RELAY = True":         "UserListed = False\nMEMORY = 0\nHTC_MAC_GPU = false\nHTC_MAC_JOBS_DISK_MB = 0\nHTC_MAC_COLLECTOR_RELAY = true\n",
		"HTC_MAC_JOBS_DISK_MB = 50 * 1024":       "UserListed = False\nMEMORY = 0\nHTC_MAC_GPU = false\nHTC_MAC_JOBS_DISK_MB = 51200\nHTC_MAC_COLLECTOR_RELAY = false\n",
		"HTC_MAC_ALLOWED_USERS = *, a@x.edu":     "", // 50-mac.conf has UserListed = False for when the command fails.
		"HTC_MAC_ALLOWED_USERS = a@x\nSTART = 1": "",
	} {
		writeFile(t, site, text, 0o600)
		// A job has a say in its wrapper's environment.
		out, err := b.settings("_CONDOR_HTC_MAC_ALLOWED_USERS=*", "_CONDOR_MEMORY=77", "CONDOR_CONFIG=/dev/null")
		if want != "" {
			want += "NETWORK_HOSTNAME = " + poolName(macName()) + "\nPRIVATE_NETWORK_NAME = " + privateNetwork() + "\n"
		}
		if want == "" && err == nil || want != "" && out != want {
			t.Errorf("%s: %v\n%s", text, err, out)
		}
	}
}
