package main

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const shippedConf = "../../package/htc-mac.conf"

func readFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name) //nolint:gosec // the test's own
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
	writeFile(t, filepath.Join(etc, packageConf), readFile(t, shippedConf), 0o644)
	return program, etc
}

func shipped(t *testing.T) config {
	t.Helper()
	memory, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		t.Fatal(err)
	}
	const v = "/private/var/htc-mac"
	return config{Execute: v + "/execute", JobUser: "_htcjob1", GPU: true, MemoryMB: int(memory >> 20 * 5 / 8), MaxProcesses: 512, //nolint:gosec // a Mac's
		GuardSocket: v + "/run/guard", OwnerFile: v + "/run/owner", IdleSeconds: 900, LeaveSeconds: 10, FreeDiskMB: 10000}
}

// The package's file lets nobody's jobs run, and says the defaults.
func TestShippedSettings(t *testing.T) {
	want := shipped(t)
	text := readFile(t, shippedConf)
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
	base := readFile(t, shippedConf)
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
	base := readFile(t, shippedConf)
	for text, want := range map[string]string{
		"\nHTC_MAC_ALLOWED_USERS = alice":                    "50-site.conf:2: HTC_MAC_ALLOWED_USERS = alice: \"alice\" is not name@domain",
		"HTC_MAC_ALLOWED_USERS = *, a@x.edu":                 "50-site.conf:1: HTC_MAC_ALLOWED_USERS",
		"HTC_MAC_ALLOWED_USERS = *@x.edu":                    "50-site.conf:1: HTC_MAC_ALLOWED_USERS",
		"HTC_MAC_ALLOWED_USERS = a@x\") || (True == True":    "50-site.conf:1: HTC_MAC_ALLOWED_USERS",
		"HTC_MAC_ALLOWED_USERS = [\"a@x.edu\"":               "50-site.conf:1: HTC_MAC_ALLOWED_USERS",
		"HTC_MAC_ALLOWED_USERS = $ENV(USER)@x.edu":           "50-site.conf:1: HTC_MAC_ALLOWED_USERS",
		"HTC_MAC_ALLOWED_USER = a@x.edu":                     "50-site.conf:1: HTC_MAC_ALLOWED_USER = a@x.edu: not a setting of htc-mac",
		"HTC_MAC_USERS_ALLOWED = $(HTC_MAC_USERS_ALLOWED) x": "not a setting of htc-mac",
		"START = False":                                "50-site.conf:1: START = False: not a setting of htc-mac",
		"LOCAL_CONFIG_DIR = /tmp":                      "50-site.conf:1: LOCAL_CONFIG_DIR",
		"include : /tmp/x":                             "50-site.conf",
		"include command : /bin/echo X = 1":            "50-site.conf",
		"HTC_MAC_WHILE_LOGGED_IN = perhaps":            "50-site.conf:1: HTC_MAC_WHILE_LOGGED_IN = perhaps",
		"HTC_MAC_WHILE_LOGGED_IN = falsely":            "50-site.conf:1: HTC_MAC_WHILE_LOGGED_IN = falsely",
		"HTC_MAC_PROXY_PORT = http":                    "50-site.conf:1: HTC_MAC_PROXY_PORT = http",
		"HTC_MAC_PROXY_PORT = 70000":                   "50-site.conf:1: HTC_MAC_PROXY_PORT = 70000: want a number from 0 to 65535",
		"HTC_MAC_IDLE_SECONDS = -1":                    "50-site.conf:1: HTC_MAC_IDLE_SECONDS = -1",
		"HTC_MAC_IDLE_SECONDS = 15m":                   "50-site.conf:1: HTC_MAC_IDLE_SECONDS = 15m",
		"MEMORY = lots":                                "50-site.conf:1: MEMORY = lots",
		"MEMORY = -5":                                  "50-site.conf:1: MEMORY = -5",
		"EXECUTE = execute":                            "50-site.conf:1: EXECUTE = execute: want an absolute path",
		"EXECUTE =":                                    "50-site.conf:1: EXECUTE = : it must be set",
		"HTC_MAC_PROXY_PORT = x\nHTC_MAC_JOB_PORT = y": "50-site.conf:1: HTC_MAC_PROXY_PORT = x",
		`{"allowed_users": ["*"]}`:                     "50-site.conf",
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
	if got := users(); got != "a@x b@x" {
		t.Errorf("got %q", got)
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

// settings runs the program as HTCondor does when it reads its configuration.
func (b *bench) settings(env ...string) (string, error) {
	cmd := exec.Command(filepath.Join(b.dir, "bin", "htc-mac"), "settings") //nolint:gosec,noctx // the test's own build
	cmd.Env = append(bare(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestWhatHTCondorIsTold(t *testing.T) {
	b := newBench(t, config{})
	site := filepath.Join(b.dir, "etc", siteDir, siteConf)
	for text, want := range map[string]string{
		"":                                       "UserListed = False\nMEMORY = 0\n",
		"MEMORY = 5\nHTC_MAC_ALLOWED_USERS = *":  "UserListed = True\nMEMORY = 5\n",
		"HTC_MAC_ALLOWED_USERS = a@x.edu b@y":    "UserListed = stringListIMember(TARGET.User, \"a@x.edu, b@y\")\nMEMORY = 0\n",
		"HTC_MAC_ALLOWED_USERS = *, a@x.edu":     "", // HTCondor does not start when the command fails.
		"HTC_MAC_ALLOWED_USERS = a@x\nSTART = 1": "",
	} {
		writeFile(t, site, text, 0o600)
		// A job has a say in its wrapper's environment.
		out, err := b.settings("_CONDOR_HTC_MAC_ALLOWED_USERS=*", "_CONDOR_MEMORY=77", "CONDOR_CONFIG=/dev/null")
		if want == "" && err == nil || want != "" && out != want {
			t.Errorf("%s: %v\n%s", text, err, out)
		}
	}
}

// What the postinstall script of earlier packages wrote.
func oldJSON(t *testing.T, change map[string]string) string {
	t.Helper()
	values := map[string]string{
		"allowed_users": `[]`, "while_logged_in": `false`, "proxy": `0`, "execute": `"/private/var/htc-mac/execute"`,
		"job_user": `"_htcjob1"`, "gpu": `true`, "memory_mb": fmt.Sprint(shipped(t).MemoryMB), "max_processes": `512`,
		"guard_socket": `"/private/var/htc-mac/run/guard"`, "owner_file": `"/private/var/htc-mac/run/owner"`,
		"idle_seconds": `900`, "leave_seconds": `10`, "free_disk_mb": `10000`,
	}
	maps.Copy(values, change)
	var out []string
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if values[name] != "" {
			out = append(out, fmt.Sprintf("  %q: %s", name, values[name]))
		}
	}
	return "{\n" + strings.Join(out, ",\n") + "\n}\n"
}

func TestConvert(t *testing.T) {
	decided := func(users, loggedIn, proxy string) string {
		return strings.TrimSpace("HTC_MAC_ALLOWED_USERS = "+users) + "\nHTC_MAC_WHILE_LOGGED_IN = " + loggedIn + "\nHTC_MAC_PROXY_PORT = " + proxy + "\n"
	}
	for _, c := range []struct {
		change map[string]string
		want   string
		is     func(*config)
	}{
		{nil, decided("", "False", "0"), func(*config) {}},
		{map[string]string{"allowed_users": `["a@x.edu", "b@y"]`, "while_logged_in": `true`, "proxy": `3128`},
			decided("a@x.edu, b@y", "True", "3128"),
			func(c *config) { c.AllowedUsers, c.WhileLoggedIn, c.Proxy = []string{"a@x.edu", "b@y"}, true, 3128 }},
		{map[string]string{"allowed_users": `["*"]`, "memory_mb": `4096`, "idle_seconds": `60`, "software": `"/opt/lab software"`},
			decided("*", "False", "0") + "MEMORY = 4096\nHTC_MAC_SOFTWARE = /opt/lab software\nHTC_MAC_IDLE_SECONDS = 60\n",
			func(c *config) {
				c.AllowedUsers, c.MemoryMB, c.IdleSeconds, c.Software = []string{"*"}, 4096, 60, "/opt/lab software"
			}},
		// What the old file left out had other defaults.
		{map[string]string{"gpu": "", "max_processes": "", "free_disk_mb": "", "idle_seconds": "", "job_user": ""},
			decided("", "False", "0") + "HTC_MAC_GPU = False\nHTC_MAC_MAX_PROCESSES = 0\nHTC_MAC_FREE_DISK_MB = 0\nSLOT1_USER =\n",
			func(c *config) { c.GPU, c.MaxProcesses, c.FreeDiskMB, c.JobUser = false, 0, 0, "" }},
	} {
		program, etc := newEtc(t)
		old, site := filepath.Join(etc, oldSettings), filepath.Join(etc, siteDir, siteConf)
		text := oldJSON(t, c.change)
		writeFile(t, old, text, 0o644)
		if _, err := loadFrom(program, etc); err == nil || !strings.Contains(err.Error(), old) {
			t.Error("before it is converted:", err)
		}
		did, err := convert(program, etc)
		if err != nil || !strings.HasPrefix(did, "warning: ") || !strings.Contains(did, site) {
			t.Fatalf("%v: %s, %v", c.change, did, err)
		}
		_, got, _ := strings.Cut(readFile(t, site), "every setting.\n")
		if got != c.want {
			t.Errorf("%v: wrote\n%swant\n%s", c.change, got, c.want)
		}
		if info, err := os.Stat(site); err != nil || info.Mode().Perm() != 0o644 {
			t.Error(info.Mode(), err)
		}
		want := shipped(t)
		c.is(&want)
		if is, err := loadFrom(program, etc); err != nil || !reflect.DeepEqual(*is, want) {
			t.Errorf("%v: %+v, want %+v: %v", c.change, is, want, err)
		}
		if exists(old) || readFile(t, old+".old") != text {
			t.Error("the old file was not kept under its new name")
		}
		// The second time there is nothing to do.
		if did, err := convert(program, etc); did != "" || err != nil {
			t.Error("again:", did, err)
		}
		if entries, err := os.ReadDir(filepath.Dir(site)); err != nil || len(entries) != 1 {
			t.Error("left behind:", entries, err)
		}
	}
}

// Old settings that cannot be read change nothing, and stop the program.
func TestConvertRefuses(t *testing.T) {
	for what, text := range map[string]string{
		"nothing":            "",
		"not JSON":           "HTC_MAC_ALLOWED_USERS = *\n",
		"cut short":          strings.TrimSuffix(oldJSON(t, map[string]string{"allowed_users": `["*"]`}), "}\n"),
		"more after it":      oldJSON(t, map[string]string{"allowed_users": `["*"]`}) + "}",
		"null":               "null",
		"a list":             `["*"]`,
		"misspelled":         oldJSON(t, map[string]string{"allowed_user": `["a@x.edu"]`}),
		"another type":       oldJSON(t, map[string]string{"allowed_users": `"*"`}),
		"not a user":         oldJSON(t, map[string]string{"allowed_users": `["alice"]`}),
		"two in one":         oldJSON(t, map[string]string{"allowed_users": `["a@x, b@x"]`}),
		"a list in a string": oldJSON(t, map[string]string{"allowed_users": `["[\"*\"]"]`}),
		"a macro":            oldJSON(t, map[string]string{"allowed_users": `["$(DETECTED_MEMORY)@x"]`}),
		"another line":       oldJSON(t, map[string]string{"allowed_users": `["a@x.edu\nHTC_MAC_WHILE_LOGGED_IN = True"]`}),
		"a path of two":      oldJSON(t, map[string]string{"software": `"/x\nHTC_MAC_ALLOWED_USERS = *"`}),
		"a negative number":  oldJSON(t, map[string]string{"memory_mb": `-1`}),
		"no such port":       oldJSON(t, map[string]string{"proxy": `70000`}),
		"no execute":         oldJSON(t, map[string]string{"execute": ""}),
		"others can write":   oldJSON(t, nil),
	} {
		program, etc := newEtc(t)
		old, site := filepath.Join(etc, oldSettings), filepath.Join(etc, siteDir, siteConf)
		mode := os.FileMode(0o644)
		if what == "others can write" {
			mode = 0o666
		}
		writeFile(t, old, text, mode)
		if did, err := convert(program, etc); err == nil || !strings.Contains(err.Error(), old) {
			t.Errorf("%s: %s, %v", what, did, err)
		}
		if exists(site) || readFile(t, old) != text {
			t.Errorf("%s: the files were changed", what)
		}
		if c, err := loadFrom(program, etc); err == nil || !strings.Contains(err.Error(), old) {
			t.Errorf("%s: the program goes on with %+v", what, c)
		}
	}
}

// With a new file there, the old one is left alone.
func TestConvertKeepsTheNewFile(t *testing.T) {
	program, etc := newEtc(t)
	old, site := filepath.Join(etc, oldSettings), filepath.Join(etc, siteDir, siteConf)
	text := oldJSON(t, map[string]string{"allowed_users": `["*"]`})
	writeFile(t, old, text, 0o644)
	writeFile(t, site, "HTC_MAC_ALLOWED_USERS = a@x.edu\n", 0o644)
	did, err := convert(program, etc)
	if err != nil || !strings.HasPrefix(did, "warning: ") || !strings.Contains(did, "is not read") {
		t.Error(did, err)
	}
	if readFile(t, old) != text || readFile(t, site) != "HTC_MAC_ALLOWED_USERS = a@x.edu\n" {
		t.Error("a file was changed")
	}
	if c, err := loadFrom(program, etc); err != nil || !slices.Equal(c.AllowedUsers, []string{"a@x.edu"}) {
		t.Error(c, err)
	}
}

// The installer runs "htc-mac convert" and goes on whatever it says.
func TestConvertCommand(t *testing.T) {
	b := newBench(t, config{})
	old := filepath.Join(b.dir, "etc", oldSettings)
	run := func() (string, error) {
		cmd := exec.CommandContext(t.Context(), filepath.Join(b.dir, "bin", "htc-mac"), "convert") //nolint:gosec // the test's own build
		cmd.Env = bare()
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := run(); out != "" || err != nil {
		t.Error("with nothing to convert:", out, err)
	}
	writeFile(t, old, "{", 0o644)
	if out, err := run(); err == nil || !strings.Contains(out, old) {
		t.Error("what is not JSON was converted:", out)
	}
	if out, err := b.settings(); err == nil {
		t.Error("HTCondor was told", out)
	}
	writeFile(t, old, `{"execute": "/x", "allowed_users": ["a@x.edu"], "memory_mb": 7}`, 0o644)
	if out, err := run(); err != nil || !strings.HasPrefix(out, "htc-mac: warning: ") {
		t.Error(out, err)
	}
	if out, err := b.settings(); out != "UserListed = stringListIMember(TARGET.User, \"a@x.edu\")\nMEMORY = 7\n" {
		t.Error(out, err)
	}
}
