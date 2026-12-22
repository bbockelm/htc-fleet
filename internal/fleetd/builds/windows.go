package builds

import (
	"regexp"
	"strings"
)

// The MSI of the release that this program was built for, as for the Mac
// package: its file name, its SHA-256, and "true" if it is signed. The setup
// program that holds the MSI has a name and a SHA-256 too, and is signed
// with it.
var (
	WindowsName        string
	WindowsSHA256      string
	WindowsSigned      string
	WindowsSetupName   string
	WindowsSetupSHA256 string
)

// UnsignedMSISuffix ends the name of every MSI that is not signed.
const UnsignedMSISuffix = "-x64-unsigned.msi"

// UnsignedSetupSuffix ends the name of every setup program that is not
// signed.
const UnsignedSetupSuffix = "-x64-unsigned.exe"

var (
	windowsName = regexp.MustCompile(`^htc-fleet-wsl-v[0-9][0-9A-Za-z.+~-]*-x64(-unsigned)?\.msi$`)
	setupName   = regexp.MustCompile(`^htc-fleet-setup-v[0-9][0-9A-Za-z.+~-]*-x64(-unsigned)?\.exe$`)
)

// WindowsPackage is htc-wsl and the WSL distribution with htc-zygote, in one
// MSI for Windows 11 on Intel or AMD processors, and the setup program
// around it.
type WindowsPackage struct {
	Name   string // its file name
	SHA256 string
	Signed bool
	Setup  *WindowsSetup // nil if the release has none
}

// WindowsSetup is the setup program that installs WSL and the MSI.
type WindowsSetup struct {
	Name   string // its file name
	SHA256 string
}

// Windows returns the MSI that this program was built with, or nil if there
// is none or what it was given does not describe one.
func Windows() *WindowsPackage {
	w := ParseWindows(WindowsName, WindowsSHA256, WindowsSigned == "true")
	if w != nil {
		w = w.WithSetup(ParseWindowsSetup(WindowsSetupName, WindowsSetupSHA256))
	}
	return w
}

// ParseWindows describes the MSI of that file name and digest, or returns nil
// if they do not describe one. An MSI named as unsigned is never taken to be
// signed.
func ParseWindows(name, sum string, signed bool) *WindowsPackage {
	if !windowsName.MatchString(name) || !sha256Hex.MatchString(sum) {
		return nil
	}
	return &WindowsPackage{Name: name, SHA256: sum, Signed: signed && !strings.HasSuffix(name, UnsignedMSISuffix)}
}

// ParseWindowsSetup describes the setup program of that file name and
// digest, or returns nil if they do not describe one.
func ParseWindowsSetup(name, sum string) *WindowsSetup {
	if !setupName.MatchString(name) || !sha256Hex.MatchString(sum) {
		return nil
	}
	return &WindowsSetup{Name: name, SHA256: sum}
}

// WithSetup returns a copy of w with that setup program. The two are signed
// only if neither is named as unsigned.
func (w *WindowsPackage) WithSetup(setup *WindowsSetup) *WindowsPackage {
	out := *w
	out.Setup = setup
	if setup != nil && strings.HasSuffix(setup.Name, UnsignedSetupSuffix) {
		out.Signed = false
	}
	return &out
}
