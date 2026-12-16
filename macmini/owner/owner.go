//go:build darwin

// Package owner sees whether somebody is using this Mac.
package owner

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Presence is what can be seen of the people at the machine. A negative number
// means that it could not be found out, and counts as somebody being there.
type Presence struct {
	InputIdle     int  // seconds since the last key, click or movement, at the login window too
	TerminalIdle  int  // seconds since anything was typed in a terminal, SSH included
	LoggedIn      bool // somebody has a session on the screen, behind it or over SSH
	ScreenSharing bool // somebody is connected to the screen from elsewhere
}

// Idle returns for how many seconds nobody has used the machine. Unless
// whileLoggedIn, somebody who is logged in uses it.
func (p Presence) Idle(whileLoggedIn bool) int {
	if p.LoggedIn && !whileLoggedIn || p.ScreenSharing || p.InputIdle < 0 || p.TerminalIdle < 0 {
		return 0
	}
	return min(p.InputIdle, p.TerminalIdle)
}

var userRE = regexp.MustCompile(`(?m)^\s*kCGSSessionUserNameKey : (\S+)`)

// loggedIn reads scutil's account of State:/Users/ConsoleUser, which lists the
// sessions that fast user switching has put aside as well.
func loggedIn(text string) bool {
	for _, m := range userRE.FindAllStringSubmatch(text, -1) {
		if m[1] != "loginwindow" && m[1] != "root" {
			return true
		}
	}
	return false
}

// Simulate reads a presence for tests: the seconds since the last input, and
// "login" if somebody is logged in. Anything else is somebody being there.
func Simulate(text string) Presence {
	f := strings.Fields(text)
	if len(f) == 0 {
		return Presence{InputIdle: -1}
	}
	n, err := strconv.Atoi(f[0])
	if err != nil {
		n = -1
	}
	return Presence{InputIdle: n, TerminalIdle: n, LoggedIn: len(f) > 1}
}

// shared reads netstat's list of TCP connections.
func shared(text string) bool {
	for line := range strings.Lines(text) {
		f := strings.Fields(line)
		if len(f) >= 6 && strings.HasPrefix(f[0], "tcp") && f[5] == "ESTABLISHED" && strings.HasSuffix(f[3], ".5900") {
			return true
		}
	}
	return false
}

// terminalIdle returns the seconds since the last input to any of the
// terminals, or longest if there is none.
func terminalIdle(pattern string, now time.Time, longest int) int {
	idle := longest
	names, _ := filepath.Glob(pattern)
	for _, name := range names {
		info, err := os.Stat(name)
		if err != nil {
			continue // it has just been closed
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			idle = min(idle, max(0, int(now.Sub(accessed(st)).Seconds())))
		}
	}
	return idle
}
