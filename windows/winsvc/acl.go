//go:build windows

package winsvc

import (
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// trustedInstaller is NT SERVICE\TrustedInstaller.
const trustedInstaller = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"

// writeRights are the rights that let somebody change a file or directory,
// or what is in it.
const writeRights = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_EA |
	windows.FILE_WRITE_ATTRIBUTES | fileDeleteChild | windows.DELETE | windows.WRITE_DAC |
	windows.WRITE_OWNER | windows.GENERIC_WRITE | windows.GENERIC_ALL

const (
	inheritOnly     = 0x08
	fileDeleteChild = 0x40
)

// trusted says whether a SID is the system, the administrators,
// TrustedInstaller, or an administrator's account: a file that an
// administrator writes belongs to their account.
func trusted(sid *windows.SID) bool {
	return sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
		sid.String() == trustedInstaller || administrator(sid)
}

// administrator says whether an account is a member of the
// administrators, directly or through other groups.
func administrator(sid *windows.SID) bool {
	user, domain, use, err := sid.LookupAccount("")
	if err != nil || use != windows.SidTypeUser {
		return false
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false
	}
	adminsName, _, _, err := admins.LookupAccount("")
	if err != nil {
		return false
	}
	groups, err := localGroups(domain + `\` + user)
	if err != nil {
		return false
	}
	for _, g := range groups {
		if strings.EqualFold(g, adminsName) {
			return true
		}
	}
	return false
}

// CheckAdminOnly refuses a file or directory that is not owned by the
// system or the administrators, that anybody else may change, or that is a
// link.
func CheckAdminOnly(path string, _ bool) error {
	attrs, err := windows.GetFileAttributes(windows.StringToUTF16Ptr(path))
	if err != nil {
		return err
	}
	if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("%s is a link", path)
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	if !trusted(owner) {
		return fmt.Errorf("%s belongs to %s, not to the system or the administrators", path, account(owner))
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if dacl == nil {
		return fmt.Errorf("%s has no access control list, so anybody may change it", path)
	}
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return err
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&inheritOnly != 0 ||
			ace.Mask&writeRights == 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !trusted(sid) {
			return fmt.Errorf("%s may change %s", account(sid), path)
		}
	}
	return nil
}

func account(sid *windows.SID) string {
	if user, domain, _, err := sid.LookupAccount(""); err == nil {
		return domain + `\` + user
	}
	return sid.String()
}
