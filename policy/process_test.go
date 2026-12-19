package policy

import (
	"slices"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/release"
)

func TestPolicyOnProcesses(t *testing.T) {
	p := Policy{
		Programs:          []string{"/opt/x/bin/x", "/opt/x/libexec/reload"},
		ConfigDirs:        []string{"/private/var/x/pool.d", "/private/var/x/tokens.d"},
		Environment:       []string{"HTC_MAC_DEBUG"},
		Users:             []string{"_htcondor"},
		CondorSettings:    []string{"COLLECTOR_HOST"},
		CondorExpressions: []string{"AllowedJobs"},
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		change func(*release.Component)
		reason string // empty if it is allowed
	}{
		"nothing": {func(*release.Component) {}, ""},
		"allowed settings": {func(c *release.Component) {
			c.Files = []release.File{conf("# x\nCOLLECTOR_HOST = cm\nallowedjobs = True\n")}
		}, ""},
		"another setting": {func(c *release.Component) {
			c.Files = []release.File{conf("COLLECTOR_HOST = cm\nDAEMON_LIST = MASTER\n")}
		},
			"file pool.conf: setting DAEMON_LIST is not allowed"},
		"an expression": {func(c *release.Component) {
			c.Files = []release.File{conf("allowedJobs = TARGET.Owner == \"a) || (b\" || TARGET.x =?= 1\n")}
		}, ""},
		"an expression that ends START": {func(c *release.Component) { c.Files = []release.File{conf("AllowedJobs = True) || (True\n")} },
			"file pool.conf: line 1: AllowedJobs: \"True) || (True\" is not a ClassAd expression"},
		"an expression with a macro": {func(c *release.Component) { c.Files = []release.File{conf("# x\nAllowedJobs = $(START)\n")} },
			"file pool.conf: line 2: AllowedJobs: \"$(START)\": an expression here may not hold $"},
		"an expression that ends START in old ClassAds": {func(c *release.Component) {
			c.Files = []release.File{conf(`AllowedJobs = "\\" == ") || True // "` + "\n")}
		}, `file pool.conf: line 1: AllowedJobs: "\"\\\\\" == \") || True // \"": an expression here may not hold $ or \`},
		"a quote in a plain value": {func(c *release.Component) { c.Files = []release.File{conf(`COLLECTOR_HOST = cm" || True` + "\n")} },
			`file pool.conf: line 1: COLLECTOR_HOST: "cm\" || True": a value here may not hold " or \`},
		"an empty expression": {func(c *release.Component) { c.Files = []release.File{conf("AllowedJobs =\n")} },
			"AllowedJobs: an expression may not be empty"},
		"a command": {func(c *release.Component) { c.Files = []release.File{conf("include command : /usr/bin/touch /x\n")} },
			"file pool.conf: line 1 is not of the form NAME = value"},
		"a local name": {func(c *release.Component) { c.Files = []release.File{conf("MASTER.COLLECTOR_HOST = cm\n")} },
			"file pool.conf: line 1 is not of the form NAME = value"},
		"allowed user":       {func(c *release.Component) { c.User = "_htcondor" }, ""},
		"another user":       {func(c *release.Component) { c.User = "admin" }, "running as admin is not allowed"},
		"root by name":       {func(c *release.Component) { c.User = "root" }, "running as root is not allowed"},
		"another program":    {func(c *release.Component) { c.Program = "/opt/x/bin/y" }, "running /opt/x/bin/y"},
		"program spelled ok": {func(c *release.Component) { c.Program = "/opt/x/libexec/reload" }, ""},
		"another reload":     {func(c *release.Component) { c.Reload = []string{"/bin/sh", "-c", "x"} }, "running /bin/sh"},
		"another drain":      {func(c *release.Component) { c.Drain = []string{"/bin/sh"} }, "running /bin/sh"},
		"another idle":       {func(c *release.Component) { c.Idle = []string{"/bin/sh"} }, "running /bin/sh"},
		"another config dir": {func(c *release.Component) { c.ConfigDir = "/private/var/x" }, "owning /private/var/x"},
		"below a config dir": {func(c *release.Component) { c.ConfigDir = "/private/var/x/pool.d/sub" }, "owning /private/var/x/pool.d/sub"},
		"another token dir":  {func(c *release.Component) { c.TokenFile = "/private/var/x/pool.d/token" }, ""},
		"token elsewhere":    {func(c *release.Component) { c.TokenFile = "/etc/token" }, "owning /etc"},
		"allowed variable":   {func(c *release.Component) { c.Env = map[string]string{"HTC_MAC_DEBUG": "1"} }, ""},
		"another variable":   {func(c *release.Component) { c.Env = map[string]string{"LANG": "C"} }, "setting LANG is not allowed"},
		"variable in case":   {func(c *release.Component) { c.Env = map[string]string{"htc_mac_debug": "1"} }, "setting htc_mac_debug is not allowed"},
		"DYLD_ variable": {func(c *release.Component) { c.Env = map[string]string{"DYLD_INSERT_LIBRARIES": "/x"} },
			"setting DYLD_INSERT_LIBRARIES is never allowed"},
		"program in a config dir": {func(c *release.Component) { c.Program = "/private/var/x/tokens.d/x" }, "it lies in /private/var/x/tokens.d"},
		"in a config dir by /var": {func(c *release.Component) { c.Program = "/var/x/tokens.d/x" }, "it lies in /private/var/x/tokens.d"},
		"in a config dir in capitals": {func(c *release.Component) { c.Program = "/private/var/x/Tokens.D/x" },
			"it lies in /private/var/x/tokens.d"},
		"config dir by /var":     {func(c *release.Component) { c.ConfigDir = "/var/x/pool.d" }, ""},
		"config dir in capitals": {func(c *release.Component) { c.ConfigDir = "/private/var/x/Pool.d" }, "owning /private/var/x/Pool.d"},
		"program in capitals":    {func(c *release.Component) { c.Program = "/opt/x/bin/X" }, "running /opt/x/bin/X is not allowed"},
	} {
		comp := release.Component{Name: "c", Kind: release.KindProcess, Program: "/opt/x/bin/x",
			ConfigDir: "/private/var/x/pool.d", TokenFile: "/private/var/x/tokens.d/pool",
			Reload: []string{"/opt/x/libexec/reload"}}
		c.change(&comp)
		err := p.Check(&release.Release{Platform: "darwin/arm64", Components: []release.Component{comp}}, nil)
		if (err == nil) != (c.reason == "") || err != nil && !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Listed or not, these a process may not do.
	listed := p
	listed.Programs = append(slices.Clone(p.Programs), "/private/var/x/pool.d/run")
	listed.Environment = []string{"PATH", "DYLD_LIBRARY_PATH"}
	comp := release.Component{Name: "c", Kind: release.KindProcess, Program: "/private/var/x/pool.d/run",
		Env: map[string]string{"PATH": "/tmp", "DYLD_LIBRARY_PATH": "/tmp"}}
	err := listed.Check(&release.Release{Platform: "darwin/arm64", Components: []release.Component{comp}}, nil)
	for _, want := range []string{"running /private/var/x/pool.d/run is not allowed: it lies in", "setting PATH is never allowed",
		"setting DYLD_LIBRARY_PATH is never allowed"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("listed: %v; want %q", err, want)
		}
	}
	for _, bad := range []Policy{{Programs: []string{"x"}}, {ConfigDirs: []string{"/a/../b"}},
		{Programs: []string{"/a/b/c"}, ConfigDirs: []string{"/a/b"}}, {Environment: []string{"A-B"}},
		{Programs: []string{"/var/a/b"}, ConfigDirs: []string{"/private/var/a"}}, {Programs: []string{"/a/B/c"}, ConfigDirs: []string{"/a/b"}},
		{ConfigDirs: []string{"/a/\u00fc"}}, {Users: []string{"a b"}}, {Users: []string{"Admin"}},
		{CondorSettings: []string{"include"}}, {CondorSettings: []string{"STARTD.START"}}, {CondorSettings: []string{"A B"}},
		{CondorExpressions: []string{"if"}}, {CondorExpressions: []string{"STARTD.START"}},
		{Environment: []string{"PATH"}}, {Environment: []string{"Dyld_Insert_Libraries"}}} {
		if bad.Validate() == nil {
			t.Errorf("%+v: accepted", bad)
		}
	}
	if got := (&Policy{}).Lacks(&p); strings.Join(got, "|") != "programs /opt/x/bin/x, /opt/x/libexec/reload|config_dirs /private/var/x/pool.d, /private/var/x/tokens.d|environment HTC_MAC_DEBUG|users _htcondor|condor_settings COLLECTOR_HOST|condor_expressions AllowedJobs" {
		t.Errorf("lacks %q", got)
	}
	if def, err := Default(); err != nil || len(def.Programs)+len(def.ConfigDirs)+len(def.Environment)+len(def.Users)+len(def.CondorSettings)+len(def.CondorExpressions) > 0 {
		t.Errorf("the default allows processes: %+v %v", def, err)
	}
}

// conf is a file of HTCondor's configuration.
func conf(text string) release.File { return release.File{Path: "pool.conf", Template: text} }

// A name of the list counts in any case.
func TestCondorSettingsInAnyCase(t *testing.T) {
	p := Policy{Programs: []string{"/opt/x"}, CondorSettings: []string{"collector_host"}}
	comp := release.Component{Name: "c", Kind: release.KindProcess, Program: "/opt/x", Files: []release.File{conf("COLLECTOR_HOST = x\n")}}
	if err := p.Check(&release.Release{Platform: "darwin/arm64", Components: []release.Component{comp}}, nil); err != nil {
		t.Error(err)
	}
	if got := p.Lacks(&Policy{CondorSettings: []string{"Collector_Host"}}); len(got) != 0 {
		t.Errorf("lacks %q", got)
	}
}
