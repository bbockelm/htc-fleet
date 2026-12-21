package main

import (
	"context"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// poolName is the name that the pool knows this Mac by, made as a Linux
// execution point makes its own: of the Mac's name, the characters that a
// host name may have up to the first dot, and -scavenge.
func poolName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-' {
			return r
		}
		return -1
	}, name)
	name, _, _ = strings.Cut(name, ".")
	if name == "" {
		name = "mac"
	}
	return name + "-scavenge"
}

// macName is the Mac's host name if somebody set one, and else its local
// host name, as Sharing in System Settings shows it.
func macName() string {
	for _, key := range []string{"HostName", "LocalHostName"} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		out, err := exec.CommandContext(ctx, "/usr/sbin/scutil", "--get", key).Output() //nolint:gosec // one of two names
		cancel()
		if name := strings.TrimSpace(string(out)); err == nil && name != "" {
			return name
		}
	}
	return ""
}

// privateNetwork names the network of HTCondor's daemons and tools on this
// Mac until it restarts, so that they reach each other directly and not
// through the pool's connection broker.
func privateNetwork() string {
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil || boot == "" {
		return ""
	}
	return "htc-mac-" + boot
}
