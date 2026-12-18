package policy

import (
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/release"
)

func TestPolicyOnProcesses(t *testing.T) {
	p := Policy{
		Programs:   []string{"/opt/x/bin/x", "/opt/x/libexec/reload"},
		ConfigDirs: []string{"/private/var/x/pool.d", "/private/var/x/tokens.d"},
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		change func(*release.Component)
		reason string // empty if it is allowed
	}{
		"nothing":            {func(*release.Component) {}, ""},
		"another program":    {func(c *release.Component) { c.Program = "/opt/x/bin/y" }, "running /opt/x/bin/y"},
		"program spelled ok": {func(c *release.Component) { c.Program = "/opt/x/libexec/reload" }, ""},
		"another reload":     {func(c *release.Component) { c.Reload = []string{"/bin/sh", "-c", "x"} }, "running /bin/sh"},
		"another drain":      {func(c *release.Component) { c.Drain = []string{"/bin/sh"} }, "running /bin/sh"},
		"another idle":       {func(c *release.Component) { c.Idle = []string{"/bin/sh"} }, "running /bin/sh"},
		"another config dir": {func(c *release.Component) { c.ConfigDir = "/private/var/x" }, "owning /private/var/x"},
		"below a config dir": {func(c *release.Component) { c.ConfigDir = "/private/var/x/pool.d/sub" }, "owning /private/var/x/pool.d/sub"},
		"another token dir":  {func(c *release.Component) { c.TokenFile = "/private/var/x/pool.d/token" }, ""},
		"token elsewhere":    {func(c *release.Component) { c.TokenFile = "/etc/token" }, "owning /etc"},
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
	for _, bad := range []Policy{{Programs: []string{"x"}}, {ConfigDirs: []string{"/a/../b"}}} {
		if bad.Validate() == nil {
			t.Errorf("%+v: accepted", bad)
		}
	}
	if got := (&Policy{}).Lacks(&p); strings.Join(got, "|") != "programs /opt/x/bin/x, /opt/x/libexec/reload|config_dirs /private/var/x/pool.d, /private/var/x/tokens.d" {
		t.Errorf("lacks %q", got)
	}
	if def, err := Default(); err != nil || len(def.Programs)+len(def.ConfigDirs) > 0 {
		t.Errorf("the default allows processes: %+v %v", def, err)
	}
}
