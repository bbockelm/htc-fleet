package release

import (
	"crypto/mldsa"
	"errors"
	"slices"
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func sample() *Release {
	return &Release{
		Format: Format, Name: "test", Version: "1",
		Variables: map[string]Variable{
			"owner_memory_mb": {Type: "int", Default: ptr("1024"), Min: ptr(int64(0)), Max: ptr(int64(65536))},
			"host_name":       {Type: "string"},
			"vpn":             {Type: "bool", Default: ptr("false")},
		},
		Networks: []Network{{Name: "jobs", Driver: "htc-ccb-vpn", After: "vpn"}},
		Components: []Component{
			{Name: "vpn", Image: "example.org/vpn@sha256:" + strings.Repeat("a", 64), Network: "host"},
			{Name: "ep", Image: "example.org/ep@sha256:" + strings.Repeat("b", 64), Network: "bridge",
				After: []string{"vpn"}, ConfigDir: "/root/config", TokenFile: "/etc/condor/tokens.d/pool",
				Env:   map[string]string{"NAME": "{{host_name}}"},
				Files: []File{{Path: "50-ep.conf", Template: "RESERVED = {{ owner_memory_mb }}\nX = $(Y)\nVPN = {{vpn}}\n"}}},
		},
	}
}

func TestRender(t *testing.T) {
	r := sample()
	out, err := r.Render(map[string]string{"host_name": "spark1.example.org", "vpn": "true"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := out.Components[1].Files[0].Template, "RESERVED = 1024\nX = $(Y)\nVPN = true\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := out.Components[1].Env["NAME"]; got != "spark1.example.org" {
		t.Errorf("env: %q", got)
	}
	if !strings.Contains(r.Components[1].Files[0].Template, "{{") || r.Components[1].Env["NAME"] != "{{host_name}}" {
		t.Error("Render changed its receiver")
	}
}

func TestRenderRefusesBadValues(t *testing.T) {
	for name, values := range map[string]map[string]string{
		"missing":            {},
		"undeclared":         {"host_name": "a", "other": "b"},
		"new config line":    {"host_name": "a\nSTARTD_CRON_X_EXECUTABLE=/bin/sh"},
		"unicode line break": {"host_name": "a\u2028b"},
		"macro":              {"host_name": "$(SHELL)"},
		"quote":              {"host_name": `a"b`},
		"nested template":    {"host_name": "{{vpn}}"},
		"trailing newline":   {"host_name": "a\n"},
		"int range":          {"host_name": "a", "owner_memory_mb": "65537"},
		"int spelling":       {"host_name": "a", "owner_memory_mb": "+1"},
		"bool spelling":      {"host_name": "a", "vpn": "True"},
	} {
		if _, err := sample().Render(values); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestValidate(t *testing.T) {
	if err := sample().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Release){
		"unpinned image":      func(r *Release) { r.Components[0].Image = "example.org/vpn:latest" },
		"later dependency":    func(r *Release) { r.Components[0].After = []string{"ep"} },
		"unknown network":     func(r *Release) { r.Components[1].Network = "other" },
		"file escapes":        func(r *Release) { r.Components[1].Files[0].Path = "../x" },
		"absolute file":       func(r *Release) { r.Components[1].Files[0].Path = "/x" },
		"relative bind":       func(r *Release) { r.Components[1].Mounts = []Mount{{Type: "bind", Source: "x", Target: "/x"}} },
		"bind with options":   func(r *Release) { r.Components[1].Mounts = []Mount{{Type: "bind", Source: "/x:/y", Target: "/x"}} },
		"undeclared variable": func(r *Release) { r.Components[1].Files[0].Template = "{{nope}}" },
		"bad default":         func(r *Release) { r.Variables["vpn"] = Variable{Type: "bool", Default: ptr("yes")} },
		"reserved network":    func(r *Release) { r.Networks[0].Name = "host" },
		"repeated component":  func(r *Release) { r.Components[1].Name = "vpn" },
		"other format":        func(r *Release) { r.Format = 3 },
	} {
		r := sample()
		change(r)
		if r.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSignatures(t *testing.T) {
	pub, key := newKey(t)
	other, otherKey := newKey(t)
	e, err := Sign(sample(), key)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := Open(e, []*mldsa.PublicKey{other, pub}); err != nil || r.Name != "test" {
		t.Fatalf("Open: %v", err)
	}
	untrusted := func(what string, e Envelope, keys ...*mldsa.PublicKey) {
		t.Helper()
		if _, err := Open(&e, keys); !errors.Is(err, ErrUntrusted) {
			t.Errorf("%s: %v", what, err)
		}
	}
	untrusted("no keys", *e)
	untrusted("another key", *e, other)
	changed := *e
	changed.Payload = []byte(strings.Replace(string(e.Payload), `"host"`, `"none"`, 1))
	untrusted("changed payload", changed, pub)
	forged, _ := Sign(sample(), otherKey)
	forged.KeyID = KeyID(pub)
	untrusted("borrowed key id", *forged, pub)
	bare := *e
	bare.Signature, _ = key.Sign(nil, e.Payload, nil)
	untrusted("signature without the context", bare, pub)
}

func TestUnknownFieldsAreRefused(t *testing.T) {
	pub, key := newKey(t)
	payload := []byte(`{"format":1,"name":"a","version":"1","epoch":0,"components":[],"new_restriction":true}`)
	signature, err := key.Sign(nil, payload, &mldsa.Options{Context: releaseContext})
	if err != nil {
		t.Fatal(err)
	}
	e := &Envelope{KeyID: KeyID(pub), Payload: payload, Signature: signature}
	if _, err := Open(e, []*mldsa.PublicKey{pub}); err == nil || !strings.Contains(err.Error(), "new_restriction") {
		t.Errorf("got %v", err)
	}
}

func newKey(t *testing.T) (*mldsa.PublicKey, *mldsa.PrivateKey) {
	t.Helper()
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key.PublicKey(), key
}

func TestPublicKeyText(t *testing.T) {
	pub, _ := newKey(t)
	s := FormatPublicKey(pub)
	got, err := ParsePublicKey(s + "\n")
	if err != nil || !got.Equal(pub) {
		t.Fatalf("round trip: %v", err)
	}
	for _, bad := range []string{"", "ml-dsa-87:", s[:len(s)-8], strings.TrimPrefix(s, "ml-dsa-87:"), "ml-dsa-44:" + s[10:]} {
		if _, err := ParsePublicKey(bad); err == nil {
			t.Errorf("accepted %.20q, %d bytes", bad, len(bad))
		}
	}
}

func TestOtherParameterSetsAreRefused(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Sign(sample(), key); err == nil {
		t.Error("signed with ML-DSA-44")
	}
}

// A container's name servers are IP addresses that it can ask itself, and a
// host from before them is not sent a release that has them.
func TestDNSOfAContainer(t *testing.T) {
	r := sample()
	r.Components[1].Network = "jobs"
	r.Components[1].DNS = []string{"10.77.0.1", "2001:db8::53"}
	if err := r.Validate(); err != nil {
		t.Errorf("dns: %v", err)
	}
	if n := r.Needs(); !slices.Equal(n, []string{FeatureDNS}) || !slices.Contains(Features, n[0]) {
		t.Errorf("with dns, it needs %q", n)
	}
	r.Components[1].Report = []string{"report"}
	if n := r.Needs(); !slices.Equal(n, []string{FeatureReport, FeatureDNS}) {
		t.Errorf("with dns and a report, it needs %q", n)
	}
	for _, bad := range []string{"", "10.77.0", "dns.example.org", "10.77.0.1:53", "fe80::1%eth0", "0.0.0.0", "::",
		"2001:DB8::53", "127.0.0.53", "::1", "::ffff:127.0.0.1"} {
		r := sample()
		r.Components[1].DNS = []string{"10.77.0.1", bad}
		if err := r.Validate(); err == nil || !strings.Contains(err.Error(), "dns") {
			t.Errorf("dns %q: %v", bad, err)
		}
	}
}

func TestReportOfAContainer(t *testing.T) {
	r := sample()
	if n := r.Needs(); len(n) != 0 {
		t.Errorf("without a report, it needs %q", n)
	}
	r.Components[0].Report = []string{"report", "now"}
	if n := r.Needs(); !slices.Equal(n, []string{FeatureReport}) || !slices.Contains(Features, n[0]) {
		t.Errorf("with a report, it needs %q", n)
	}
	if err := r.Validate(); err != nil {
		t.Errorf("report: %v", err)
	}
}

// jobsSample is sample with a component that makes jobs' containers through
// a socket of its own.
func jobsSample() *Release {
	r := sample()
	ep := &r.Components[1]
	ep.GPUs, ep.AppArmor, ep.JobLabel = true, "profile htc-ep {}", "org.example.job=true"
	ep.Mounts = []Mount{
		{Type: "bind", Source: "/var/lib/ep/execute", Target: "/var/lib/ep/execute"},
		{Type: "bind", Source: "/run/ep", Target: "/run/ep", ReadOnly: true},
	}
	ep.DockerJobs = &DockerJobs{
		Images: []string{"chtc-job/", "htcondor.org/", "example.org/one"}, Networks: []string{"none", "jobs"},
		DNS:     []string{"10.77.0.1"},
		Binds:   []JobBind{{Path: "/var/lib/ep/execute", Writable: true}, {Path: "/run/ep/cache"}},
		Devices: []string{"/dev/fuse"}, GPUs: true, Seccomp: `{"defaultAction":"SCMP_ACT_ERRNO"}`, AppArmor: true,
		Env: []string{"NVIDIA_DRIVER_CAPABILITIES=compute,utility"}, MinUID: 1900000000,
	}
	return r
}

// A host from before docker_jobs is not sent a release that has it, and what
// it allows jobs stays within what the component has.
func TestDockerJobs(t *testing.T) {
	r := jobsSample()
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if n := r.Needs(); !slices.Equal(n, []string{FeatureDockerJobs}) || !slices.Contains(Features, n[0]) {
		t.Errorf("with docker_jobs, it needs %q", n)
	}
	for name, change := range map[string]func(j *DockerJobs, c *Component){
		"and the Docker socket":     func(_ *DockerJobs, c *Component) { c.DockerSocket = true },
		"no job label":              func(_ *DockerJobs, c *Component) { c.JobLabel = "" },
		"a job label with no value": func(_ *DockerJobs, c *Component) { c.JobLabel = "org.example.job" },
		"a job label of a key":      func(_ *DockerJobs, c *Component) { c.JobLabel = "org.example.job=" },
		"no images":                 func(j *DockerJobs, _ *Component) { j.Images = nil },
		"an image with a tag space": func(j *DockerJobs, _ *Component) { j.Images = []string{"chtc job/"} },
		"all images":                func(j *DockerJobs, _ *Component) { j.Images = []string{"/"} },
		"no networks":               func(j *DockerJobs, _ *Component) { j.Networks = nil },
		"the host's network":        func(j *DockerJobs, _ *Component) { j.Networks = []string{"host"} },
		"Docker's bridge":           func(j *DockerJobs, _ *Component) { j.Networks = []string{"bridge"} },
		"a network not released":    func(j *DockerJobs, _ *Component) { j.Networks = []string{"owners"} },
		"a loopback name server":    func(j *DockerJobs, _ *Component) { j.DNS = []string{"127.0.0.53"} },
		"a bind the component lacks": func(j *DockerJobs, _ *Component) {
			j.Binds = []JobBind{{Path: "/etc"}}
		},
		"a bind beside a mount": func(j *DockerJobs, _ *Component) {
			j.Binds = []JobBind{{Path: "/var/lib/ep/execute2"}}
		},
		"a writable bind of a read-only mount": func(j *DockerJobs, _ *Component) {
			j.Binds = []JobBind{{Path: "/run/ep/cache", Writable: true}}
		},
		"a bind below a writable mount": func(j *DockerJobs, _ *Component) {
			j.Binds = []JobBind{{Path: "/var/lib/ep/execute/jobs", Writable: true}}
		},
		"a read-only bind below a writable mount": func(j *DockerJobs, _ *Component) {
			j.Binds = []JobBind{{Path: "/var/lib/ep/execute/jobs"}}
		},
		"an unclean bind":          func(j *DockerJobs, _ *Component) { j.Binds = []JobBind{{Path: "/var/lib/ep/execute/../.."}} },
		"a device not in /dev":     func(j *DockerJobs, _ *Component) { j.Devices = []string{"/etc/passwd"} },
		"GPUs the component lacks": func(_ *DockerJobs, c *Component) { c.GPUs = false },
		"every capability":         func(j *DockerJobs, _ *Component) { j.CapAdd = []string{"ALL"} },
		"a seccomp word":           func(j *DockerJobs, _ *Component) { j.Seccomp = "unconfined" },
		"AppArmor of nothing":      func(_ *DockerJobs, c *Component) { c.AppArmor = "" },
		"environment not NVIDIA":   func(j *DockerJobs, _ *Component) { j.Env = []string{"LD_PRELOAD=/x.so"} },
		"a negative user":          func(j *DockerJobs, _ *Component) { j.MinUID = -1 },
	} {
		r := jobsSample()
		change(r.Components[1].DockerJobs, &r.Components[1])
		if err := r.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Another component's mounts count too: none may change what is above
	// a path that jobs bind.
	for _, c := range []struct {
		mount Mount
		ok    bool
	}{
		{Mount{Type: "bind", Source: "/run/ep", Target: "/run/ep"}, false},
		{Mount{Type: "bind", Source: "/run", Target: "/run"}, false},
		{Mount{Type: "bind", Source: "/run/ep", Target: "/run/ep", ReadOnly: true}, true},
		{Mount{Type: "bind", Source: "/run/ep/cache", Target: "/cache"}, true},
		{Mount{Type: "bind", Source: "/run/epx", Target: "/run/epx"}, true},
	} {
		r := jobsSample()
		r.Components[0].Mounts = append(r.Components[0].Mounts, c.mount)
		if err := r.Validate(); (err == nil) != c.ok {
			t.Errorf("%s of %s: %v", c.mount.Source, r.Components[0].Name, err)
		}
	}
}
