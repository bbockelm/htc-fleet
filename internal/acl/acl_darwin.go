// Package acl reads access control lists.
package acl

import (
	"encoding/binary"
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Of sys/kauth.h: the rights of an access control entry that change a file
// or what a directory holds, and the kinds of entry.
const (
	kauthWriteData     = 1 << 2 // and add_file
	kauthDelete        = 1 << 4
	kauthAppendData    = 1 << 5 // and add_subdirectory
	kauthDeleteChild   = 1 << 6
	kauthWriteSecurity = 1 << 12
	kauthTakeOwnership = 1 << 13
	kauthGenericAll    = 1 << 21
	kauthGenericWrite  = 1 << 23
	kauthWrites        = kauthWriteData | kauthDelete | kauthAppendData | kauthDeleteChild | kauthWriteSecurity |
		kauthTakeOwnership | kauthGenericAll | kauthGenericWrite

	kauthKindMask   = 0xf
	kauthPermit     = 1
	kauthFilesecMag = 0x012cc16d
	kauthNoACL      = 0xffffffff
)

// rootGUID is root's in access control entries.
var rootGUID = [16]byte{0xff, 0xff, 0xee, 0xee, 0xdd, 0xdd, 0xcc, 0xcc, 0xbb, 0xbb, 0xaa, 0xaa, 0, 0, 0, 0}

// Check refuses a file or directory with an access control entry that lets
// anybody but root change it, or what it holds.
func Check(path string) error {
	filesec, err := extendedSecurity(path)
	if err != nil || filesec == nil {
		return err
	}
	return aclWrites(path, filesec)
}

// aclWrites reads a kauth_filesec: its magic, owner and group, and then the
// ACL's entry count, flags and entries of a GUID, flags and rights.
func aclWrites(path string, filesec []byte) error {
	const header, entry = 4 + 16 + 16 + 8, 16 + 8
	le := binary.LittleEndian
	if len(filesec) < header || le.Uint32(filesec) != kauthFilesecMag {
		return fmt.Errorf("%s: cannot read its access control list", path)
	}
	count := le.Uint32(filesec[36:])
	if count == kauthNoACL {
		return nil
	}
	if uint64(len(filesec)) < header+uint64(count)*entry {
		return fmt.Errorf("%s: cannot read its access control list", path)
	}
	for i := range int(count) {
		ace := filesec[header+i*entry:]
		if [16]byte(ace[:16]) != rootGUID && le.Uint32(ace[16:])&kauthKindMask == kauthPermit && le.Uint32(ace[20:])&kauthWrites != 0 {
			return fmt.Errorf("%s has an access control entry that lets users other than root change it", path)
		}
	}
	return nil
}

// extendedSecurity returns the kauth_filesec of path, or nil if it has none.
func extendedSecurity(path string) ([]byte, error) {
	list := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_RETURNED_ATTRS | unix.ATTR_CMN_EXTENDED_SECURITY}
	name, err := unix.BytePtrFromString(path)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 64<<10)
	// x/sys/unix has no wrapper of getattrlist, so this goes through libc's
	// syscall(); reading an ACL otherwise needs cgo.
	_, _, errno := unix.Syscall6(unix.SYS_GETATTRLIST, //nolint:staticcheck // as above
		uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&list)), //nolint:gosec // as above
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), unix.FSOPT_NOFOLLOW, 0) //nolint:gosec // as above
	if errno != 0 {
		return nil, fmt.Errorf("%s: %w", path, errno)
	}
	// The length, the attributes returned, and a reference to the data.
	le := binary.LittleEndian
	n := le.Uint32(buf)
	if n < 32 || int(n) > len(buf) {
		return nil, errors.New("getattrlist: a short answer")
	}
	if le.Uint32(buf[4:])&unix.ATTR_CMN_EXTENDED_SECURITY == 0 {
		return nil, nil
	}
	// A negative offset, read without its sign, is past the end.
	offset, length := int64(le.Uint32(buf[24:])), int64(le.Uint32(buf[28:]))
	start := 24 + offset
	if start < 32 || start+length > int64(n) {
		return nil, errors.New("getattrlist: a short answer")
	}
	return buf[start : start+length], nil
}
