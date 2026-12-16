package owner

/*
#cgo LDFLAGS: -framework IOKit -framework CoreFoundation
#include <CoreFoundation/CoreFoundation.h>
#include <IOKit/IOKitLib.h>

// input_idle returns nanoseconds since the last input, or -1.
static int64_t input_idle(void) {
	int64_t ns = -1;
	io_service_t s = IOServiceGetMatchingService(kIOMainPortDefault, IOServiceMatching("IOHIDSystem"));
	if (!s) return -1;
	CFTypeRef v = IORegistryEntryCreateCFProperty(s, CFSTR("HIDIdleTime"), kCFAllocatorDefault, 0);
	IOObjectRelease(s);
	if (!v) return -1;
	if (CFGetTypeID(v) != CFNumberGetTypeID() || !CFNumberGetValue(v, kCFNumberSInt64Type, &ns)) ns = -1;
	CFRelease(v);
	return ns;
}
*/
import "C"

import (
	"context"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

func accessed(st *syscall.Stat_t) time.Time { return time.Unix(st.Atimespec.Unix()) }

// Watcher remembers what is slow to find out.
type Watcher struct {
	last   Presence
	looked time.Time
}

// Look returns what can be seen now. Input is always fresh; sessions and
// connections are looked up every few seconds.
func (w *Watcher) Look() Presence {
	now := time.Now()
	if now.Sub(w.looked) >= 3*time.Second {
		w.looked = now
		// What cannot be found out counts as somebody being there.
		sessions, err := run("show State:/Users/ConsoleUser\n", "/usr/sbin/scutil")
		// who lists the sessions that have a terminal, SSH among them.
		terminals, werr := run("", "/usr/bin/who")
		w.last.LoggedIn = err != nil || werr != nil || loggedIn(sessions) || strings.TrimSpace(terminals) != ""
		connections, err := run("", "/usr/sbin/netstat", "-an", "-p", "tcp")
		w.last.ScreenSharing = err != nil || shared(connections)
	}
	w.last.InputIdle = -1
	longest := 1 << 30
	if ns := int64(C.input_idle()); ns >= 0 {
		w.last.InputIdle = int(ns / 1e9)
	}
	w.last.TerminalIdle = terminalIdle("/dev/ttys*", now, longest)
	return w.last
}

func run(input, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	return string(out), err
}
