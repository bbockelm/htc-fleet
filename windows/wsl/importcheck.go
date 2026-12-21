package wsl

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// ImportFacts is what the service finds on the PC when WSL does not import
// the distribution for the account that runs it.
type ImportFacts struct {
	Output  string // what wsl.exe printed
	Account string // the account that runs the distribution, as PC\htc-fleet
	Dir     string // the distribution's directory
	RootFS  string // the root file system that it is imported from
	Log     string // htc-wsl's log

	// MachineWide is WSL installed for every account, with its own
	// installer, in Program Files\WSL.
	MachineWide bool
	// StoreAccounts are the accounts, by name, for which WSL's package from the
	// Microsoft Store is registered, nil if that is not known;
	// StoreForAccount, whether Account is among them. A package registered
	// for some accounts only cannot be used by the others.
	StoreAccounts   []string
	StoreForAccount bool
	// Policy is what the organisation sets for WSL, under
	// HKLM\SOFTWARE\Policies\WSL: AllowWSL, AllowInboxWSL, AllowWSL1.
	Policy map[string]uint32

	ReadRootFS error    // Account opening RootFS to read, nil if it could
	WriteDir   error    // Account making a file in Dir, nil if it could
	Strangers  []string // what is in Dir and belongs to another account

	// ControlledFolders is Windows Security's controlled folder access,
	// which blocks programs it does not trust from writing in the folders
	// it protects.
	ControlledFolders bool
}

// ImportError is a failed import, and what it was found to come from.
type ImportError struct {
	Cause string // in plain words; "" if it is not known
	Next  string // what someone at the PC should do; "" if it may pass by itself
	WSL   string // what WSL said, on one line
	Err   error
}

func (e *ImportError) Error() string {
	if e.Cause == "" {
		return "importing the distribution: " + e.Err.Error()
	}
	if e.WSL == "" {
		return "importing the distribution failed: " + e.Cause
	}
	return "importing the distribution failed: " + e.Cause + ". WSL said: " + e.WSL
}

func (e *ImportError) Unwrap() error { return e.Err }

// Advice is what to do about it, for "htc-wsl status".
func (e *ImportError) Advice() string { return e.Next }

var (
	errorCodeRE  = regexp.MustCompile(`Error code:\s*(\S+)`)
	unexpectedRE = regexp.MustCompile(`(?s)\s*If this error was unexpected.*$`)
)

// Said is what wsl.exe printed, on one line, without its invitation to
// file an issue.
func Said(out string) string {
	out = strings.ReplaceAll(out, "\x00", "")
	out = unexpectedRE.ReplaceAllString(out, "")
	return strings.Join(strings.Fields(out), " ")
}

// wslErrorCode is WSL's error code, such as Wsl/E_ACCESSDENIED, or "".
func wslErrorCode(out string) string {
	if m := errorCodeRE.FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return ""
}

// installWSL is how to install WSL for every account.
const installWSL = "install WSL for every account, with the .msi from https://github.com/microsoft/WSL/releases, " +
	"then run the HTC Fleet installer again; or run the HTC Fleet installer again, which tries that itself"

// ClassifyImport says, from the facts, why WSL did not import the
// distribution, and what to do. err is what running wsl.exe returned.
func ClassifyImport(f ImportFacts, err error) *ImportError {
	e := &ImportError{WSL: Said(f.Output), Err: err}
	code := wslErrorCode(f.Output)
	denied := strings.HasSuffix(code, "E_ACCESSDENIED") || strings.Contains(f.Output, "Access is denied")
	account := f.Account
	if account == "" {
		account = Distribution
	}
	reinstall := fmt.Sprintf("uninstall HTC Fleet in Settings, Apps; delete %s if it is still there; and run the installer again", f.Dir)
	switch {
	case f.Policy["AllowWSL"] == 0 && hasPolicy(f.Policy, "AllowWSL") || strings.Contains(code, "DISABLED_BY_POLICY"):
		e.Cause = "your organisation's policy turns WSL off on this PC"
		e.Next = "ask whoever manages this PC to allow WSL (the AllowWSL policy), then run the HTC Fleet installer again"
	case !f.StoreForAccount && denied && (!f.MachineWide || len(otherAccounts(f.StoreAccounts, account)) > 0):
		e.Cause = "WSL is not installed for every account on this PC"
		if others := otherAccounts(f.StoreAccounts, account); len(others) > 0 {
			e.Cause = "WSL is installed from the Microsoft Store only for " + accounts(len(others))
		}
		e.Cause += fmt.Sprintf(", so the account %s, which runs the distribution, cannot use it", account)
		if hasPolicy(f.Policy, "AllowInboxWSL") && f.Policy["AllowInboxWSL"] == 0 {
			e.Cause += "; your organisation's policy also turns off the WSL that comes with Windows"
		}
		e.Next = installWSL
	case f.ReadRootFS != nil:
		e.Cause = fmt.Sprintf("the account %s cannot read %s (%v)", account, f.RootFS, f.ReadRootFS)
		e.Next = "give the Users group permission to read the HTC Fleet folder in Program Files, or " + reinstall
	case f.WriteDir != nil:
		e.Cause = fmt.Sprintf("the account %s cannot write in %s (%v)", account, f.Dir, f.WriteDir)
		e.Next = reinstall
	case len(f.Strangers) > 0:
		e.Cause = fmt.Sprintf("%s has files from an earlier installation: %s", f.Dir, strings.Join(f.Strangers, ", "))
		e.Next = reinstall
	case strings.Contains(code, "ERROR_FILE_EXISTS") || strings.Contains(code, "ERROR_ALREADY_EXISTS"):
		e.Cause = fmt.Sprintf("%s already has a distribution's disk, from an earlier installation", f.Dir)
		e.Next = reinstall
	case virtualizationOff(code, f.Output):
		e.Cause = "virtualization is off on this PC, so WSL 2 cannot run"
		e.Next = "turn on virtualization in the PC's firmware (UEFI or BIOS) settings and turn on Virtual Machine Platform " +
			"in Windows Features, restart Windows, then run the HTC Fleet installer again"
	case denied && f.ControlledFolders:
		e.Cause = "Windows Security's controlled folder access is on, and may have stopped WSL from writing the distribution's disk"
		e.Next = "in Windows Security, Virus & threat protection, Ransomware protection, look in Block history; " +
			"allow what was blocked, or turn controlled folder access off, then run the HTC Fleet installer again"
	case denied:
		e.Cause = fmt.Sprintf("WSL refused the account %s, which runs the distribution", account)
		log := f.Log
		if log == "" {
			log = "htc-wsl.log"
		}
		e.Next = fmt.Sprintf("send %s, and what wsl --version and wsl --status print, to the people who run this fleet", log)
	}
	return e
}

func hasPolicy(p map[string]uint32, name string) bool {
	_, ok := p[name]
	return ok
}

// accounts says how many people's accounts: their names stay on the PC.
func accounts(n int) string {
	if n == 1 {
		return "one person's account"
	}
	return fmt.Sprintf("%d people's accounts", n)
}

// otherAccounts are the accounts but one, in order.
func otherAccounts(accounts []string, but string) []string {
	var out []string
	for _, a := range accounts {
		if !strings.EqualFold(a, but) && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	slices.Sort(out)
	return out
}

// virtualizationOff says whether WSL said that it cannot start virtual
// machines.
func virtualizationOff(code, out string) bool {
	for _, s := range []string{"HCS_E_HYPERV_NOT_INSTALLED", "VIRTUAL_MACHINE_PLATFORM", "HCS_E_SERVICE_NOT_AVAILABLE"} {
		if strings.Contains(code, s) || strings.Contains(out, s) {
			return true
		}
	}
	return false
}

// Summary is the facts on one line, for the log.
func (f ImportFacts) Summary() string {
	yes := func(b bool) string {
		if b {
			return "yes"
		}
		return "no"
	}
	could := func(err error) string {
		if err == nil {
			return "yes"
		}
		return "no (" + err.Error() + ")"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "WSL for every account: %s", yes(f.MachineWide))
	switch {
	case f.StoreAccounts == nil:
		b.WriteString("; WSL from the Microsoft Store: not known")
	case len(f.StoreAccounts) == 0:
		b.WriteString("; WSL from the Microsoft Store: for nobody")
	default:
		among := f.Account + " among them"
		if !f.StoreForAccount {
			among = "not " + among
		}
		fmt.Fprintf(&b, "; WSL from the Microsoft Store for: %s, %s", accounts(len(f.StoreAccounts)), among)
	}
	if len(f.Policy) == 0 {
		b.WriteString("; WSL policy: none")
	} else {
		names := make([]string, 0, len(f.Policy))
		for n := range f.Policy {
			names = append(names, n)
		}
		slices.Sort(names)
		b.WriteString("; WSL policy:")
		for _, n := range names {
			fmt.Fprintf(&b, " %s=%d", n, f.Policy[n])
		}
	}
	fmt.Fprintf(&b, "; %s reads the root file system: %s", f.Account, could(f.ReadRootFS))
	fmt.Fprintf(&b, "; %s writes in %s: %s", f.Account, f.Dir, could(f.WriteDir))
	if len(f.Strangers) > 0 {
		fmt.Fprintf(&b, "; other accounts' files there: %s", strings.Join(f.Strangers, ", "))
	}
	fmt.Fprintf(&b, "; controlled folder access: %s", yes(f.ControlledFolders))
	return b.String()
}
