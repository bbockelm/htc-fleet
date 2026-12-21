package wsl

import (
	"errors"
	"strings"
	"testing"
)

// What wsl --import printed for an account for which WSL's package from the
// Microsoft Store was not registered.
const accessDenied = "Access is denied.\r\nError code: Wsl/E_ACCESSDENIED\r\n\r\nIf this error was unexpected, please consider " +
	"searching for existing issues or filing a new issue at https://github.com/microsoft/WSL/issues.\r\n"

func TestSaid(t *testing.T) {
	if got, want := Said(accessDenied), "Access is denied. Error code: Wsl/E_ACCESSDENIED"; got != want {
		t.Errorf("Said = %q, want %q", got, want)
	}
	if got := Said("A\x00c\x00c\x00e\x00s\x00s\x00"); got != "Access" {
		t.Errorf("Said of UTF-16 = %q", got)
	}
	if got := wslErrorCode(accessDenied); got != "Wsl/E_ACCESSDENIED" {
		t.Errorf("wslErrorCode = %q", got)
	}
}

func TestClassifyImport(t *testing.T) {
	healthy := ImportFacts{
		Output: accessDenied, Account: `PC\htc-fleet`, Dir: `C:\ProgramData\htc-fleet\wsl`,
		RootFS: `C:\Program Files\htc-fleet\htc-fleet-wsl.tar.gz`, Log: `C:\ProgramData\htc-fleet\log\htc-wsl.log`,
		MachineWide: true, StoreAccounts: []string{},
	}
	errRun := errors.New("exit status 0xffffffff")
	for _, c := range []struct {
		name  string
		edit  func(*ImportFacts)
		cause string // a part of it; "" for none
		next  string // a part of it; "" for none
	}{
		{"nothing found", func(*ImportFacts) {}, `WSL refused the account PC\htc-fleet`, `C:\ProgramData\htc-fleet\log\htc-wsl.log`},
		{"policy off", func(f *ImportFacts) { f.Policy = map[string]uint32{"AllowWSL": 0} },
			"policy turns WSL off", "AllowWSL"},
		{"policy on", func(f *ImportFacts) { f.Policy = map[string]uint32{"AllowWSL": 1, "AllowWSL1": 0} },
			"WSL refused", "send"},
		{"from the Store for the owner", func(f *ImportFacts) {
			f.MachineWide, f.StoreAccounts = false, []string{`PC\alice`, `PC\bob`, `PC\alice`}
		}, `WSL is installed from the Microsoft Store only for 2 people's accounts, so the account PC\htc-fleet`, "github.com/microsoft/WSL/releases"},
		{"from the Store for the owner, beside WSL's own installation", func(f *ImportFacts) {
			f.StoreAccounts = []string{`PC\alice`}
		}, "WSL is installed from the Microsoft Store only for one person's account,", "for every account"},
		{"not for every account", func(f *ImportFacts) { f.MachineWide, f.StoreAccounts = false, nil },
			"WSL is not installed for every account on this PC", "github.com/microsoft/WSL/releases"},
		{"inbox off too", func(f *ImportFacts) {
			f.MachineWide, f.Policy = false, map[string]uint32{"AllowInboxWSL": 0}
		}, "also turns off the WSL that comes with Windows", "for every account"},
		{"from the Store for htc-fleet too", func(f *ImportFacts) {
			f.MachineWide, f.StoreAccounts, f.StoreForAccount = false, []string{`PC\alice`, `PC\htc-fleet`}, true
		}, "WSL refused", "send"},
		{"not for every account, another error", func(f *ImportFacts) {
			f.MachineWide, f.Output = false, "Error code: Wsl/Service/E_UNEXPECTED"
		}, "", ""},
		{"tarball unreadable", func(f *ImportFacts) { f.ReadRootFS = errors.New("access is denied") },
			`cannot read C:\Program Files\htc-fleet\htc-fleet-wsl.tar.gz (access is denied)`, "Users group"},
		{"directory unwritable", func(f *ImportFacts) { f.WriteDir = errors.New("access is denied") },
			`cannot write in C:\ProgramData\htc-fleet\wsl`, `delete C:\ProgramData\htc-fleet\wsl`},
		{"leftovers", func(f *ImportFacts) { f.Strangers = []string{"ext4.vhdx"} },
			"files from an earlier installation: ext4.vhdx", "uninstall HTC Fleet"},
		{"disk exists", func(f *ImportFacts) {
			f.Output = "The file exists.\nError code: Wsl/Service/RegisterDistro/ERROR_FILE_EXISTS\n"
		}, "already has a distribution's disk", "uninstall"},
		{"no virtualization", func(f *ImportFacts) {
			f.Output = "Error code: Wsl/Service/RegisterDistro/CreateVm/HCS/HCS_E_HYPERV_NOT_INSTALLED"
		}, "virtualization is off", "firmware"},
		{"controlled folders", func(f *ImportFacts) { f.ControlledFolders = true }, "controlled folder access", "Block history"},
		{"controlled folders, another error", func(f *ImportFacts) {
			f.ControlledFolders, f.Output = true, "Error code: Wsl/Service/E_UNEXPECTED"
		}, "", ""},
		{"unknown", func(f *ImportFacts) { f.Output = "Catastrophic failure\nError code: Wsl/Service/E_UNEXPECTED" }, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := healthy
			c.edit(&f)
			e := ClassifyImport(f, errRun)
			if c.cause == "" {
				if e.Cause != "" || e.Advice() != "" {
					t.Errorf("cause %q, advice %q; want none", e.Cause, e.Advice())
				}
				if !strings.HasPrefix(e.Error(), "importing the distribution: exit status") {
					t.Errorf("Error() = %q", e.Error())
				}
			} else {
				if !strings.Contains(e.Cause, c.cause) {
					t.Errorf("cause %q, want it to have %q", e.Cause, c.cause)
				}
				if !strings.Contains(e.Advice(), c.next) || e.Advice() == "" {
					t.Errorf("advice %q, want it to have %q", e.Advice(), c.next)
				}
				if !strings.Contains(e.Error(), "WSL said: "+Said(f.Output)) {
					t.Errorf("Error() = %q, without what WSL said", e.Error())
				}
			}
			if !errors.Is(e, errRun) {
				t.Error("the error does not wrap what running WSL returned")
			}
		})
	}
}

func TestImportFactsSummary(t *testing.T) {
	f := ImportFacts{Account: `PC\htc-fleet`, Dir: `D`, StoreAccounts: []string{`PC\alice`},
		Policy: map[string]uint32{"AllowWSL1": 0, "AllowInboxWSL": 1}, WriteDir: errors.New("access is denied")}
	got := f.Summary()
	for _, want := range []string{
		"WSL for every account: no", `WSL from the Microsoft Store for: one person's account, not PC\htc-fleet among them`, "WSL policy: AllowInboxWSL=1 AllowWSL1=0",
		`PC\htc-fleet reads the root file system: yes`, `PC\htc-fleet writes in D: no (access is denied)`, "controlled folder access: no",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary %q, without %q", got, want)
		}
	}
	if got := (ImportFacts{}).Summary(); !strings.Contains(got, "Store: not known") || !strings.Contains(got, "policy: none") {
		t.Errorf("empty summary %q", got)
	}
}
