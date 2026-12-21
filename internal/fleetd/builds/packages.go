package builds

import (
	"cmp"
	"crypto/mldsa"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/release"
)

// PackagesDir is the directory beside the builds that holds packages of
// htc-zygote.
const PackagesDir = "packages"

// The kinds of package.
const (
	Deb = "deb"
	RPM = "rpm"
	Pkg = "pkg"
)

// Names as nfpm writes them: htc-zygote_1.2.3-1_amd64.deb and
// htc-zygote-1.2.3-1.x86_64.rpm.
var (
	debName = regexp.MustCompile(`^htc-zygote_([0-9][0-9A-Za-z.+~]*-[0-9A-Za-z.+~]+)_(amd64|arm64)\.deb$`)
	rpmName = regexp.MustCompile(`^htc-zygote-([0-9][0-9A-Za-z.+~]*-[0-9A-Za-z.+~]+)\.(x86_64|aarch64)\.rpm$`)
	rpmArch = map[string]string{"x86_64": "amd64", "aarch64": "arm64"}
)

// Package is htc-zygote packaged for one kind of Linux and one architecture.
type Package struct {
	Name    string // its file name
	Format  string // Deb or RPM
	Arch    string // as Go names it
	Version string // as the package manager shows it: 1.2.3-1
	SHA256  string
	path    string
}

// ParsePackageName reads what a package's file name says, or returns nil if it
// is not the name of a package of htc-zygote.
func ParsePackageName(name string) *Package {
	if m := debName.FindStringSubmatch(name); m != nil {
		return &Package{Name: name, Format: Deb, Version: m[1], Arch: m[2]}
	}
	if m := rpmName.FindStringSubmatch(name); m != nil {
		return &Package{Name: name, Format: RPM, Version: m[1], Arch: rpmArch[m[2]]}
	}
	return nil
}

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

// Packages returns the packages in the directory PackagesDir beside the
// builds, sorted by format and architecture: those of the version that the
// update names, if it is signed by a trusted key and names these builds. If
// update.json lists the packages, only those it lists with the same SHA-256
// are offered.
// Builds that are compiled in have none. Errors say what is not offered, and
// why.
func (s *Set) Packages(trusted []*mldsa.PublicKey) ([]*Package, error) {
	all, dir, err := s.find()
	if len(all) == 0 || dir == "" {
		return nil, err
	}
	dir = filepath.Join(dir, PackagesDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var found []*Package
	for _, e := range entries {
		if p := ParsePackageName(e.Name()); p != nil {
			found = append(found, p)
		}
	}
	if len(found) == 0 {
		return nil, nil
	}
	u, err := s.Update(trusted)
	if err != nil || u == nil {
		return nil, errors.Join(fmt.Errorf("the packages in %s are not offered without an update for the builds", dir), err)
	}
	want := PackageVersion(u.Version)
	var out []*Package
	var errs []error
	for _, p := range found {
		if p.Version != want {
			errs = append(errs, fmt.Errorf("%s is not offered: it is not of version %s, which the builds are (%s)", p.Name, want, u.Version))
			continue
		}
		listed, ok := u.Packages[p.Name]
		if u.Packages != nil && !ok {
			errs = append(errs, fmt.Errorf("%s is not offered: %s does not list it", p.Name, UpdateFile))
			continue
		}
		p.path = filepath.Join(dir, p.Name)
		sum, err := s.sumFile(p.path, false)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if sum == "" {
			continue // removed since
		}
		if u.Packages != nil && sum != listed {
			errs = append(errs, fmt.Errorf("%s is not offered: its SHA-256 is not the one that %s lists", p.Name, UpdateFile))
			continue
		}
		p.SHA256 = sum
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b *Package) int {
		return cmp.Or(cmp.Compare(a.Format, b.Format), cmp.Compare(a.Arch, b.Arch))
	})
	return out, errors.Join(errs...)
}

// MacPackage returns the Mac package in the directory PackagesDir beside the
// builds: the one of the version that the update names, if the update lists
// it with the same SHA-256. It is nil if there is none.
func (s *Set) MacPackage(trusted []*mldsa.PublicKey) (*Package, error) {
	all, dir, err := s.find()
	if len(all) == 0 || dir == "" {
		return nil, err
	}
	u, err := s.Update(trusted)
	if err != nil || u == nil {
		return nil, err
	}
	name := release.MacPackage(u.Version)
	listed, ok := u.Packages[name]
	if !ok {
		return nil, nil
	}
	p := &Package{Name: name, Format: Pkg, Arch: "arm64", Version: u.Version, path: filepath.Join(dir, PackagesDir, name)}
	sum, err := s.sumFile(p.path, false)
	switch {
	case err != nil:
		return nil, err
	case sum == "":
		return nil, nil
	case sum != listed:
		return nil, fmt.Errorf("%s is not offered: its SHA-256 is not the one that %s lists", name, UpdateFile)
	}
	p.SHA256 = sum
	return p, nil
}

// Open opens the package's file, which must not be a symbolic link.
func (p *Package) Open() (*os.File, error) { return openRegular(p.path) }

// ContentType is the media type of the package.
func (p *Package) ContentType() string {
	switch p.Format {
	case Deb:
		return "application/vnd.debian.binary-package"
	case Pkg:
		return "application/octet-stream"
	}
	return "application/x-rpm"
}

// Serve answers a GET or HEAD with the package.
func (p *Package) Serve(w http.ResponseWriter, r *http.Request) error {
	f, err := openRegular(p.path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	w.Header().Set("Content-Type", p.ContentType())
	w.Header().Set("Content-Disposition", `attachment; filename="`+p.Name+`"`)
	w.Header().Set("ETag", `"`+p.SHA256+`"`)
	http.ServeContent(w, r, "", time.Time{}, f)
	return nil
}
