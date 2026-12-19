package builds

import (
	"regexp"
	"strings"
)

// The MSI of the release that this program was built for, as for the Mac
// package: where it is, its SHA-256, and "true" if it is signed.
var (
	WindowsURL    string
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
	URL    string
	SHA256 string
	Signed bool
}

// Windows returns the MSI that this program was built with, or nil if there
// is none or what it was given does not describe one.
func Windows() *WindowsPackage {
	return ParseWindows(WindowsURL, WindowsSHA256, WindowsSigned == "true")
}

// ParseWindows describes the MSI at address with that digest, or returns nil
// if they do not describe one. An MSI named as unsigned is never taken to be
// signed.
func ParseWindows(address, sum string, signed bool) *WindowsPackage {
	name := fileAt(address, sum, windowsName)
	if name == "" {
		return nil
	}
	return &WindowsPackage{Name: name, URL: address, SHA256: sum, Signed: signed && !strings.HasSuffix(name, UnsignedMSISuffix)}
}
