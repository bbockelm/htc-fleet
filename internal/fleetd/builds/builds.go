// Package builds finds the htc-zygote builds that the service hands out, and
// the signed update that names them.
//
// A build is a file named htc-zygote-linux-<arch>; the update is update.json
// beside them. They all come from the first of these places that has a build:
// the configured directory, the directory a package installs (build tag
// package_files), and what is compiled in (build tag embed_zygote). Packages of
// htc-zygote are in the directory PackagesDir beside builds on disk; the Mac
// package, the MSI and the setup program for Windows are there too, or
// compiled in with the builds.
package builds

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/htcondor/htc-fleet/release"
)

// Prefix starts the name of every build.
const Prefix = "htc-zygote-linux-"

// UpdateFile is the name of the signed update.
const UpdateFile = "update.json"

// Arches are the architectures there may be builds for, as Go names them.
var Arches = []string{"amd64", "arm64"}

// Build is the agent for one architecture.
type Build struct {
	Arch   string
	SHA256 string
	path   string
	body   []byte
}

// Name is the build's file name.
func (b *Build) Name() string { return Prefix + b.Arch }

// Set finds builds. A file is hashed again only when it changes.
type Set struct {
	dirs     []string
	embedded map[string][]byte // by file name
	files    fs.FS             // PackagesDir, compiled in; nil if it is not

	mu      sync.Mutex
	digests map[string]digest
}

type digest struct {
	size int64
	mod  time.Time
	sum  string
}

// New returns the builds in dir, if it is not empty, and those that this
// program carries or was packaged with.
func New(dir string) (*Set, error) {
	files, err := embedded()
	s := newSet(files, dir, packageDir)
	s.files = embeddedPackages()
	return s, err
}

func newSet(files map[string][]byte, dirs ...string) *Set {
	s := &Set{embedded: files, digests: map[string]digest{}}
	for _, d := range dirs {
		if d != "" {
			s.dirs = append(s.dirs, d)
		}
	}
	return s
}

// All returns the builds there are, by architecture.
func (s *Set) All() (map[string]*Build, error) {
	out, _, err := s.find()
	return out, err
}

// find returns the builds and the directory they are in, which is "" for the
// embedded ones.
func (s *Set) find() (map[string]*Build, string, error) {
	out := map[string]*Build{}
	var errs []error
	for _, dir := range s.dirs {
		for _, arch := range Arches {
			b, err := s.file(filepath.Join(dir, Prefix+arch), arch)
			if err != nil {
				errs = append(errs, err)
			}
			if b != nil {
				out[arch] = b
			}
		}
		if len(out) > 0 {
			return out, dir, errors.Join(errs...)
		}
	}
	for _, arch := range Arches {
		if body := s.embedded[Prefix+arch]; body != nil {
			out[arch] = &Build{Arch: arch, SHA256: s.sumBody(arch, body), body: body}
		}
	}
	return out, "", errors.Join(errs...)
}

// Update is a signed update that names exactly the builds there are.
type Update struct {
	*release.Update
	Envelope *release.Envelope
	Digest   string
	// Packages are the SHA-256 sums of the update's packages, by file name,
	// from its signed package list, which PackageList is; nil if update.json
	// has none.
	Packages    map[string]string
	PackageList *release.Envelope
}

// Update reads the update and checks it against the trusted keys and the
// builds. It returns nil if there are no builds.
func (s *Set) Update(trusted []*mldsa.PublicKey) (*Update, error) {
	e, all, err := s.readUpdate()
	if e == nil || err != nil {
		return nil, err
	}
	u, err := release.OpenUpdate(&e.Envelope, trusted)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", UpdateFile, err)
	}
	if err := matches(u, all); err != nil {
		return nil, err
	}
	l, err := release.OpenPackages(e, trusted)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", UpdateFile, err)
	}
	out := &Update{Update: u, Envelope: &e.Envelope, Digest: e.Digest()}
	if l != nil {
		out.Packages, out.PackageList = l.Packages, e.Packages
	}
	return out, nil
}

func (s *Set) readUpdate() (*release.UpdateFile, map[string]*Build, error) {
	all, dir, err := s.find()
	if err != nil || len(all) == 0 {
		return nil, all, err
	}
	data := s.embedded[UpdateFile]
	where := "this program"
	if dir != "" {
		where = dir
		data, err = os.ReadFile(filepath.Join(dir, UpdateFile)) //nolint:gosec // in the operator's directory
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, all, err
		}
	}
	if data == nil {
		return nil, all, fmt.Errorf("there is no %s with the builds in %s", UpdateFile, where)
	}
	var e release.UpdateFile
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, all, fmt.Errorf("%s: %w", UpdateFile, err)
	}
	return &e, all, nil
}

// matches requires that u names these builds and no others.
func matches(u *release.Update, all map[string]*Build) error {
	want := map[string]string{}
	for arch, b := range all {
		want["linux/"+arch] = b.SHA256
	}
	if !maps.Equal(u.Builds, want) {
		return fmt.Errorf("%s is for version %s, but not for exactly the builds beside it", UpdateFile, u.Version)
	}
	return nil
}

func (s *Set) sumBody(arch string, body []byte) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.digests["embedded "+arch]
	if !ok {
		sum := sha256.Sum256(body)
		d.sum = hex.EncodeToString(sum[:])
		s.digests["embedded "+arch] = d
	}
	return d.sum
}

// file describes a build on disk, or returns nil if there is none.
func (s *Set) file(path, arch string) (*Build, error) {
	sum, err := s.sumFile(path, true)
	if sum == "" || err != nil {
		return nil, err
	}
	return &Build{Arch: arch, SHA256: sum, path: path}, nil
}

// sumFile returns the SHA-256 of a file, or "" if there is no file. With
// follow false, a symbolic link is refused.
func (s *Set) sumFile(path string, follow bool) (string, error) {
	stat := os.Stat
	if !follow {
		stat = os.Lstat
	}
	fi, err := stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	s.mu.Lock()
	d, ok := s.digests[path]
	s.mu.Unlock()
	if ok && d.size == fi.Size() && d.mod.Equal(fi.ModTime()) {
		return d.sum, nil
	}
	// Hashed without the lock: a large file that changed holds up nobody
	// who asks about another.
	var f *os.File
	if follow {
		f, err = os.Open(path) //nolint:gosec // a file in the operator's directory
	} else {
		f, err = openRegular(path)
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	d = digest{size: fi.Size(), mod: fi.ModTime(), sum: hex.EncodeToString(h.Sum(nil))}
	s.mu.Lock()
	s.digests[path] = d
	s.mu.Unlock()
	return d.sum, nil
}

// openRegular opens a file that is not a symbolic link, and that is the file
// that was looked at, should the name have been replaced in between.
func openRegular(path string) (*os.File, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.Open(path) //nolint:gosec // checked above, and again below
	if err != nil {
		return nil, err
	}
	if after, err := f.Stat(); err != nil || !os.SameFile(before, after) {
		_ = f.Close()
		return nil, errors.Join(fmt.Errorf("%s changed while it was opened", path), err)
	}
	return f, nil
}

// Serve answers a GET or HEAD with the build.
func (b *Build) Serve(w http.ResponseWriter, r *http.Request) error {
	var content io.ReadSeeker = bytes.NewReader(b.body)
	if b.path != "" {
		f, err := os.Open(b.path)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		content = f
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+b.Name()+`"`)
	w.Header().Set("ETag", `"`+b.SHA256+`"`)
	http.ServeContent(w, r, "", time.Time{}, content)
	return nil
}
