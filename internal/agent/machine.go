package agent

import (
	"bufio"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/version"
)

// describeMachine says what this machine is. What cannot be found is left out.
func describeMachine() api.Machine {
	m := api.Machine{Arch: runtime.GOARCH, CPUs: runtime.NumCPU(), Zygote: version.Version}
	m.Hostname, _ = os.Hostname()
	vendor, product := firstLine("/sys/class/dmi/id/sys_vendor"), firstLine("/sys/class/dmi/id/product_name")
	if product != "" && !strings.HasPrefix(product, vendor) {
		product = vendor + " " + product
	}
	m.Product = strings.TrimSpace(strings.ReplaceAll(product, "_", " "))
	m.OS = runtime.GOOS
	if name := field("/etc/os-release", "PRETTY_NAME="); name != "" {
		m.OS = strings.Trim(name, `"'`)
	}
	if kb, _, ok := strings.Cut(field("/proc/meminfo", "MemTotal:"), " "); ok {
		n, _ := strconv.Atoi(kb)
		m.MemoryMB = n / 1024
	}
	gpus, _ := filepath.Glob("/proc/driver/nvidia/gpus/*/information")
	for _, g := range gpus {
		if model := field(g, "Model:"); model != "" {
			if m.GPU == "" {
				m.GPU = model
			}
			m.GPUs++
		}
	}
	m.Platform = runtime.GOOS + "/" + runtime.GOARCH
	describePlatform(&m)
	return m
}

// ioregSerial finds the serial number in what ioreg says about
// IOPlatformExpertDevice.
func ioregSerial(out string) string {
	for line := range strings.Lines(out) {
		if _, value, ok := strings.Cut(line, `"IOPlatformSerialNumber" = `); ok {
			return strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	return ""
}

func firstLine(path string) string { return field(path, "") }

// field returns the rest of the first line that begins with prefix.
func field(path, prefix string) string {
	f, err := os.Open(path) //nolint:gosec // fixed paths
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	for s := bufio.NewScanner(f); s.Scan(); {
		if rest, ok := strings.CutPrefix(s.Text(), prefix); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}
