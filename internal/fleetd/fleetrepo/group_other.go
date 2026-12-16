//go:build windows

package fleetrepo

import "os/exec"

func setGroup(*exec.Cmd) {}
