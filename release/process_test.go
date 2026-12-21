package release

import (
	"crypto/mldsa"
	"encoding/json"
	"slices"
	"testing"
)

// mac is a release for a Mac in a computer lab.
func mac() *Release {
	return &Release{
		Format: Format, Name: "lab-mac", Version: "1", Platform: "darwin/arm64",
		Variables: map[string]Variable{"collector": {Type: "string"}},
		Components: []Component{
			{Name: "guard", Kind: KindProcess, Program: "/opt/htc-mac/bin/htc-mac", Command: []string{"guard"}},
			{Name: "condor", Kind: KindProcess, Program: "/opt/htc-mac/libexec/start-condor", After: []string{"guard"},
				ConfigDir: "/private/var/htc-mac/pool.d",
				Files:     []File{{Path: "pool.conf", Template: "COLLECTOR_HOST = {{collector}}\n", Reload: true}},
				TokenFile: "/private/var/htc-mac/tokens.d/pool",
				Reload:    []string{"/opt/htc-mac/libexec/reload-condor"}},
		},
	}
}

func TestProcesses(t *testing.T) {
	out, err := mac().Render(map[string]string{"collector": "cm.example.edu"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := out.Components[1].Files[0].Template, "COLLECTOR_HOST = cm.example.edu\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	pub, key := newKey(t)
	e, err := Sign(mac(), key)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := Open(e, []*mldsa.PublicKey{pub}); err != nil || !r.Components[0].IsProcess() {
		t.Errorf("Open: %v", err)
	}
	for name, change := range map[string]func(*Release){
		"no platform":      func(r *Release) { r.Platform = "" },
		"strange platform": func(r *Release) { r.Platform = "darwin" },
		"strange host":     func(r *Release) { r.Host = "vmware" },
		"a Mac in WSL":     func(r *Release) { r.Host = HostWSL },
		"unknown kind":     func(r *Release) { r.Components[0].Kind = "vm" },
		"container on a Mac": func(r *Release) {
			c := sample().Components[0]
			c.Name = "guard"
			r.Components[0] = c
		},
		"Docker network":     func(r *Release) { r.Networks = []Network{{Name: "jobs", Driver: "bridge"}} },
		"isolation":          func(r *Release) { r.Isolation = &Isolation{} },
		"image":              func(r *Release) { r.Components[0].Image = sample().Components[0].Image },
		"mount":              func(r *Release) { r.Components[0].Mounts = []Mount{{Type: "bind", Source: "/x", Target: "/x"}} },
		"network":            func(r *Release) { r.Components[0].Network = "host" },
		"name servers":       func(r *Release) { r.Components[0].DNS = []string{"192.0.2.53"} },
		"Docker socket":      func(r *Release) { r.Components[0].DockerSocket = true },
		"job label":          func(r *Release) { r.Components[0].JobLabel = "job" },
		"no program":         func(r *Release) { r.Components[0].Program = "" },
		"program in PATH":    func(r *Release) { r.Components[0].Program = "sh" },
		"unclean program":    func(r *Release) { r.Components[0].Program = "/opt/../bin/sh" },
		"reload in PATH":     func(r *Release) { r.Components[1].Reload = []string{"sh"} },
		"drain in PATH":      func(r *Release) { r.Components[1].Drain = []string{"drain"} },
		"idle in PATH":       func(r *Release) { r.Components[1].Idle = []string{"idle"} },
		"strange user":       func(r *Release) { r.Components[0].User = "a b" },
		"config dir /":       func(r *Release) { r.Components[1].ConfigDir = "/" },
		"token in /":         func(r *Release) { r.Components[1].TokenFile = "/pool" },
		"unclean config dir": func(r *Release) { r.Components[0].ConfigDir = "/private/var/../etc" },
		"token in config": func(r *Release) {
			r.Components[1].TokenFile = "/private/var/htc-mac/pool.d/pool"
		},
		"config dir below another's": func(r *Release) { r.Components[0].ConfigDir = "/private/var/htc-mac/pool.d/guard" },
		"config dir above another's": func(r *Release) { r.Components[0].ConfigDir = "/private/var/htc-mac" },
		"executable file": func(r *Release) {
			r.Components[1].Files = append(r.Components[1].Files, File{Path: "run", Template: "#!/bin/sh\n", Executable: true})
		},
		"DYLD_ variable":             func(r *Release) { r.Components[0].Env = map[string]string{"DYLD_INSERT_LIBRARIES": "/x.dylib"} },
		"PATH":                       func(r *Release) { r.Components[0].Env = map[string]string{"PATH": "/tmp"} },
		"BASH_ENV":                   func(r *Release) { r.Components[0].Env = map[string]string{"BASH_ENV": "/tmp/x"} },
		"lower-case LD_":             func(r *Release) { r.Components[0].Env = map[string]string{"ld_preload": "/x.so"} },
		"PYTHON variable":            func(r *Release) { r.Components[0].Env = map[string]string{"PYTHONSTARTUP": "/x.py"} },
		"program in its dir":         func(r *Release) { r.Components[1].Program = "/private/var/htc-mac/pool.d/start" },
		"program in its dir by /var": func(r *Release) { r.Components[1].Program = "/var/htc-mac/pool.d/start" },
		"program in its dir in capitals": func(r *Release) {
			r.Components[1].Program = "/private/var/htc-mac/Pool.D/start"
		},
		"config dir below another's by /var": func(r *Release) { r.Components[0].ConfigDir = "/var/htc-mac/pool.d/guard" },
		"config dir in other capitals":       func(r *Release) { r.Components[0].ConfigDir = "/private/var/HTC-mac/pool.d" },
		"program not in ASCII":               func(r *Release) { r.Components[0].Program = "/opt/htc-mac/bin/htc-m\u00e4c" },
		"token not in ASCII":                 func(r *Release) { r.Components[1].TokenFile = "/private/var/htc-mac/tokens.d/p\u00f6ol" },
		"program in another's dir": func(r *Release) {
			r.Components[0].Program = "/private/var/htc-mac/tokens.d/pool"
		},
		"reload in a config dir": func(r *Release) { r.Components[1].Reload = []string{"/private/var/htc-mac/pool.d/r"} },
		"drain in a config dir":  func(r *Release) { r.Components[1].Drain = []string{"/private/var/htc-mac/pool.d/d"} },
		"idle in a config dir":   func(r *Release) { r.Components[1].Idle = []string{"/private/var/htc-mac/pool.d/i"} },
		"report in PATH":         func(r *Release) { r.Components[1].Report = []string{"report"} },
		"report in a config dir": func(r *Release) { r.Components[1].Report = []string{"/private/var/htc-mac/pool.d/r"} },
	} {
		r := mac()
		change(r)
		if r.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	r := mac()
	r.Components[0].ConfigDir = "/private/var/htc-mac/guard.d"
	r.Components[0].User = "_htcondor"
	r.Components[0].Env = map[string]string{"HTC_MAC_DEBUG": "1", "LANG": "C"}
	r.Components[1].Program = "/private/var/htc-mac/pool.dx/start" // beside a directory, not in it
	if err := r.Validate(); err != nil {
		t.Errorf("a directory of its own: %v", err)
	}
	r = mac()
	r.Components[1].Report = []string{"/opt/htc-mac/libexec/report-condor", "--now"}
	if err := r.Validate(); err != nil {
		t.Errorf("report: %v", err)
	}
	if got := r.Components[1].HostPrograms(); !slices.Contains(got, "/opt/htc-mac/libexec/report-condor") {
		t.Errorf("host programs %v", got)
	}
	r = sample()
	r.Components[0].Program = "/bin/sh"
	if r.Validate() == nil {
		t.Error("a container with a program: accepted")
	}
	r = sample()
	r.Components[0].Kind = KindContainer
	if err := r.Validate(); err != nil {
		t.Errorf("kind container: %v", err)
	}
}

func TestRunsOn(t *testing.T) {
	for _, c := range []struct {
		platform, goos, goarch string
		want                   bool
	}{
		{"", "linux", "arm64", true},
		{"", "linux", "amd64", true},
		{"", "darwin", "arm64", false},
		{"linux/arm64", "linux", "arm64", true},
		{"linux/arm64", "linux", "amd64", false},
		{"darwin/arm64", "darwin", "arm64", true},
		{"darwin/arm64", "linux", "arm64", false},
	} {
		if got := (&Release{Platform: c.platform}).RunsOn(c.goos, c.goarch); got != c.want {
			t.Errorf("%q on %s/%s: %v", c.platform, c.goos, c.goarch, got)
		}
	}
}

// TestContainerJSON makes sure that the fields for processes leave the JSON
// of a container as it was, so that hosts keep their containers.
func TestContainerJSON(t *testing.T) {
	data, err := json.Marshal(sample().Components[0])
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["kind"]; ok {
		t.Error("kind is written for a container")
	}
	if _, ok := fields["program"]; ok {
		t.Error("program is written for a container")
	}
	if _, ok := fields["image"]; !ok {
		t.Error("image is not written")
	}
}

func TestRefusedEnv(t *testing.T) {
	for _, name := range []string{"PATH", "dyld_insert_libraries", "PERLLIB", "CLASSPATH", "CONDOR_CONFIG", "_CONDOR_MASTER",
		"_condor_STARTD_CRON_JOBLIST", "SSL_CERT_FILE", "SSL_CERT_DIR", "HTTP_PROXY", "https_proxy", "ALL_PROXY", "no_proxy",
		"FTP_PROXY"} {
		if !RefusedEnv(name) {
			t.Errorf("%s is not refused", name)
		}
	}
	for _, name := range []string{"LANG", "HTC_MAC_DEBUG", "CONDOR", "MY_CONDOR_X", "PROXY"} {
		if RefusedEnv(name) {
			t.Errorf("%s is refused", name)
		}
	}
}

func TestHostPaths(t *testing.T) {
	for _, c := range []struct {
		path, dir           string
		below, within, same bool
	}{
		{"/var/x/y", "/private/var/x", true, true, false},
		{"/private/var/x", "/var/x", true, true, true},
		{"/etc/x", "/private/etc", true, true, false},
		{"/tmp", "/private/tmp", true, true, true},
		{"/private/var/X/y", "/private/var/x", true, false, false},
		{"/private/var/xy", "/private/var/x", false, false, false},
		{"/variable/x", "/private/variable", false, false, false},
		{"/opt/x", "/private/opt", false, false, false},
	} {
		if got := Below(c.path, c.dir); got != c.below {
			t.Errorf("Below(%s, %s) = %v", c.path, c.dir, got)
		}
		if got := Within(c.path, c.dir); got != c.within {
			t.Errorf("Within(%s, %s) = %v", c.path, c.dir, got)
		}
		if got := SamePath(c.path, c.dir); got != c.same {
			t.Errorf("SamePath(%s, %s) = %v", c.path, c.dir, got)
		}
	}
}
