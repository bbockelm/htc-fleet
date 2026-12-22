package wsl

import "fmt"

// FileSecurity is what Windows says of a file or directory: whether it is a
// link, who owns it, and its access control list. Accounts are SIDs, such as
// S-1-5-18.
type FileSecurity struct {
	Link    bool
	Owner   string
	HasDACL bool // without an access control list, anybody may do anything
	Entries []AccessEntry
}

// AccessEntry is one entry of an access control list.
type AccessEntry struct {
	Allow       bool // ACCESS_ALLOWED_ACE_TYPE; no other kind gives a right
	InheritOnly bool // for what is made inside, not for this
	Mask        uint32
	SID         string
}

// Windows' access rights that let somebody change a file or directory, or
// what is in it.
const (
	rightWriteData       = 0x2
	rightAppendData      = 0x4
	rightWriteEA         = 0x10
	rightDeleteChild     = 0x40
	rightWriteAttributes = 0x100
	rightDelete          = 0x10000
	rightWriteDAC        = 0x40000
	rightWriteOwner      = 0x80000
	rightGenericAll      = 0x10000000
	rightGenericWrite    = 0x40000000

	WriteRights uint32 = rightWriteData | rightAppendData | rightWriteEA | rightDeleteChild | rightWriteAttributes |
		rightDelete | rightWriteDAC | rightWriteOwner | rightGenericAll | rightGenericWrite
)

// AdminOnly refuses a file or directory that is a link, that is not owned
// by an account that trusted accepts, or that an account it does not accept
// may change. trusted accepts the system, the administrators,
// TrustedInstaller and the administrators' own accounts; name says who an
// account is, for the error.
func (f FileSecurity) AdminOnly(path string, trusted func(sid string) bool, name func(sid string) string) error {
	if f.Link {
		return fmt.Errorf("%s is a link", path)
	}
	if !trusted(f.Owner) {
		return fmt.Errorf("%s belongs to %s, not to the system or the administrators", path, name(f.Owner))
	}
	if !f.HasDACL {
		return fmt.Errorf("%s has no access control list, so anybody may change it", path)
	}
	for _, e := range f.Entries {
		if !e.Allow || e.InheritOnly || e.Mask&WriteRights == 0 {
			continue
		}
		if !trusted(e.SID) {
			return fmt.Errorf("%s may change %s", name(e.SID), path)
		}
	}
	return nil
}
