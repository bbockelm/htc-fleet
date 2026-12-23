package agent

import (
	"context"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/htcondor/htc-fleet/api"
)

// describePlatform adds what a Mac says about itself.
func describePlatform(m *api.Machine) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output(); err == nil {
		m.Serial = ioregSerial(string(out))
	}
	if model, err := unix.Sysctl("hw.model"); err == nil {
		m.Product = model
	}
	if bytes, err := unix.SysctlUint64("hw.memsize"); err == nil {
		m.MemoryMB = int(bytes >> 20) //nolint:gosec // a memory size
	}
	if out, err := exec.CommandContext(ctx, "/usr/bin/sw_vers", "-productVersion").Output(); err == nil {
		m.OS = "macOS " + strings.TrimSpace(string(out))
	}
	if chip, err := unix.Sysctl("machdep.cpu.brand_string"); err == nil {
		m.GPU, m.GPUs = chip, 1
	}
}
