package builds

import (
	"regexp"
	"strings"
)

// The MSI of the release that this program was built for, as for the Mac
// package: its file name, its SHA-256, and "true" if it is signed.
var (
	WindowsName   string
	WindowsSHA256 string
	WindowsSigned string
)

// UnsignedMSISuffix ends the name of every MSI that is not signed.
const UnsignedMSISuffix = "-x64-unsigned.msi"

var windowsName = regexp.MustCompile(`^htc-fleet-wsl-v[0-9][0-9A-Za-z.+~-]*-x64(-unsigned)?\.msi$`)

// WindowsPackage is htc-wsl and the WSL distribution with htc-zygote, in one
// MSI for Windows 11 on Intel or AMD processors.
type WindowsPackage struct {
	Name   string // its file name
	SHA256 string
	Signed bool
}

// Windows returns the MSI that this program was built with, or nil if there
// is none or what it was given does not describe one.
func Windows() *WindowsPackage {
	return ParseWindows(WindowsName, WindowsSHA256, WindowsSigned == "true")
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
