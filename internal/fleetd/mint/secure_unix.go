//go:build !windows

package mint

import (
	"fmt"
	"os"
	"slices"
	"syscall"
)

// checkSecure requires that a key file belongs to this user or to root and
// that nobody else can read it. A file owned by root may also be readable by
// one of this process's groups, which is how Kubernetes hands a secret to a
// process that is not root.
func checkSecure(f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() {
		return fmt.Errorf("signing key %s is not a regular file", f.Name())
	}
	uid := os.Geteuid()
	if int(st.Uid) != uid && st.Uid != 0 {
		return fmt.Errorf("signing key %s must be owned by uid %d or root, is owned by uid %d", f.Name(), uid, st.Uid)
	}
	groups, _ := os.Getgroups()
	viaGroup := st.Uid == 0 && uid != 0 && (slices.Contains(groups, int(st.Gid)) || os.Getegid() == int(st.Gid))
	allowed := os.FileMode(0o700)
	if viaGroup {
		allowed |= 0o040
	}
	if perm := fi.Mode().Perm(); perm&^allowed != 0 {
		return fmt.Errorf("signing key %s must not be accessible by others, has mode %04o", f.Name(), perm)
	}
	return nil
}
