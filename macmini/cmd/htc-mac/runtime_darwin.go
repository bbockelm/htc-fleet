package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// dyldCheck is the argument with which the wrapper's program reports whether
// DYLD_ variables reached it.
const dyldCheck = "dyld-check"

// reportDyld prints "pruned" and exits 0 if the process has no DYLD_ variable,
// as dyld leaves it for a program with the hardened runtime.
func reportDyld() {
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "DYLD_") {
			fmt.Println("seen", e)
			os.Exit(1)
		}
	}
	fmt.Println("pruned")
	os.Exit(0)
}

// checkWrapper makes sure that a job's DYLD_ variables cannot load code into
// the wrapper before it enters the sandbox. It runs program with a library to
// insert that does not exist: dyld stops a program that it lets the variable
// reach, and removes the variable for one that it keeps it from.
func checkWrapper(program string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, dyldCheck) //nolint:gosec // the guard's own program
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "DYLD_INSERT_LIBRARIES=/nonexistent/htc-mac-check.dylib",
		"DYLD_LIBRARY_PATH=/nonexistent"}
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "pruned" {
		sip := csrStatus()
		if ciSIPOff && sipDisabled(sip) {
			return nil
		}
		return refused(program, sip, fmt.Sprintf("%v: %s", err, strings.TrimSpace(string(out))))
	}
	return nil
}

// csrStatus is what csrutil says of System Integrity Protection, or nothing.
func csrStatus() string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "/usr/bin/csrutil", "status").Output()
	return strings.TrimSpace(string(out))
}

// sipDisabled says whether csrutil's status says that System Integrity
// Protection is off.
func sipDisabled(status string) bool {
	return strings.Contains(status, "status: disabled")
}

// refused says, on one line and first, why the wrapper cannot keep a job's
// DYLD_ variables out; what dyld said follows.
func refused(program, sip, detail string) error {
	detail = strings.Join(strings.Fields(detail), " ")
	if sipDisabled(sip) {
		return fmt.Errorf("this Mac takes no jobs while System Integrity Protection is off (%s)", detail)
	}
	return fmt.Errorf("a job's DYLD_ variables reach %s, so it could run code outside the sandbox; "+
		"it needs the hardened runtime, and macOS must enforce it (System Integrity Protection on) (%s)", program, detail)
}
