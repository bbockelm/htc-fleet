// Package secfile checks that a file that holds a secret is the service's
// own, or root's, and that nobody else may read it.
package secfile

import (
	"fmt"
	"os"
	"slices"
)

// process is who reads the file.
type process struct {
	uid, gid int
	groups   []int
}

// check is Check's rule for a file with an owner, a group and a mode.
// A file owned by root may also be readable by one of the process's groups,
// which is how Kubernetes hands a secret to a process that is not root.
func check(what, name string, mode os.FileMode, uid, gid int, p process) error {
	if !mode.IsRegular() {
		return fmt.Errorf("%s %s is not a regular file", what, name)
	}
	if uid != p.uid && uid != 0 {
		return fmt.Errorf("%s %s must be owned by uid %d or root, is owned by uid %d", what, name, p.uid, uid)
	}
	viaGroup := uid == 0 && p.uid != 0 && (slices.Contains(p.groups, gid) || p.gid == gid)
	allowed := os.FileMode(0o700)
	if viaGroup {
		allowed |= 0o040
	}
	if perm := mode.Perm(); perm&^allowed != 0 {
		return fmt.Errorf("%s %s must not be accessible by others, has mode %04o", what, name, perm)
	}
	return nil
}
