//go:build !linux

package isolatechild

import "syscall"

func sysProcAttr() *syscall.SysProcAttr { return nil }
