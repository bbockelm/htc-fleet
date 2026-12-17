//go:build !windows

package secfile

import (
	"fmt"
	"os"
	"syscall"
)

// Check applies the rule to an open file. what says what it is, such as
// "signing key", in messages.
func Check(f *os.File, what string) error {
	return apply(f, what, check)
}

// CheckWritten is Check for a file that the service wrote itself, in its own
// data directory.
func CheckWritten(f *os.File, what string) error {
	return apply(f, what, checkWritten)
}

func apply(f *os.File, what string, rule func(what, name string, mode os.FileMode, uid, gid int, p process) error) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot tell who owns %s %s", what, f.Name())
	}
	groups, _ := os.Getgroups()
	return rule(what, f.Name(), fi.Mode(), int(st.Uid), int(st.Gid), process{uid: os.Geteuid(), gid: os.Getegid(), groups: groups})
}
