package builds

import (
	"regexp"
	"strings"
)

// The Mac package of the release that this program was built for, which the
// release workflow names when it builds it: its file name, its SHA-256, and
// "true" if it is signed and notarized. The file is in PackagesDir beside the
// builds.
var (
	MacName   string
	MacSHA256 string
	MacSigned string
)

// UnsignedSuffix ends the name of every Mac package that is not signed.
const UnsignedSuffix = "-arm64-unsigned.pkg"

var (
	macName   = regexp.MustCompile(`^htc-mac-v[0-9][0-9A-Za-z.+~-]*\.pkg$`)
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// MacPackage is htc-zygote, htc-mac and HTCondor in one installer package for
// Macs with Apple silicon.
type MacPackage struct {
	Name   string // its file name
	SHA256 string
	Signed bool
}

// Mac returns the Mac package that this program was built with, or nil if
// there is none or what it was given does not describe one.
func Mac() *MacPackage {
	return ParseMac(MacName, MacSHA256, MacSigned == "true")
}

// ParseMac describes the package of that file name and digest, or returns nil
// if they do not describe one. A package named as unsigned is never taken to
// be signed.
func ParseMac(name, sum string, signed bool) *MacPackage {
	if !macName.MatchString(name) || !sha256Hex.MatchString(sum) {
		return nil
	}
	unsigned := strings.HasSuffix(name, UnsignedSuffix)
	return &MacPackage{Name: name, SHA256: sum, Signed: signed && !unsigned}
}
