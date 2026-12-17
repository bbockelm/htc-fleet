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
	return checkFile(what, name, mode, uid, gid, p, false)
}

// checkWritten is CheckWritten's rule. It is check's, except that the
// service's own file may also be read and written by one of the process's
// groups: Kubernetes gives each file in a volume to the pod's fsGroup, with
// read and write, every time it mounts the volume.
func checkWritten(what, name string, mode os.FileMode, uid, gid int, p process) error {
	return checkFile(what, name, mode, uid, gid, p, true)
}

func checkFile(what, name string, mode os.FileMode, uid, gid int, p process, written bool) error {
	if !mode.IsRegular() {
		return fmt.Errorf("%s %s is not a regular file", what, name)
	}
	if uid != p.uid && uid != 0 {
		return fmt.Errorf("%s %s must be owned by uid %d or root, is owned by uid %d", what, name, p.uid, uid)
	}
	ourGroup := slices.Contains(p.groups, gid) || p.gid == gid
	allowed := os.FileMode(0o700)
	switch {
	case uid == 0 && p.uid != 0 && ourGroup:
		allowed |= 0o040
	case written && uid == p.uid && ourGroup:
		allowed |= 0o060
	}
	if perm := mode.Perm(); perm&^allowed != 0 {
		return fmt.Errorf("%s %s must not be accessible by others, has mode %04o", what, name, perm)
	}
	return nil
}
