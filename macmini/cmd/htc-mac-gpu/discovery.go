package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// device is what Metal and the IORegistry say about one GPU.
type device struct {
	Name         string
	RegistryID   uint64
	WorkingSetMB int64  // what Metal recommends that one process uses at most
	Unified      bool   // the GPU and the CPU share memory
	Family       int    // the highest MTLGPUFamilyAppleN
	Metal        int    // the highest MTLGPUFamilyMetalN
	Cores        int    // gpu-core-count; 0 if unknown
	Driver       string // the version of the GPU's kernel driver
}

// options are condor_gpu_discovery's, as HTCondor and admins pass them.
type options struct {
	Basic   bool // -properties
	Extra   bool // -extra
	Nested  bool // -nested, the default; -not-nested
	Cron    bool
	Hetero  bool
	Config  bool
	ByIndex bool // -by-index; -uuid and -short-uuid switch it off
	Repeat  int
	Divide  bool
	Packed  bool
	Tag     string
	Prefix  string
	Devices []string // -device, CUDA_VISIBLE_DEVICES and GPU_DEVICE_ORDINAL

	MaxMemoryMB int64 // htc-mac-gpu's own: GlobalMemoryMb is at most this
	Monitor     bool  // htc-mac-gpu's own: report utilization for ever
	Help        bool
}

// idPrefix makes the IDs of Apple's GPUs, which have no UUID.
const idPrefix = "GPU-apple"

// errUsage is returned for arguments that condor_gpu_discovery would refuse.
var errUsage = errors.New("usage")

// parseOptions reads the arguments the way condor_gpu_discovery does: one
// or two dashes, and a name that may be shortened to a given length.
func parseOptions(args []string, getenv func(string) string) (*options, error) {
	o := &options{Nested: true, Tag: "GPUs", Prefix: "METAL"}
	for _, name := range []string{"CUDA_VISIBLE_DEVICES", "GPU_DEVICE_ORDINAL"} {
		o.Devices = append(o.Devices, splitList(getenv(name))...)
	}
	// next is the value after option i. Most options take one only if
	// it does not start with a dash.
	next := func(i int) (string, bool) {
		if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			return args[i+1], true
		}
		return "", false
	}
	after := func(i int) (string, bool) {
		if i+1 < len(args) {
			return args[i+1], true
		}
		return "", false
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case isArg(a, "help", 1):
			o.Help = true
			return o, nil
		case o.flag(a):
		case isArg(a, "repeat", -1), isArg(a, "divide", -1):
			if v, ok := next(i); ok {
				n, err := strconv.Atoi(v)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", a, err)
				}
				o.Repeat = n
				i++
			} else if o.Repeat == 0 {
				o.Repeat = 2
			}
			o.Divide = isArg(a, "divide", -1)
		case isArg(a, "tag", 3):
			if v, ok := after(i); ok {
				o.Tag = v
				i++
			}
		case isArg(a, "prefix", 3):
			if v, ok := after(i); ok {
				if len(v) > 80 {
					return nil, errors.New("-prefix should be less than 80 characters")
				}
				o.Prefix = v
				i++
			}
		case isArg(a, "device", 3):
			v, ok := next(i)
			if !ok {
				return nil, fmt.Errorf("%w: -device requires an argument", errUsage)
			}
			o.Devices = append(o.Devices, splitList(v)...)
			i++
		case isArg(a, "max-memory", -1):
			v, ok := next(i)
			n, err := strconv.ParseInt(v, 10, 64)
			if !ok || err != nil || n < 0 {
				return nil, fmt.Errorf("%w: -max-memory requires a number of MB", errUsage)
			}
			o.MaxMemoryMB = n
			i++
		default:
			return nil, fmt.Errorf("%w: option %s is not valid", errUsage, a)
		}
	}
	return o, nil
}

// flag sets the option a if it takes no value, and reports whether it is one.
func (o *options) flag(a string) bool {
	switch {
	case isArg(a, "properties", 1), isArg(a, "dynamic", 3):
		o.Basic = true
	case isArg(a, "extra", 3):
		o.Basic, o.Extra = true, true
	case isArg(a, "nested", 2):
		o.Nested = true
	case isArg(a, "not-nested", 6), isArg(a, "no-nested", 5):
		o.Nested = false
	case isArg(a, "cron", 4):
		o.Cron = true
	case isArg(a, "mixed", 3), isArg(a, "hetero", 3):
		o.Hetero = true
	case isArg(a, "packed", -1):
		o.Packed = true
	case isArg(a, "config", -1):
		o.Config = true
	case isArg(a, "by-index", 4):
		o.ByIndex = true
	case isArg(a, "uuid", 2), isArg(a, "short-uuid", -1):
		o.ByIndex = false
	case isArg(a, "monitor", -1):
		o.Monitor = true
	// Detection methods and diagnostics for other vendors' GPUs.
	case isArg(a, "cuda", -1), isArg(a, "opencl", -1), isArg(a, "hip", -1),
		isArg(a, "nvcuda", -1), isArg(a, "cudart", 6), isArg(a, "verbose", 4),
		isArg(a, "diagnostic", 4), isArg(a, "dirty-environment", 4):
	default:
		return false
	}
	return true
}

// isArg is condor_gpu_discovery's is_dash_arg_prefix: arg is -name or a
// prefix of it at least least long, or --name exactly. least < 0 means exactly.
func isArg(arg, name string, least int) bool {
	rest, ok := strings.CutPrefix(arg, "-")
	if !ok {
		return false
	}
	if r, ok := strings.CutPrefix(rest, "-"); ok {
		rest, least = r, -1
	}
	if rest == "" || !strings.HasPrefix(name, rest) {
		return false
	}
	if least < 0 {
		return rest == name
	}
	return len(rest) >= least
}

func splitList(s string) []string {
	var out []string
	for item := range strings.SplitSeq(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// wanted is condor_gpu_discovery's device list: an entry of letters and a
// number is an index; any other is the start of an ID.
func wanted(list []string, index int, id string) bool {
	if len(list) == 0 {
		return true
	}
	byIndex, byPrefix := false, false
	for _, item := range list {
		letters := strings.TrimLeftFunc(item, unicode.IsLetter)
		if n, err := strconv.Atoi(letters); err == nil && letters != "" && letters[0] != '-' && letters[0] != '+' {
			byIndex = true
			if n == index {
				return true
			}
			continue
		}
		byPrefix = true
		if strings.HasPrefix(id, item) {
			return true
		}
	}
	return !byIndex && !byPrefix
}

// props is one device's properties as ClassAd text, by name.
type props map[string]string

func (d *device) properties(o *options) props {
	p := props{}
	quote := func(s string) string { return `"` + sanitize(s) + `"` }
	if d.Name != "" {
		p["DeviceName"] = quote(d.Name)
	}
	if mem := d.WorkingSetMB; mem > 0 {
		if o.MaxMemoryMB > 0 {
			mem = min(mem, o.MaxMemoryMB)
		}
		p["GlobalMemoryMb"] = strconv.FormatInt(mem, 10)
	}
	// A GPU that shares the CPU's memory is part of the chip.
	p["UnifiedMemory"] = strconv.FormatBool(d.Unified)
	p["Integrated"] = strconv.FormatBool(d.Unified)
	if d.Family > 0 {
		p["MetalFamily"] = strconv.Itoa(d.Family)
	}
	if d.Metal > 0 {
		p["MetalVersion"] = strconv.Itoa(d.Metal)
	}
	if d.Driver != "" {
		p["AppleDriverVersion"] = quote(d.Driver)
	}
	if o.Extra && d.Cores > 0 {
		p["ComputeUnits"] = strconv.Itoa(d.Cores)
	}
	return p
}

// sanitize keeps what a ClassAd string literal holds without escapes.
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' || r == '"' || r == '\\' {
			return -1
		}
		return r
	}, s)
}

// gpuID is the ID of the device with this index.
func gpuID(o *options, index int) string {
	if o.ByIndex {
		return o.Prefix + strconv.Itoa(index)
	}
	return idPrefix + strconv.Itoa(index)
}

// discover writes what condor_gpu_discovery would for these devices.
func discover(w io.Writer, o *options, devices []device) error {
	var ids []string
	byID := map[string]props{}
	for i := range devices {
		id := gpuID(o, i)
		if !wanted(o.Devices, i, id) {
			continue
		}
		ids = append(ids, id)
		if o.Basic {
			byID[id] = devices[i].properties(o)
		}
	}
	return format(w, o, len(devices), ids, byID)
}

// format writes the IDs of the detected devices and their properties, in
// condor_gpu_discovery's order and spelling. found is how many devices there
// are before the -device list.
func format(w io.Writer, o *options, found int, ids []string, byID map[string]props) error {
	pw := &printer{w: w}
	if found == 0 {
		if !o.Cron {
			pw.printf("Detected%s=0\n", o.Tag)
		}
		if o.Config {
			pw.printf("NUM_DETECTED_%s=0\n", o.Tag)
		}
		return pw.err
	}

	common := commonProps(o, ids, byID)
	detected := ids
	if o.Repeat > 0 {
		detected = repeat(o, ids)
		if o.Divide {
			divideMemory(byID, o.Repeat)
		}
	}

	if !o.Cron {
		if o.Config {
			pw.printf("Detected%s=%s\n", o.Tag, strings.Join(detected, ", "))
		} else {
			pw.printf("Detected%s=\"%s\"\n", o.Tag, strings.Join(detected, ", "))
		}
	}
	if o.Config {
		pw.printf("NUM_DETECTED_%s=%d\n", o.Tag, len(ids))
	}
	if o.Basic {
		writeProps(pw, o, ids, byID, common)
	}
	return pw.err
}

// commonProps are the properties that every device has, with the same value.
// With -divide, GlobalMemoryMb is never one.
func commonProps(o *options, ids []string, byID map[string]props) props {
	common := props{}
	if !o.Basic || o.Hetero || len(ids) == 0 {
		return common
	}
	for k, v := range byID[ids[0]] {
		same := !o.Divide || k != "GlobalMemoryMb"
		for _, id := range ids[1:] {
			if w, ok := byID[id][k]; !ok || w != v {
				same = false
			}
		}
		if same {
			common[k] = v
		}
	}
	return common
}

// repeat is the list of IDs, o.Repeat times, or each ID o.Repeat times with -packed.
func repeat(o *options, ids []string) []string {
	var out []string
	if o.Packed {
		for _, id := range ids {
			for range o.Repeat {
				out = append(out, id)
			}
		}
		return out
	}
	for range o.Repeat {
		out = append(out, ids...)
	}
	return out
}

// divideMemory shares each device's memory among n slots, and keeps the
// whole in DeviceMemoryMb.
func divideMemory(byID map[string]props, n int) {
	for _, p := range byID {
		if v, ok := p["GlobalMemoryMb"]; ok {
			mem, _ := strconv.Atoi(v)
			p["GlobalMemoryMb"] = strconv.Itoa(mem / n)
			if mem != 0 {
				p["DeviceMemoryMb"] = strconv.Itoa(mem)
			}
		}
	}
}

// writeProps writes the common properties, then each device's others, as
// nested ads or as attributes with a prefix.
func writeProps(pw *printer, o *options, ids []string, byID map[string]props, common props) {
	if len(common) > 0 {
		if o.Nested {
			pw.printf("Common=[ ")
			for _, k := range sortedKeys(common) {
				pw.printf("%s=%s; ", k, common[k])
			}
			pw.printf("]\n")
		} else {
			for _, k := range sortedKeys(common) {
				pw.printf("%s%s=%s\n", o.Prefix, k, common[k])
			}
		}
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	for _, id := range sorted {
		p := byID[id]
		if len(p) == 0 {
			continue
		}
		attr := strings.NewReplacer("-", "_", "/", "_").Replace(id)
		var own []string
		for _, k := range sortedKeys(p) {
			if _, ok := common[k]; !ok {
				own = append(own, k)
			}
		}
		if !o.Nested {
			for _, k := range own {
				pw.printf("%s%s=%s\n", attr, k, p[k])
			}
			continue
		}
		pw.printf("%s=[ id=\"%s\"; ", attr, id)
		for _, k := range own {
			pw.printf("%s=%s; ", k, p[k])
		}
		pw.printf("]\n")
	}
}

func sortedKeys(p props) []string {
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// printer keeps the first error of a run of writes.
type printer struct {
	w   io.Writer
	err error
}

func (p *printer) printf(format string, args ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, args...)
	}
}

const usageText = `Usage: htc-mac-gpu [options]
Finds Apple GPUs through Metal and describes them as condor_gpu_discovery does.
Where options are:
    -properties       Include basic GPU device properties useful for matchmaking
    -extra            Include extra GPU device properties
    -dynamic          Accepted; Apple GPUs have no dynamic properties here
    -nested           Print properties using nested ClassAds. (default)
    -not-nested       Print properties using prefixed attributes. Disables -nested
    -tag <string>     Use <string> instead of GPUs in attribute names
    -prefix <string>  Use <string> as -not-nested property prefix and the
                      -by-index ID prefix, default is METAL
    -by-index         Use <prefix><index> as the GPU id
    -uuid, -short-uuid  Use GPU-apple<index> as the GPU id (default)
    -device <list>    Report only these devices, by index or ID prefix
    -mixed            Do not gather common properties into a Common ad
    -config           Output in HTCondor config syntax
    -repeat [<N>]     Repeat list of detected GPUs N (default 2) times
    -divide [<N>]     As -repeat, but divide GlobalMemoryMb by N
    -packed           When repeating, repeat each GPU, not the whole list
    -cron             Output for use as a STARTD_CRON job
    -max-memory <MB>  Report at most this much GlobalMemoryMb
    -monitor          Report GPU busy time and memory in use every 10 seconds,
                      as condor_gpu_utilization does
    -help             Show this screen and exit
`

// run is the program, apart from where devices and samples come from.
func run(args []string, stdout, stderr io.Writer, gpus func() ([]device, error), monitor func(*options, []device) error) int {
	o, err := parseOptions(args, os.Getenv)
	switch {
	case errors.Is(err, errUsage):
		_, _ = fmt.Fprintln(stderr, strings.TrimPrefix(err.Error(), errUsage.Error()+": "))
		_, _ = fmt.Fprint(stderr, usageText)
		return 1
	case err != nil:
		_, _ = fmt.Fprintln(stderr, "Error:", err)
		return 1
	case o.Help:
		_, _ = fmt.Fprint(stdout, usageText)
		return 0
	}
	devices, err := gpus()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "#", err)
		devices = nil
	}
	if o.Monitor {
		if err := monitor(o, devices); err != nil {
			_, _ = fmt.Fprintln(stderr, "htc-mac-gpu:", err)
			return 1
		}
		return 0
	}
	if err := discover(stdout, o, devices); err != nil {
		_, _ = fmt.Fprintln(stderr, "htc-mac-gpu:", err)
		return 1
	}
	return 0
}
