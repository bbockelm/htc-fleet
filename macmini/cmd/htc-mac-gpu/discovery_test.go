package main

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

func noEnv(string) string { return "" }

func TestOptions(t *testing.T) {
	base := options{Nested: true, Tag: "GPUs", Prefix: "METAL"}
	with := func(f func(*options)) options { o := base; f(&o); return o }
	for _, c := range []struct {
		args string
		want options
	}{
		{"", base},
		{"-properties", with(func(o *options) { o.Basic = true })},
		{"-p", with(func(o *options) { o.Basic = true })},
		{"--properties", with(func(o *options) { o.Basic = true })},
		{"-extra", with(func(o *options) { o.Basic, o.Extra = true, true })},
		{"-ext", with(func(o *options) { o.Basic, o.Extra = true, true })},
		{"-dynamic", with(func(o *options) { o.Basic = true })},
		{"-not-nested", with(func(o *options) { o.Nested = false })},
		{"-no-nested -nested", base},
		{"-cron -mixed -config -packed", with(func(o *options) { o.Cron, o.Hetero, o.Config, o.Packed = true, true, true, true })},
		{"-hetero", with(func(o *options) { o.Hetero = true })},
		{"-repeat", with(func(o *options) { o.Repeat = 2 })},
		{"-repeat 4", with(func(o *options) { o.Repeat = 4 })},
		{"-divide", with(func(o *options) { o.Repeat, o.Divide = 2, true })},
		{"-repeat 3 -divide", with(func(o *options) { o.Repeat, o.Divide = 3, true })},
		{"-divide 3 -repeat", with(func(o *options) { o.Repeat = 3 })},
		{"-tag Foo", with(func(o *options) { o.Tag = "Foo" })},
		{"-tag -x", with(func(o *options) { o.Tag = "-x" })},
		{"-prefix CUDA -by-index", with(func(o *options) { o.Prefix, o.ByIndex = "CUDA", true })},
		{"-by-index -uuid", base},
		{"-by-index -short-uuid", base},
		{"-device 0,GPU-apple1 -dev 2", with(func(o *options) { o.Devices = []string{"0", "GPU-apple1", "2"} })},
		{"-max-memory 100", with(func(o *options) { o.MaxMemoryMB = 100 })},
		{"-monitor", with(func(o *options) { o.Monitor = true })},
		{"-cuda -opencl -hip -nvcuda -cudart -verbose -diag -dirty", base},
		{"-help -bogus", with(func(o *options) { o.Help = true })},
	} {
		got, err := parseOptions(strings.Fields(c.args), noEnv)
		if err != nil {
			t.Errorf("%q: %v", c.args, err)
		} else if !reflect.DeepEqual(*got, c.want) {
			t.Errorf("%q:\n got %+v\nwant %+v", c.args, *got, c.want)
		}
	}
}

func TestBadOptions(t *testing.T) {
	for args, usage := range map[string]bool{
		"-ex":                                true, // -extra needs three letters
		"--prop":                             true, // -- wants the whole name
		"-simulate":                          true,
		"monitor":                            true,
		"-device":                            true,
		"-device -x":                         true,
		"-max-memory":                        true,
		"-max-memory lots":                   true,
		"-max-memory -1":                     true,
		"-repeat x":                          false,
		"-prefix " + strings.Repeat("P", 81): false,
	} {
		_, err := parseOptions(strings.Fields(args), noEnv)
		if err == nil || errors.Is(err, errUsage) != usage {
			t.Errorf("%q: %v", args, err)
		}
	}
}

func TestDevicesFromEnvironment(t *testing.T) {
	env := map[string]string{"CUDA_VISIBLE_DEVICES": "1, GPU-apple2", "GPU_DEVICE_ORDINAL": "3"}
	o, err := parseOptions([]string{"-device", "4"}, func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"1", "GPU-apple2", "3", "4"}; !reflect.DeepEqual(o.Devices, want) {
		t.Errorf("devices %q, want %q", o.Devices, want)
	}
}

func TestWanted(t *testing.T) {
	for _, c := range []struct {
		list  string
		index int
		id    string
		want  bool
	}{
		{"", 3, "GPU-apple3", true},
		{"1", 1, "GPU-apple1", true},
		{"1", 0, "GPU-apple0", false},
		{"CUDA1", 1, "GPU-apple1", true},
		{"GPU-apple1", 1, "GPU-apple1", true},
		{"GPU-apple1", 0, "GPU-apple0", false},
		{"GPU-apple", 0, "GPU-apple0", true},
		{"0,GPU-apple2", 2, "GPU-apple2", true},
		{"0,GPU-apple2", 1, "GPU-apple1", false},
		{"-1", 1, "GPU-apple1", false},
	} {
		if got := wanted(splitList(c.list), c.index, c.id); got != c.want {
			t.Errorf("%q, %d %s: %v", c.list, c.index, c.id, got)
		}
	}
}

// Two of condor_gpu_discovery's simulated devices, with what it reports.
func simulated(kind, index int, extra bool) props {
	p := props{
		"Capability": "1.2", "DeviceName": `"GeForce GT 330"`, "ECCEnabled": "false", "GlobalMemoryMb": "1024",
		"DevicePciBusId": []string{`"0000:40:00.0"`, `"0000:41:00.0"`, `"0000:42:00.0"`}[index],
		"DeviceUuid":     []string{`"a0223334-4445-5667-899a-abbccddeeff0"`, `"b1223334-4445-5667-899a-abbccddeeff0"`, `"c2223334-4445-5667-899a-abbccddeeff0"`}[index],
	}
	if kind == 1 {
		p["Capability"], p["DeviceName"], p["GlobalMemoryMb"] = "2.0", `"GeForce GTX 480"`, "1536"
		if extra {
			p["ClockMhz"], p["ComputeUnits"], p["CoresPerCU"] = "1400.00", "15", "32"
		}
	}
	return p
}

// The output of HTCondor's own condor_gpu_discovery with -simulate, for the
// same properties.
func TestSameAsCondorGPUDiscovery(t *testing.T) {
	uuids := []string{"GPU-a0223334", "GPU-b1223334", "GPU-c2223334"}
	cuda := []string{"CUDA0", "CUDA1", "CUDA2"}
	for _, c := range []struct {
		args  string // condor_gpu_discovery's, without -simulate
		ids   []string
		kinds []int
		want  string
	}{
		{"-properties", uuids[:2], []int{0, 0}, `DetectedGPUs="GPU-a0223334, GPU-b1223334"
Common=[ Capability=1.2; DeviceName="GeForce GT 330"; ECCEnabled=false; GlobalMemoryMb=1024; ]
GPU_a0223334=[ id="GPU-a0223334"; DevicePciBusId="0000:40:00.0"; DeviceUuid="a0223334-4445-5667-899a-abbccddeeff0"; ]
GPU_b1223334=[ id="GPU-b1223334"; DevicePciBusId="0000:41:00.0"; DeviceUuid="b1223334-4445-5667-899a-abbccddeeff0"; ]
`},
		{"-properties -extra -by-index", cuda[:2], []int{1, 1}, `DetectedGPUs="CUDA0, CUDA1"
Common=[ Capability=2.0; ClockMhz=1400.00; ComputeUnits=15; CoresPerCU=32; DeviceName="GeForce GTX 480"; ECCEnabled=false; GlobalMemoryMb=1536; ]
CUDA0=[ id="CUDA0"; DevicePciBusId="0000:40:00.0"; DeviceUuid="a0223334-4445-5667-899a-abbccddeeff0"; ]
CUDA1=[ id="CUDA1"; DevicePciBusId="0000:41:00.0"; DeviceUuid="b1223334-4445-5667-899a-abbccddeeff0"; ]
`},
		{"-not-nested -properties -by-index -prefix CUDA", cuda[:2], []int{0, 1}, `DetectedGPUs="CUDA0, CUDA1"
CUDAECCEnabled=false
CUDA0Capability=1.2
CUDA0DeviceName="GeForce GT 330"
CUDA0DevicePciBusId="0000:40:00.0"
CUDA0DeviceUuid="a0223334-4445-5667-899a-abbccddeeff0"
CUDA0GlobalMemoryMb=1024
CUDA1Capability=2.0
CUDA1DeviceName="GeForce GTX 480"
CUDA1DevicePciBusId="0000:41:00.0"
CUDA1DeviceUuid="b1223334-4445-5667-899a-abbccddeeff0"
CUDA1GlobalMemoryMb=1536
`},
		{"-config -properties -divide 2", uuids[:1], []int{0}, `DetectedGPUs=GPU-a0223334, GPU-a0223334
NUM_DETECTED_GPUs=1
Common=[ Capability=1.2; DeviceName="GeForce GT 330"; DevicePciBusId="0000:40:00.0"; DeviceUuid="a0223334-4445-5667-899a-abbccddeeff0"; ECCEnabled=false; ]
GPU_a0223334=[ id="GPU-a0223334"; DeviceMemoryMb=1024; GlobalMemoryMb=512; ]
`},
		{"-properties -repeat 3 -packed -by-index", cuda[:2], []int{0, 0}, `DetectedGPUs="CUDA0, CUDA0, CUDA0, CUDA1, CUDA1, CUDA1"
Common=[ Capability=1.2; DeviceName="GeForce GT 330"; ECCEnabled=false; GlobalMemoryMb=1024; ]
CUDA0=[ id="CUDA0"; DevicePciBusId="0000:40:00.0"; DeviceUuid="a0223334-4445-5667-899a-abbccddeeff0"; ]
CUDA1=[ id="CUDA1"; DevicePciBusId="0000:41:00.0"; DeviceUuid="b1223334-4445-5667-899a-abbccddeeff0"; ]
`},
		{"-tag Foo -properties -repeat -by-index", cuda[:2], []int{0, 0}, `DetectedFoo="CUDA0, CUDA1, CUDA0, CUDA1"
Common=[ Capability=1.2; DeviceName="GeForce GT 330"; ECCEnabled=false; GlobalMemoryMb=1024; ]
CUDA0=[ id="CUDA0"; DevicePciBusId="0000:40:00.0"; DeviceUuid="a0223334-4445-5667-899a-abbccddeeff0"; ]
CUDA1=[ id="CUDA1"; DevicePciBusId="0000:41:00.0"; DeviceUuid="b1223334-4445-5667-899a-abbccddeeff0"; ]
`},
		{"-properties -mixed -by-index", cuda[:2], []int{0, 0}, `DetectedGPUs="CUDA0, CUDA1"
CUDA0=[ id="CUDA0"; Capability=1.2; DeviceName="GeForce GT 330"; DevicePciBusId="0000:40:00.0"; DeviceUuid="a0223334-4445-5667-899a-abbccddeeff0"; ECCEnabled=false; GlobalMemoryMb=1024; ]
CUDA1=[ id="CUDA1"; Capability=1.2; DeviceName="GeForce GT 330"; DevicePciBusId="0000:41:00.0"; DeviceUuid="b1223334-4445-5667-899a-abbccddeeff0"; ECCEnabled=false; GlobalMemoryMb=1024; ]
`},
		{"-cron -properties", uuids[:1], []int{0}, `Common=[ Capability=1.2; DeviceName="GeForce GT 330"; DevicePciBusId="0000:40:00.0"; DeviceUuid="a0223334-4445-5667-899a-abbccddeeff0"; ECCEnabled=false; GlobalMemoryMb=1024; ]
GPU_a0223334=[ id="GPU-a0223334"; ]
`},
		{"-properties -device 1 -by-index", cuda[1:2], []int{0}, `DetectedGPUs="CUDA1"
Common=[ Capability=1.2; DeviceName="GeForce GT 330"; DevicePciBusId="0000:41:00.0"; DeviceUuid="b1223334-4445-5667-899a-abbccddeeff0"; ECCEnabled=false; GlobalMemoryMb=1024; ]
CUDA1=[ id="CUDA1"; ]
`},
		{"-config -properties", nil, nil, "DetectedGPUs=0\nNUM_DETECTED_GPUs=0\n"},
		{"-cron", nil, nil, ""},
	} {
		o, err := parseOptions(strings.Fields(c.args), noEnv)
		if err != nil {
			t.Fatalf("%s: %v", c.args, err)
		}
		byID := map[string]props{}
		for i, id := range c.ids {
			index := i
			if strings.Contains(c.args, "-device 1") {
				index = 1
			}
			byID[id] = simulated(c.kinds[i], index, o.Extra)
		}
		var out bytes.Buffer
		if err := format(&out, o, len(c.ids), c.ids, byID); err != nil {
			t.Fatal(err)
		}
		if out.String() != c.want {
			t.Errorf("%s:\n got:\n%s\nwant:\n%s", c.args, out.String(), c.want)
		}
	}
}

var m2Pro = device{Name: "Apple M2 Pro", RegistryID: 0x1000004d4, WorkingSetMB: 25559, Unified: true,
	Family: 8, Metal: 4, Cores: 19, Driver: "363.5.5"}

func TestAppleGPU(t *testing.T) {
	other := device{Name: `Apple "M9" Ultra`, WorkingSetMB: 100000, Unified: true, Family: 11, Metal: 4}
	for _, c := range []struct {
		args    string
		devices []device
		want    string
	}{
		{"", []device{m2Pro}, `DetectedGPUs="GPU-apple0"
`},
		{"-properties -extra -max-memory 20000", []device{m2Pro}, `DetectedGPUs="GPU-apple0"
Common=[ AppleDriverVersion="363.5.5"; ComputeUnits=19; DeviceName="Apple M2 Pro"; GlobalMemoryMb=20000; Integrated=true; MetalFamily=8; MetalVersion=4; UnifiedMemory=true; ]
GPU_apple0=[ id="GPU-apple0"; ]
`},
		{"-properties -max-memory 30000", []device{m2Pro}, `DetectedGPUs="GPU-apple0"
Common=[ AppleDriverVersion="363.5.5"; DeviceName="Apple M2 Pro"; GlobalMemoryMb=25559; Integrated=true; MetalFamily=8; MetalVersion=4; UnifiedMemory=true; ]
GPU_apple0=[ id="GPU-apple0"; ]
`},
		{"-extra", []device{m2Pro, other}, `DetectedGPUs="GPU-apple0, GPU-apple1"
Common=[ Integrated=true; MetalVersion=4; UnifiedMemory=true; ]
GPU_apple0=[ id="GPU-apple0"; AppleDriverVersion="363.5.5"; ComputeUnits=19; DeviceName="Apple M2 Pro"; GlobalMemoryMb=25559; MetalFamily=8; ]
GPU_apple1=[ id="GPU-apple1"; DeviceName="Apple M9 Ultra"; GlobalMemoryMb=100000; MetalFamily=11; ]
`},
		{"-properties -device GPU-apple1 -by-index", []device{m2Pro, other}, `DetectedGPUs=""
`},
		{"-properties -device 1 -by-index", []device{m2Pro, other}, `DetectedGPUs="METAL1"
Common=[ DeviceName="Apple M9 Ultra"; GlobalMemoryMb=100000; Integrated=true; MetalFamily=11; MetalVersion=4; UnifiedMemory=true; ]
METAL1=[ id="METAL1"; ]
`},
		{"-properties", []device{{Name: "x"}}, `DetectedGPUs="GPU-apple0"
Common=[ DeviceName="x"; Integrated=false; UnifiedMemory=false; ]
GPU_apple0=[ id="GPU-apple0"; ]
`},
		{"-properties", nil, "DetectedGPUs=0\n"},
	} {
		o, err := parseOptions(strings.Fields(c.args), noEnv)
		if err != nil {
			t.Fatalf("%s: %v", c.args, err)
		}
		var out bytes.Buffer
		if err := discover(&out, o, c.devices); err != nil {
			t.Fatal(err)
		}
		if out.String() != c.want {
			t.Errorf("%s:\n got:\n%s\nwant:\n%s", c.args, out.String(), c.want)
		}
	}
}

// What the startd reads: one ClassAd, with the nested ads that it takes the
// properties from.
func TestOutputIsAClassAd(t *testing.T) {
	o, err := parseOptions([]string{"-properties", "-extra"}, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := discover(&out, o, []device{m2Pro}); err != nil {
		t.Fatal(err)
	}
	ad, err := classad.ParseOld(out.String())
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if s, _ := ad.EvaluateAttrString("DetectedGPUs"); s != "GPU-apple0" {
		t.Errorf("DetectedGPUs %q", s)
	}
	for expr, want := range map[string]string{
		"Common.DeviceName":     `"Apple M2 Pro"`,
		"Common.GlobalMemoryMb": "25559",
		"Common.MetalFamily":    "8",
		"Common.UnifiedMemory":  "true",
		"Common.ComputeUnits":   "19",
		"GPU_apple0.id":         `"GPU-apple0"`,
	} {
		if got := eval(t, ad, expr); got != want {
			t.Errorf("%s = %s, want %s", expr, got, want)
		}
	}
}

// eval is the value of expr in ad, as ClassAd text.
func eval(t *testing.T, ad *classad.ClassAd, expr string) string {
	t.Helper()
	e, err := classad.ParseExpr(expr)
	if err != nil {
		t.Fatal(err)
	}
	return e.Eval(ad).String()
}

func TestRun(t *testing.T) {
	found := func() ([]device, error) { return []device{m2Pro}, nil }
	none := func() ([]device, error) { return nil, errors.New("no GPU in Metal's list") }
	var watched []device
	mon := func(_ *options, d []device) error { watched = d; return nil }
	for _, c := range []struct {
		args           string
		gpus           func() ([]device, error)
		rc             int
		stdout, stderr string
	}{
		{"-help", found, 0, "Usage: htc-mac-gpu", ""},
		{"-bogus", found, 1, "", "option -bogus is not valid\nUsage:"},
		{"-repeat x", found, 1, "", "Error: -repeat"},
		{"-properties", none, 0, "DetectedGPUs=0\n", "# no GPU in Metal's list\n"},
		{"", found, 0, "DetectedGPUs=\"GPU-apple0\"\n", ""},
		{"-monitor", found, 0, "", ""},
	} {
		var stdout, stderr bytes.Buffer
		rc := run(strings.Fields(c.args), &stdout, &stderr, c.gpus, mon)
		if rc != c.rc || !strings.HasPrefix(stdout.String(), c.stdout) || !strings.HasPrefix(stderr.String(), c.stderr) ||
			c.stdout == "" && stdout.Len() > 0 || c.stderr == "" && stderr.Len() > 0 {
			t.Errorf("%q: %d\n%s\n%s", c.args, rc, stdout.String(), stderr.String())
		}
	}
	if len(watched) != 1 || watched[0].RegistryID != m2Pro.RegistryID {
		t.Errorf("the monitor watched %v", watched)
	}
}

// condor_gpu_discovery lists the devices' ads by ID as text, so GPU-apple10
// comes before GPU-apple2.
func TestDevicesInIDOrder(t *testing.T) {
	var devices []device
	for i := range 11 {
		devices = append(devices, device{Name: strings.Repeat("x", i+1)})
	}
	o, err := parseOptions([]string{"-properties"}, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := discover(&out, o, devices); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range strings.Split(out.String(), "\n") {
		if name, _, ok := strings.Cut(line, "=[ id="); ok && name != "Common" {
			got = append(got, name)
		}
	}
	want := []string{"GPU_apple0", "GPU_apple1", "GPU_apple10", "GPU_apple2", "GPU_apple3", "GPU_apple4",
		"GPU_apple5", "GPU_apple6", "GPU_apple7", "GPU_apple8", "GPU_apple9"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q\n%s", got, out.String())
	}
	if first := strings.SplitN(out.String(), "\n", 2)[0]; !strings.HasPrefix(first, `DetectedGPUs="GPU-apple0, GPU-apple1, GPU-apple2,`) {
		t.Errorf("detected in index order: %s", first)
	}
}
