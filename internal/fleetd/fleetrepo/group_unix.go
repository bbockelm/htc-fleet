//go:build !windows

package fleetrepo

import (
	"os/exec"
	"syscall"
)

// setGroup makes a cancelled git take its helpers (ssh, index-pack) with it.
func setGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
