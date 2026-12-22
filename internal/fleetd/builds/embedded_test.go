//go:build embed_zygote

package builds

import (
	"bytes"
	"crypto/mldsa"
	"debug/elf"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/release"
)

func embeddedSet(t *testing.T) *Set {
	t.Helper()
	files, err := embedded()
	if err != nil {
		t.Fatal(err)
	}
	s := newSet(files)
	s.files = embeddedPackages()
	return s
}

func TestEmbedded_ZygoteBuilds(t *testing.T) {
	all, err := embeddedSet(t).All()
	if err != nil {
		t.Fatal(err)
	}
	for arch, want := range map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64} {
		b := all[arch]
		if b == nil {
			t.Errorf("there is no build for %s", arch)
			continue
		}
		f, err := elf.NewFile(bytes.NewReader(b.body))
		if err != nil {
			t.Errorf("%s: %v", arch, err)
			continue
		}
		if f.Machine != want {
			t.Errorf("the build for %s is for %v", arch, f.Machine)
		}
	}
}

// FLEETD_TEST_RELEASE_KEY is the public key that signed the update, as
// htc-release keygen writes it, or the name of its file. With it, the
// signature is checked too.
func TestEmbedded_Update(t *testing.T) {
	s := embeddedSet(t)
	e, all, err := s.readUpdate()
	if err != nil || e == nil {
		t.Fatalf("%v %v", e, err)
	}
	var u release.Update
	if err := json.Unmarshal(e.Payload, &u); err != nil {
		t.Fatal(err)
	}
	if err := u.Validate(); err != nil {
		t.Error(err)
	}
	if err := matches(&u, all); err != nil {
		t.Error(err)
	}
	pub := testKey(t)
	if pub == nil {
		t.Log("FLEETD_TEST_RELEASE_KEY is not set, so the signature was not checked")
		return
	}
	if _, err := s.Update([]*mldsa.PublicKey{pub}); err != nil {
		t.Error(err)
	}
}

// testKey reads FLEETD_TEST_RELEASE_KEY: the public key that signed the
// update, as htc-release keygen writes it, or the name of its file. It is nil
// if the variable is not set.
func testKey(t *testing.T) *mldsa.PublicKey {
	t.Helper()
	text := os.Getenv("FLEETD_TEST_RELEASE_KEY")
	if text == "" {
		return nil
	}
	if !strings.Contains(text, ":") {
		data, err := os.ReadFile(text) //nolint:gosec // whoever runs the test names the file
		if err != nil {
			t.Fatal(err)
		}
		text = string(data)
	}
	pub, err := release.ParsePublicKey(text)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

// FLEETD_TEST_ZYGOTE_DIR is the directory that the image copies to
// /usr/share/htc-fleet/zygote: the builds, update.json, and the packages in
// PackagesDir. There must be a deb and an rpm for each build, of the version
// that update.json names, and FLEETD_TEST_RELEASE_KEY must have signed it.
func TestEmbedded_Packages(t *testing.T) {
	dir := os.Getenv("FLEETD_TEST_ZYGOTE_DIR")
	pub := testKey(t)
	if dir == "" || pub == nil {
		t.Skip("FLEETD_TEST_ZYGOTE_DIR or FLEETD_TEST_RELEASE_KEY is not set")
	}
	s := newSet(nil, dir)
	pkgs, err := s.Packages([]*mldsa.PublicKey{pub})
	if err != nil {
		t.Fatal(err)
	}
	magic := map[string]string{Deb: "!<arch>\n", RPM: "\xed\xab\xee\xdb"}
	have := map[string]bool{}
	for _, p := range pkgs {
		have[p.Format+" "+p.Arch] = true
		f, err := os.Open(filepath.Join(dir, PackagesDir, p.Name)) //nolint:gosec // the test's own directory
		if err != nil {
			t.Fatal(err)
		}
		head := make([]byte, len(magic[p.Format]))
		_, err = io.ReadFull(f, head)
		_ = f.Close()
		if err != nil || string(head) != magic[p.Format] {
			t.Errorf("%s is not a %s package: %q %v", p.Name, p.Format, head, err)
		}
	}
	for _, arch := range Arches {
		for _, format := range []string{Deb, RPM} {
			if !have[format+" "+arch] {
				t.Errorf("there is no %s package for %s", format, arch)
			}
		}
	}
}

// FLEETD_TEST_INSTALLERS names the Mac package, the MSI and the setup program
// that must be compiled in, as NAME=SHA256 separated by spaces, or is "none".
// They must be served, nothing else may be compiled in with them, and the
// files of FLEETD_TEST_ZYGOTE_DIR's PackagesDir, if it is set, must hold them
// too.
func TestEmbedded_Installers(t *testing.T) {
	spec := os.Getenv("FLEETD_TEST_INSTALLERS")
	if spec == "" {
		t.Fatal(`FLEETD_TEST_INSTALLERS is not set: name the files that must be compiled in, or say "none"`)
	}
	want := map[string]string{}
	if spec != "none" {
		for _, f := range strings.Fields(spec) {
			name, digest, ok := strings.Cut(f, "=")
			if !ok || ParseMac(name, digest, false) == nil && ParseWindows(name, digest, false) == nil && ParseWindowsSetup(name, digest) == nil {
				t.Fatalf("FLEETD_TEST_INSTALLERS: %q is not NAME=SHA256 of a Mac package, an MSI or a setup program", f)
			}
			want[name] = digest
		}
	}
	s := embeddedSet(t)
	entries, err := fs.ReadDir(embeddedPackages(), ".")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for _, e := range entries {
		if _, ok := want[e.Name()]; !ok {
			t.Errorf("%s is compiled in, but FLEETD_TEST_INSTALLERS does not name it", e.Name())
		}
	}
	dir := os.Getenv("FLEETD_TEST_ZYGOTE_DIR")
	for name, digest := range want {
		p, err := s.Installer(name, digest)
		if err != nil || p == nil {
			t.Errorf("%s with SHA-256 %s is not served: %+v %v", name, digest, p, err)
			continue
		}
		f, err := p.Open()
		if err != nil {
			t.Fatal(err)
		}
		n, err := f.Seek(0, io.SeekEnd)
		_ = f.Close()
		if err != nil || n == 0 {
			t.Errorf("%s: %d bytes, %v", name, n, err)
		}
		if dir == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, PackagesDir, name)) //nolint:gosec // the test's own directory
		if err != nil {
			t.Errorf("%s is compiled in but not in %s: %v", name, dir, err)
		} else if sum(string(data)) != p.SHA256 {
			t.Errorf("%s differs from the one in %s", name, dir)
		}
	}
}
