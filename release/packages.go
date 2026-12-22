package release

import (
	"crypto/mldsa"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// UpdateFile is update.json: the signed update, which hosts are sent as it
// is, and beside it the signed list of the update's packages. The list
// is a signature of its own so that the update's payload stays one that hosts
// of earlier versions read.
type UpdateFile struct {
	Envelope
	Packages *Envelope `json:"packages,omitempty"`
}

// PackageList names the packages of htc-zygote that belong to an update, with
// the SHA-256 of each: those for Linux, and the Mac package.
type PackageList struct {
	Format int `json:"format"`
	// Update is the Digest of the update's envelope.
	Update string `json:"update"`
	// Packages maps a package's file name to its SHA-256, in lowercase hex.
	Packages map[string]string `json:"packages"`
}

const packagesContext = "htc-zygote-packages-v1"

var (
	packageFile    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+~-]{0,200}\.(deb|rpm|pkg)$`)
	envelopeDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Validate reports whether l is well formed.
func (l *PackageList) Validate() error {
	if l.Format != Format {
		return fmt.Errorf("package list format %d, want %d", l.Format, Format)
	}
	if !envelopeDigest.MatchString(l.Update) {
		return fmt.Errorf("bad update digest %q", l.Update)
	}
	if len(l.Packages) == 0 {
		return errors.New("the package list is empty")
	}
	for name, sum := range l.Packages {
		if !packageFile.MatchString(name) {
			return fmt.Errorf("bad package name %q", name)
		}
		if !updateSum.MatchString(sum) {
			return fmt.Errorf("bad SHA-256 for %s", name)
		}
	}
	return nil
}

// MacPackage is the file name of the Mac package of a version.
func MacPackage(version string) string { return "htc-mac-" + version + ".pkg" }

// The kinds of Linux package.
const (
	Deb = "deb"
	RPM = "rpm"
)

// PackageVersion is the version and release that packaging/version.sh gives
// the packages built from a git describe: v1.2.3 is 1.2.3-1, v1.2.3-rc1 is
// 1.2.3-0.rc1, and abc1234 is 0.0.0-0.abc1234.
func PackageVersion(describe string) string {
	v := strings.TrimPrefix(describe, "v")
	tag, rest, _ := strings.Cut(v, "-")
	if rest != "" {
		rest = "-" + rest
	}
	if tag == "" || strings.Trim(tag, "0123456789.") != "" {
		tag, rest = "0.0.0", "-"+v
	}
	if rest == "" {
		return tag + "-1"
	}
	return tag + "-0" + strings.ReplaceAll(rest, "-", ".")
}

// packageVersion is the form of PackageVersion that a host passes to its
// package manager.
var packageVersion = regexp.MustCompile(`^[0-9]{1,9}(\.[0-9]{1,9}){0,3}-[0-9][0-9A-Za-z.]{0,99}$`)

// CheckPackageVersion reports whether a package's version and release, as
// PackageVersion gives them, are of the form that hosts install.
func CheckPackageVersion(v string) error {
	if !packageVersion.MatchString(v) {
		return fmt.Errorf("%q is not a version of a package of htc-zygote", v)
	}
	return nil
}

// rpmArch is how RPMs name the architectures that Go calls amd64 and arm64.
var rpmArch = map[string]string{"amd64": "x86_64", "arm64": "aarch64"}

// LinuxPackage is the file name of the package of htc-zygote of a version,
// for a kind of package and an architecture as Go names it, as nfpm writes
// it. It is empty for any other kind or architecture.
func LinuxPackage(format, version, arch string) string {
	v := PackageVersion(version)
	switch {
	case rpmArch[arch] == "":
		return ""
	case format == Deb:
		return "htc-zygote_" + v + "_" + arch + ".deb"
	case format == RPM:
		return "htc-zygote-" + v + "." + rpmArch[arch] + ".rpm"
	}
	return ""
}

// SignUpdateFile signs u and, if there are any, the packages that belong to
// it, by file name and SHA-256.
func SignUpdateFile(u *Update, packages map[string]string, key *mldsa.PrivateKey) (*UpdateFile, error) {
	e, err := SignUpdate(u, key)
	if err != nil {
		return nil, err
	}
	f := &UpdateFile{Envelope: *e}
	if len(packages) == 0 {
		return f, nil
	}
	l := &PackageList{Format: Format, Update: e.Digest(), Packages: packages}
	if err := l.Validate(); err != nil {
		return nil, err
	}
	if f.Packages, err = sign(packagesContext, l, key); err != nil {
		return nil, err
	}
	return f, nil
}

// OpenPackages verifies the package list of f against the trusted keys, and
// that it belongs to f's update. It returns nil if f has no list.
func OpenPackages(f *UpdateFile, trusted []*mldsa.PublicKey) (*PackageList, error) {
	if f.Packages == nil {
		return nil, nil
	}
	var l PackageList
	if err := open(packagesContext, f.Packages, trusted, &l); err != nil {
		return nil, fmt.Errorf("package list: %w", err)
	}
	if err := l.Validate(); err != nil {
		return nil, err
	}
	if l.Update != f.Digest() {
		return nil, errors.New("the package list belongs to another update")
	}
	return &l, nil
}
