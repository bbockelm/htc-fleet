package builds

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePackageName(t *testing.T) {
	for name, want := range map[string]*Package{
		"htc-zygote_1.2.3-1_amd64.deb":                    {Format: Deb, Arch: "amd64", Version: "1.2.3-1"},
		"htc-zygote_1.2.3-0.rc1_arm64.deb":                {Format: Deb, Arch: "arm64", Version: "1.2.3-0.rc1"},
		"htc-zygote-1.2.3-1.x86_64.rpm":                   {Format: RPM, Arch: "amd64", Version: "1.2.3-1"},
		"htc-zygote-0.0.0-0.5.gabc1234.dirty.aarch64.rpm": {Format: RPM, Arch: "arm64", Version: "0.0.0-0.5.gabc1234.dirty"},
		"htc-zygote_1.2.3-1_i386.deb":                     nil,
		"htc-zygote-1.2.3-1.i686.rpm":                     nil,
		"htc-zygote-1.2.3-1.src.rpm":                      nil,
		"htc-fleetd_1.2.3-1_amd64.deb":                    nil,
		"htc-zygote_1.2.3_amd64.deb":                      nil, // no release
		"htc-zygote_../1.2.3-1_amd64.deb":                 nil,
		"htc-zygote_1.2.3-1_amd64.deb.sig":                nil,
		"htc-zygote-linux-amd64":                          nil,
		"SHA256SUMS":                                      nil,
	} {
		got := ParsePackageName(name)
		if want == nil {
			if got != nil {
				t.Errorf("%s: %+v", name, got)
			}
			continue
		}
		if got == nil || got.Name != name || got.Format != want.Format || got.Arch != want.Arch || got.Version != want.Version {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
}

func TestPackages(t *testing.T) {
	configured, packaged := t.TempDir(), t.TempDir()
	s := newSet(map[string][]byte{Prefix + "amd64": []byte("e-amd")}, configured, packaged)
	names := func() string {
		t.Helper()
		all, err := s.Packages()
		if err != nil {
			t.Error(err)
		}
		var out []string
		for _, p := range all {
			if p.SHA256 != sum("pkg "+p.Name) {
				t.Errorf("%s: %s", p.Name, p.SHA256)
			}
			out = append(out, p.Name)
		}
		return strings.Join(out, " ")
	}
	put := func(dir, name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, PackagesDir), 0o750); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, PackagesDir), name, "pkg "+name)
	}
	// The compiled-in builds have no packages.
	if got := names(); got != "" {
		t.Errorf("embedded: %q", got)
	}
	// Packages are beside builds, and the first place with a build supplies them.
	put(packaged, "htc-zygote_1.0.0-1_amd64.deb")
	if got := names(); got != "" {
		t.Errorf("without a build beside them: %q", got)
	}
	write(t, packaged, Prefix+"amd64", "p-amd")
	if got := names(); got != "htc-zygote_1.0.0-1_amd64.deb" {
		t.Errorf("packaged: %q", got)
	}
	write(t, configured, Prefix+"arm64", "c-arm")
	if got := names(); got != "" {
		t.Errorf("configured, with no packages: %q", got)
	}
	for _, name := range []string{"htc-zygote-2.0.0-1.x86_64.rpm", "htc-zygote_2.0.0-1_arm64.deb", "htc-zygote-2.0.0-1.aarch64.rpm",
		"htc-zygote_2.0.0-1_amd64.deb", "README", "htc-fleetd-2.0.0-1.x86_64.rpm"} {
		put(configured, name)
	}
	want := "htc-zygote_2.0.0-1_amd64.deb htc-zygote_2.0.0-1_arm64.deb htc-zygote-2.0.0-1.x86_64.rpm htc-zygote-2.0.0-1.aarch64.rpm"
	if got := names(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// A file that changes is hashed again.
	p := filepath.Join(configured, PackagesDir, "htc-zygote_2.0.0-1_amd64.deb")
	if err := os.WriteFile(p, []byte("changed, and longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	all, _ := s.Packages()
	if all[0].SHA256 != sum("changed, and longer") {
		t.Errorf("after a change: %+v", all[0])
	}
	write(t, filepath.Join(configured, PackagesDir), "htc-zygote_2.0.0-1_amd64.deb", "pkg htc-zygote_2.0.0-1_amd64.deb")

	// Two of a kind are ambiguous, so neither is offered.
	put(configured, "htc-zygote_1.9.0-1_amd64.deb")
	all, err := s.Packages()
	if err == nil || !strings.Contains(err.Error(), "more than one deb package for amd64") || len(all) != 3 {
		t.Errorf("%d packages, %v", len(all), err)
	}
	if err := os.Remove(filepath.Join(configured, PackagesDir, "htc-zygote_1.9.0-1_amd64.deb")); err != nil {
		t.Fatal(err)
	}
	// Something that is not a file is refused.
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p, 0o750); err != nil {
		t.Fatal(err)
	}
	if all, err := s.Packages(); err == nil || !strings.Contains(err.Error(), "not a regular file") || len(all) != 3 {
		t.Errorf("%d packages, %v", len(all), err)
	}
}

func TestPackageContentType(t *testing.T) {
	if got := ParsePackageName("htc-zygote_1.0.0-1_amd64.deb").ContentType(); got != "application/vnd.debian.binary-package" {
		t.Error(got)
	}
	if got := ParsePackageName("htc-zygote-1.0.0-1.x86_64.rpm").ContentType(); got != "application/x-rpm" {
		t.Error(got)
	}
}
