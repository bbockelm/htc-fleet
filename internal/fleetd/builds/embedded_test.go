//go:build embed_zygote

package builds

import (
	"bytes"
	"crypto/mldsa"
	"debug/elf"
	"encoding/json"
	"io"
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
	return newSet(files)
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
	text := os.Getenv("FLEETD_TEST_RELEASE_KEY")
	if text == "" {
		t.Log("FLEETD_TEST_RELEASE_KEY is not set, so the signature was not checked")
		return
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
	if _, err := s.Update([]*mldsa.PublicKey{pub}); err != nil {
		t.Error(err)
	}
}

// FLEETD_TEST_ZYGOTE_DIR is the directory that the image copies to
// /usr/share/htc-fleet/zygote: the builds, update.json, and the packages in
// PackagesDir. There must be a deb and an rpm for each build, of the version
// that update.json names.
func TestEmbedded_Packages(t *testing.T) {
	dir := os.Getenv("FLEETD_TEST_ZYGOTE_DIR")
	if dir == "" {
		t.Skip("FLEETD_TEST_ZYGOTE_DIR is not set")
	}
	s := newSet(nil, dir)
	e, all, err := s.readUpdate()
	if err != nil || e == nil || len(all) != len(Arches) {
		t.Fatalf("%v %d builds: %v", e, len(all), err)
	}
	var u release.Update
	if err := json.Unmarshal(e.Payload, &u); err != nil {
		t.Fatal(err)
	}
	if err := matches(&u, all); err != nil {
		t.Error(err)
	}
	// As packaging/version.sh has it: v1.2.3-rc1 is 1.2.3-0.rc1.
	version, _, _ := strings.Cut(strings.TrimPrefix(u.Version, "v"), "-")
	if strings.Trim(version, "0123456789.") != "" {
		version = "0.0.0"
	}
	pkgs, err := s.Packages()
	if err != nil {
		t.Fatal(err)
	}
	magic := map[string]string{Deb: "!<arch>\n", RPM: "\xed\xab\xee\xdb"}
	have := map[string]bool{}
	for _, p := range pkgs {
		have[p.Format+" "+p.Arch] = true
		if !strings.HasPrefix(p.Version, version+"-") {
			t.Errorf("%s is not of version %s, which update.json names", p.Name, u.Version)
		}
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
