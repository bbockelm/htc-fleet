package isolatechild

import (
	"errors"
	"fmt"
	"runtime/debug"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The process's limits.
const (
	dataLimit   = 256 << 20 // its heap, as RLIMIT_DATA
	memoryGoal  = 64 << 20  // where its garbage collector works harder
	filesLimit  = 256
	nicer       = 10
	netAdminBit = 1 << unix.CAP_NET_ADMIN
)

// Confine leaves the process that keeps the isolation with what it needs:
// CAP_NET_ADMIN alone, if it has it, no way to gain privileges, a lower
// priority, and a bounded heap and number of files. It goes on past what
// fails and returns all that did. The program must be built without cgo.
func Confine() error {
	var errs []error
	// prctl changes the thread that calls it only.
	if _, _, e := syscall.AllThreadsSyscall6(unix.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0, 0); e != 0 {
		errs = append(errs, fmt.Errorf("no new privileges: %w", e))
	}
	if err := setCaps(func(c *[2]unix.CapUserData) {
		keep := c[0].Permitted & netAdminBit
		*c = [2]unix.CapUserData{{Effective: keep, Permitted: keep}}
	}); err != nil {
		errs = append(errs, fmt.Errorf("capabilities: %w", err))
	}
	for _, l := range []struct {
		resource int
		max      uint64
		name     string
	}{{unix.RLIMIT_DATA, dataLimit, "heap"}, {unix.RLIMIT_NOFILE, filesLimit, "files"}} {
		var cur unix.Rlimit
		if err := unix.Getrlimit(l.resource, &cur); err != nil {
			errs = append(errs, fmt.Errorf("limit of %s: %w", l.name, err))
			continue
		}
		lim := unix.Rlimit{Cur: min(cur.Cur, l.max), Max: min(cur.Max, l.max)}
		if err := unix.Setrlimit(l.resource, &lim); err != nil {
			errs = append(errs, fmt.Errorf("limit of %s: %w", l.name, err))
		}
	}
	debug.SetMemoryLimit(memoryGoal)
	// Each thread has its own priority; new ones take their creator's.
	if _, _, e := syscall.AllThreadsSyscall(unix.SYS_SETPRIORITY, unix.PRIO_PROCESS, 0, nicer); e != 0 {
		errs = append(errs, fmt.Errorf("priority: %w", e))
	}
	return errors.Join(errs...)
}

// SetAside lowers CAP_NET_ADMIN from the effective set of the agent, and
// keeps it permitted, for the process that keeps the isolation: a process
// that root starts gets its permitted set as its effective one. The program
// must be built without cgo.
func SetAside() error {
	return setCaps(func(c *[2]unix.CapUserData) { c[0].Effective &^= netAdminBit })
}

// setCaps changes the capabilities of every thread of the process.
func setCaps(change func(*[2]unix.CapUserData)) error {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&hdr, &data[0]); err != nil {
		return err
	}
	change(&data)
	// capset changes the thread that calls it only.
	if _, _, e := syscall.AllThreadsSyscall(unix.SYS_CAPSET,
		uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0); e != 0 { //nolint:gosec // as capset(2) takes them
		return e
	}
	return nil
}
