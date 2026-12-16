// Package builds finds the htc-zygote builds that the service hands out.
//
// A build is a file named htc-zygote-linux-<arch>. For each architecture the
// first of these that has one is used: the configured directory, the
// directory a package installs (build tag package_files), and the builds
// compiled in (build tag embed_zygote).
package builds

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Prefix starts the name of every build.
const Prefix = "htc-zygote-linux-"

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
	embedded map[string][]byte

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
	s := &Set{digests: map[string]digest{}}
	for _, d := range []string{dir, packageDir} {
		if d != "" {
			s.dirs = append(s.dirs, d)
		}
	}
	var err error
	s.embedded, err = embedded()
	return s, err
}

// All returns the builds there are, by architecture.
func (s *Set) All() (map[string]*Build, error) {
	out := map[string]*Build{}
	var errs []error
	for _, arch := range Arches {
		for _, dir := range s.dirs {
			b, err := s.file(filepath.Join(dir, Prefix+arch), arch)
			if err != nil {
				errs = append(errs, err)
			}
			if b != nil {
				out[arch] = b
				break
			}
		}
		if body := s.embedded[arch]; out[arch] == nil && body != nil {
			out[arch] = &Build{Arch: arch, SHA256: s.sumBody(arch, body), body: body}
		}
	}
	return out, errors.Join(errs...)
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
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.digests[path]; ok && d.size == fi.Size() && d.mod.Equal(fi.ModTime()) {
		return &Build{Arch: arch, SHA256: d.sum, path: path}, nil
	}
	f, err := os.Open(path) //nolint:gosec // a build in the operator's directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	d := digest{size: fi.Size(), mod: fi.ModTime(), sum: hex.EncodeToString(h.Sum(nil))}
	s.digests[path] = d
	return &Build{Arch: arch, SHA256: d.sum, path: path}, nil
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
