package builds

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

// PackagesDir is the directory beside the builds that holds packages of
// htc-zygote.
const PackagesDir = "packages"

// The kinds of package.
const (
	Deb = "deb"
	RPM = "rpm"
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

// Packages returns the packages in the directory PackagesDir beside the
// builds, sorted by format and architecture. Builds that are compiled in have
// none. Of two packages of the same format and architecture, neither is
// returned.
func (s *Set) Packages() ([]*Package, error) {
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
	var out []*Package
	var errs []error
	seen := map[[2]string]int{}
	for _, e := range entries {
		p := ParsePackageName(e.Name())
		if p == nil {
			continue
		}
		p.path = filepath.Join(dir, p.Name)
		sum, err := s.sumFile(p.path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if sum == "" {
			continue // removed since
		}
		p.SHA256 = sum
		seen[[2]string{p.Format, p.Arch}]++
		out = append(out, p)
	}
	for _, k := range slices.SortedFunc(maps.Keys(seen), func(a, b [2]string) int { return cmp.Compare(a[0]+a[1], b[0]+b[1]) }) {
		if seen[k] > 1 {
			errs = append(errs, fmt.Errorf("%s has more than one %s package for %s; none of them is offered", dir, k[0], k[1]))
		}
	}
	out = slices.DeleteFunc(out, func(p *Package) bool { return seen[[2]string{p.Format, p.Arch}] > 1 })
	slices.SortFunc(out, func(a, b *Package) int {
		return cmp.Or(cmp.Compare(a.Format, b.Format), cmp.Compare(a.Arch, b.Arch))
	})
	return out, errors.Join(errs...)
}

// ContentType is the media type of the package.
func (p *Package) ContentType() string {
	if p.Format == Deb {
		return "application/vnd.debian.binary-package"
	}
	return "application/x-rpm"
}

// Serve answers a GET or HEAD with the package.
func (p *Package) Serve(w http.ResponseWriter, r *http.Request) error {
	f, err := os.Open(p.path)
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
