//go:build windows

package winsvc

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/htcondor/htc-fleet/windows/wsl"
)

// Paths are where htc-wsl keeps its files.
type Paths struct {
	Data    string // C:\ProgramData\htc-fleet
	Conf    string // htc-fleet.conf
	ConfDir string // config.d
	State   string // what only the system may read: htc-fleet's password, the reporting key
	Log     string // htc-wsl.log
	WSL     string // the distribution's disk
	RootFS  string // the distribution's root file system, beside the program
}

// DefaultPaths are the installed ones.
func DefaultPaths() (Paths, error) {
	pd, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return Paths{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return Paths{}, err
	}
	data := filepath.Join(pd, "htc-fleet")
	return Paths{
		Data:    data,
		Conf:    filepath.Join(data, "htc-fleet.conf"),
		ConfDir: filepath.Join(data, "config.d"),
		State:   filepath.Join(data, "state"),
		Log:     filepath.Join(data, "log", "htc-wsl.log"),
		WSL:     filepath.Join(data, "wsl"),
		RootFS:  filepath.Join(filepath.Dir(exe), "htc-fleet-wsl.tar.gz"),
	}, nil
}

// Places are where the settings are.
func (p Paths) Places() wsl.Places {
	return wsl.Places{Conf: p.Conf, Dir: p.ConfDir, Check: CheckAdminOnly}
}

// The access control lists of htc-wsl's directories, which inherit nothing.
const (
	sddlAdmins = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
	sddlSystem = "D:P(A;OICI;FA;;;SY)"
	// htc-fleet's password file: the system, and administrators may read it.
	sddlAccountFile = "D:P(A;;FA;;;SY)(A;;FR;;;BA)"
)

// sddlDisk is the access control list of the distribution's directory,
// which is htc-fleet's to write.
func sddlDisk(sid string) string { return sddlSystem + "(A;OICI;FA;;;BA)(A;OICI;FA;;;" + sid + ")" }

// mkdirACL makes a directory with an access control list, or sets the list
// of one that is there.
func mkdirACL(path, sddl string) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	err = windows.CreateDirectory(windows.StringToUTF16Ptr(path), &sa)
	if err == nil || !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

// writeACL writes a file and gives it an access control list. Until then
// it has its directory's.
func writeACL(path string, data []byte, sddl string) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

// passwordFile keeps htc-fleet's password, encrypted with this machine's
// DPAPI key.
func (p Paths) passwordFile() string { return filepath.Join(p.State, "account") }

func protect(data []byte) ([]byte, error) {
	in := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]} //nolint:gosec // a password, not 4 GB
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil,
		windows.CRYPTPROTECT_LOCAL_MACHINE|windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, fmt.Errorf("CryptProtectData: %w", err)
	}
	defer func() { _, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data))) }()
	return append([]byte(nil), unsafe.Slice(out.Data, out.Size)...), nil
}

func unprotect(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("nothing to decrypt")
	}
	in := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]} //nolint:gosec // a password, not 4 GB
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, fmt.Errorf("CryptUnprotectData: %w", err)
	}
	defer func() { _, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data))) }()
	return append([]byte(nil), unsafe.Slice(out.Data, out.Size)...), nil
}

// newPassword is random, and has the four kinds of characters that a
// password policy may ask for.
func newPassword() (string, error) {
	b := make([]byte, 30)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "Aa1!" + base64.RawURLEncoding.EncodeToString(b), nil
}

// EnsureAccount makes htc-fleet, or gives it a new password, and gives it
// the rights it needs and no others.
func EnsureAccount(p Paths) (*windows.SID, error) {
	if err := mkdirACL(p.State, sddlSystem); err != nil {
		return nil, err
	}
	password, err := newPassword()
	if err != nil {
		return nil, err
	}
	if err := addUser(wsl.Distribution, password, "Runs the HTC fleet's WSL distribution"); err != nil {
		return nil, err
	}
	sealed, err := protect([]byte(password))
	if err != nil {
		return nil, err
	}
	if err := writeACL(p.passwordFile(), sealed, sddlAccountFile); err != nil {
		return nil, err
	}
	sid, _, _, err := windows.LookupSID("", wsl.Distribution)
	if err != nil {
		return nil, err
	}
	if err := addRights(sid, "SeBatchLogonRight", "SeDenyInteractiveLogonRight",
		"SeDenyRemoteInteractiveLogonRight", "SeDenyNetworkLogonRight"); err != nil {
		return nil, err
	}
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon\SpecialAccounts\UserList`, registry.SET_VALUE)
	if err != nil {
		return nil, err
	}
	defer func() { _ = k.Close() }()
	if err := k.SetDWordValue(wsl.Distribution, 0); err != nil {
		return nil, err
	}
	return sid, nil
}

// RemoveAccount deletes htc-fleet, its profile and its password.
func RemoveAccount(ctx context.Context, p Paths) error {
	var errs []error
	if sid, _, _, err := windows.LookupSID("", wsl.Distribution); err == nil {
		if err := until(ctx, removeWait, func() error { return deleteProfile(sid.String()) }); err != nil {
			errs = append(errs, fmt.Errorf("its profile: %w", err))
		}
		if err := removeRights(sid); err != nil {
			errs = append(errs, fmt.Errorf("its rights: %w", err))
		}
	}
	errs = append(errs, deleteUser(wsl.Distribution))
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon\SpecialAccounts\UserList`, registry.SET_VALUE); err == nil {
		_ = k.DeleteValue(wsl.Distribution)
		_ = k.Close()
	}
	if err := os.Remove(p.passwordFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Session is htc-fleet logged on, with its profile loaded.
type Session struct {
	Token   windows.Token
	Profile string
	unload  func()
}

// Close logs htc-fleet off.
func (s *Session) Close() {
	s.unload()
	_ = s.Token.Close()
}

// Logon logs htc-fleet on as a batch job and loads its profile.
func Logon(p Paths) (*Session, error) {
	sealed, err := os.ReadFile(p.passwordFile())
	if err != nil {
		return nil, fmt.Errorf("htc-fleet's password: %w", err)
	}
	password, err := unprotect(sealed)
	if err != nil {
		return nil, err
	}
	token, err := logonUser(wsl.Distribution, string(password))
	if err != nil {
		return nil, err
	}
	unload, err := loadProfile(token, wsl.Distribution)
	if err != nil {
		_ = token.Close()
		return nil, err
	}
	profile, err := token.GetUserProfileDirectory()
	if err != nil {
		unload()
		_ = token.Close()
		return nil, err
	}
	return &Session{Token: token, Profile: profile, unload: unload}, nil
}
