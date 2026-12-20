package isolatechild

import "syscall"

// sysProcAttr kills the process when the thread that started it ends.
func sysProcAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL} }
