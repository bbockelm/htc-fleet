//go:build windows

package winsvc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/htcondor/htc-fleet/windows/wsl"
)

// importDistribution imports the distribution. When WSL does not, it puts
// right what is htc-wsl's own, its directory's and the root file system's
// access, tries once more, and returns a wsl.ImportError that says why.
func (w *Platform) importDistribution(ctx context.Context, sess *Session) error {
	w.Log.Printf("importing the distribution from %s", w.P.RootFS)
	out, err := sess.Import(ctx, w.P)
	if err == nil || ctx.Err() != nil {
		return err
	}
	facts := sess.importFacts(w.P, out)
	if repaired := w.repairAccess(sess, facts); repaired != "" {
		w.Log.Printf("importing the distribution failed: %v; %s, and trying again", err, repaired)
		out, err = sess.Import(ctx, w.P)
		if err == nil || ctx.Err() != nil {
			return err
		}
		facts = sess.importFacts(w.P, out)
	}
	w.Log.Printf("importing the distribution failed; what was found: %s", facts.Summary())
	return wsl.ClassifyImport(facts, err)
}

// repairAccess gives htc-fleet back what it needs of htc-wsl's own files,
// and says what it did, or "".
func (w *Platform) repairAccess(sess *Session, f wsl.ImportFacts) string {
	sid, err := sess.sid()
	if err != nil {
		return ""
	}
	var did []string
	if f.WriteDir != nil {
		if err := mkdirACL(w.P.WSL, sddlDisk(sid.String())); err != nil {
			w.Log.Printf("giving htc-fleet %s again: %v", w.P.WSL, err)
		} else {
			did = append(did, "gave htc-fleet "+w.P.WSL+" again")
		}
	}
	if f.ReadRootFS != nil {
		if err := grantRead(w.P.RootFS, sid); err != nil {
			w.Log.Printf("letting htc-fleet read %s: %v", w.P.RootFS, err)
		} else {
			did = append(did, "let htc-fleet read "+w.P.RootFS)
		}
	}
	return strings.Join(did, " and ")
}

// grantRead adds to a file's access control list that an account may read it.
func grantRead(path string, sid *windows.SID) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_READ | windows.GENERIC_EXECUTE,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_USER, TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}}, dacl)
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}

// sid is htc-fleet's.
func (s *Session) sid() (*windows.SID, error) {
	u, err := s.Token.GetTokenUser()
	if err != nil {
		return nil, err
	}
	return u.User.Sid.Copy()
}

// importFacts looks at what could keep WSL from importing the distribution
// for htc-fleet.
func (s *Session) importFacts(p Paths, out string) wsl.ImportFacts {
	f := wsl.ImportFacts{Output: out, Account: wsl.Distribution, Dir: p.WSL, RootFS: p.RootFS, Log: p.Log}
	sid, err := s.sid()
	if err == nil {
		f.Account = account(sid)
	}
	if pf, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0); err == nil {
		_, err := os.Stat(filepath.Join(pf, "WSL", "wsl.exe"))
		f.MachineWide = err == nil
	}
	if sid != nil {
		f.StoreAccounts, f.StoreForAccount = storeAccounts(sid)
		f.Strangers = strangers(p.WSL, sid)
	}
	f.Policy = wslPolicy()
	f.ReadRootFS = s.as(func() error {
		h, err := windows.CreateFile(windows.StringToUTF16Ptr(p.RootFS), windows.GENERIC_READ, windows.FILE_SHARE_READ,
			nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			return err
		}
		return windows.CloseHandle(h)
	})
	f.WriteDir = s.as(func() error {
		b := make([]byte, 8)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		name := filepath.Join(p.WSL, ".htc-wsl-check-"+hex.EncodeToString(b))
		h, err := windows.CreateFile(windows.StringToUTF16Ptr(name), windows.GENERIC_WRITE|windows.DELETE, 0, nil,
			windows.CREATE_NEW, windows.FILE_ATTRIBUTE_TEMPORARY|windows.FILE_FLAG_DELETE_ON_CLOSE, 0)
		if err != nil {
			return err
		}
		return windows.CloseHandle(h)
	})
	f.ControlledFolders = controlledFolders()
	return f
}

// as runs f on a thread that takes on htc-fleet's identity, and gives it up.
func (s *Session) as(f func() error) error {
	var imp windows.Token
	if err := windows.DuplicateTokenEx(s.Token, windows.TOKEN_IMPERSONATE|windows.TOKEN_QUERY, nil,
		windows.SecurityImpersonation, windows.TokenImpersonation, &imp); err != nil {
		return fmt.Errorf("DuplicateTokenEx: %w", err)
	}
	defer func() { _ = imp.Close() }()
	runtime.LockOSThread()
	if err := windows.SetThreadToken(nil, imp); err != nil {
		runtime.UnlockOSThread()
		return fmt.Errorf("SetThreadToken: %w", err)
	}
	err := f()
	if rerr := windows.RevertToSelf(); rerr != nil {
		// The thread keeps htc-fleet's identity: it ends with this goroutine,
		// which stays locked to it.
		return errors.Join(err, rerr)
	}
	runtime.UnlockOSThread()
	return err
}

// wslPackage is the start of the full name of WSL's package from the
// Microsoft Store.
const wslPackage = "MicrosoftCorporationII.WindowsSubsystemForLinux_"

// appxUsers is where Windows lists, by account, the packages registered for it.
const appxUsers = `SOFTWARE\Microsoft\Windows\CurrentVersion\Appx\AppxAllUserStore`

// storeAccounts are the accounts for which WSL's package is registered, by
// name, and whether sid is among them; nil if that cannot be read.
func storeAccounts(sid *windows.SID) ([]string, bool) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, appxUsers, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return nil, false
	}
	defer func() { _ = k.Close() }()
	users, err := k.ReadSubKeyNames(-1)
	if err != nil {
		return nil, false
	}
	accounts := []string{}
	mine := false
	for _, u := range users {
		if !strings.HasPrefix(u, "S-1-") {
			continue
		}
		uk, err := registry.OpenKey(k, u, registry.ENUMERATE_SUB_KEYS)
		if err != nil {
			continue
		}
		packages, _ := uk.ReadSubKeyNames(-1)
		_ = uk.Close()
		for _, name := range packages {
			if !strings.HasPrefix(name, wslPackage) {
				continue
			}
			if u == sid.String() {
				mine = true
			}
			if us, err := windows.StringToSid(u); err == nil {
				accounts = append(accounts, account(us))
			} else {
				accounts = append(accounts, u)
			}
			break
		}
	}
	return accounts, mine
}

// strangers are what is in dir and belongs to an account but sid.
func strangers(dir string, sid *windows.SID) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		sd, err := windows.GetNamedSecurityInfo(filepath.Join(dir, e.Name()), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
		if err != nil {
			continue
		}
		if owner, _, err := sd.Owner(); err == nil && !owner.Equals(sid) {
			out = append(out, e.Name())
		}
	}
	return out
}

// wslPolicy is what the organisation sets for WSL.
func wslPolicy() map[string]uint32 {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Policies\WSL`, registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	defer func() { _ = k.Close() }()
	p := map[string]uint32{}
	for _, name := range []string{"AllowWSL", "AllowInboxWSL", "AllowWSL1"} {
		if v, _, err := k.GetIntegerValue(name); err == nil {
			p[name] = uint32(v) //nolint:gosec // a DWORD
		}
	}
	return p
}

// controlledFolders says whether Windows Security blocks writes to the
// folders that it protects, by the organisation's policy or the owner's
// choice.
func controlledFolders() bool {
	for _, key := range []string{
		`SOFTWARE\Policies\Microsoft\Windows Defender\Windows Defender Exploit Guard\Controlled Folder Access`,
		`SOFTWARE\Microsoft\Windows Defender\Windows Defender Exploit Guard\Controlled Folder Access`,
	} {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, key, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		v, _, err := k.GetIntegerValue("EnableControlledFolderAccess")
		_ = k.Close()
		if err == nil {
			return v == 1
		}
	}
	return false
}
