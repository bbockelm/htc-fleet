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
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s %s is not a regular file", what, f.Name())
	}
	groups, _ := os.Getgroups()
	return check(what, f.Name(), fi.Mode(), int(st.Uid), int(st.Gid), process{uid: os.Geteuid(), gid: os.Getegid(), groups: groups})
}
