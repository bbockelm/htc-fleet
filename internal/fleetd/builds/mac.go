package builds

import (
	"net/url"
	"regexp"
	"strings"
)

// The Mac package of the release that this program was built for, which the
// release workflow names when it builds it: where the package is, its
// SHA-256, and "true" if it is signed and notarized.
var (
	MacURL    string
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
	URL    string
	SHA256 string
	Signed bool
}

// Mac returns the Mac package that this program was built with, or nil if
// there is none or what it was given does not describe one.
func Mac() *MacPackage {
	return ParseMac(MacURL, MacSHA256, MacSigned == "true")
}

// ParseMac describes the package at address with that digest, or returns nil
// if they do not describe one. A package named as unsigned is never taken to
// be signed.
func ParseMac(address, sum string, signed bool) *MacPackage {
	name := fileAt(address, sum, macName)
	if name == "" {
		return nil
	}
	unsigned := strings.HasSuffix(name, UnsignedSuffix)
	return &MacPackage{Name: name, URL: address, SHA256: sum, Signed: signed && !unsigned}
}

// fileAt returns the name of the file at address, or "" if that or its digest
// is not as it should be.
func fileAt(address, sum string, names *regexp.Regexp) string {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || !sha256Hex.MatchString(sum) {
		return ""
	}
	name := u.Path[strings.LastIndex(u.Path, "/")+1:]
	if !names.MatchString(name) {
		return ""
	}
	return name
}
