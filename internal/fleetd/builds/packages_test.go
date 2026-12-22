package builds

import (
	"crypto/mldsa"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/release"
)

// The names that hosts look for in the list of an update are those that the
// service reads.
func TestLinuxPackageNames(t *testing.T) {
	for _, format := range []string{Deb, RPM} {
		for _, arch := range []string{"amd64", "arm64"} {
			name := release.LinuxPackage(format, "v1.2.3-rc.4", arch)
			if p := ParsePackageName(name); p == nil || p.Format != format || p.Arch != arch || p.Version != "1.2.3-0.rc.4" {
				t.Errorf("%s: %+v", name, p)
			}
		}
	}
}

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

// signedUpdate writes an update of version for the builds in dir.
func signedUpdate(t *testing.T, key *mldsa.PrivateKey, dir, version string) {
	t.Helper()
	builds := map[string]string{}
	for _, arch := range Arches {
		if data, err := os.ReadFile(filepath.Join(dir, Prefix+arch)); err == nil { //nolint:gosec // the test's own directory
			builds["linux/"+arch] = sum(string(data))
		}
	}
	e, err := release.SignUpdate(&release.Update{Format: release.Format, Version: version, Builds: builds}, key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, UpdateFile, string(b))
}

func TestPackageVersion(t *testing.T) {
	cases := map[string]string{
		"v1.2.3":                  "1.2.3-1",
		"v1.2.3-rc1":              "1.2.3-0.rc1",
		"v1.2.3-5-gabc1234-dirty": "1.2.3-0.5.gabc1234.dirty",
		"abc1234":                 "0.0.0-0.abc1234",
		"abc1234-dirty":           "0.0.0-0.abc1234.dirty",
	}
	for describe, want := range cases {
		if got := PackageVersion(describe); got != want {
			t.Errorf("%s: %s, want %s", describe, got, want)
		}
	}
	// What the packages are built with says the same.
	script := filepath.Join("..", "..", "..", "packaging", "version.sh")
	for describe := range cases {
		out, err := exec.CommandContext(t.Context(), "sh", script, describe).Output() //nolint:gosec // the repository's own script
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Replace(strings.TrimSpace(string(out)), " ", "-", 1); got != PackageVersion(describe) {
			t.Errorf("%s: version.sh says %s, PackageVersion %s", describe, got, PackageVersion(describe))
		}
	}
}

func TestPackages(t *testing.T) {
	pub, key := newKey(t)
	trusted := []*mldsa.PublicKey{pub}
	configured, packaged := t.TempDir(), t.TempDir()
	s := newSet(map[string][]byte{Prefix + "amd64": []byte("e-amd")}, configured, packaged)
	offered := func() ([]*Package, error) { return s.Packages(trusted) }
	names := func() string {
		t.Helper()
		all, err := offered()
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
	// Without an update, the version of the builds is not known.
	if all, err := offered(); len(all) != 0 || err == nil || !strings.Contains(err.Error(), "without an update") {
		t.Errorf("without an update: %v %v", all, err)
	}
	signedUpdate(t, key, packaged, "v1.0.0")
	if got := names(); got != "htc-zygote_1.0.0-1_amd64.deb" {
		t.Errorf("packaged: %q", got)
	}
	// An update signed by another key does not count.
	if all, err := s.Packages(nil); len(all) != 0 || err == nil {
		t.Errorf("untrusted: %v %v", all, err)
	}
	write(t, configured, Prefix+"arm64", "c-arm")
	signedUpdate(t, key, configured, "v2.0.0-rc1")
	if got := names(); got != "" {
		t.Errorf("configured, with no packages: %q", got)
	}
	for _, name := range []string{"htc-zygote-2.0.0-0.rc1.x86_64.rpm", "htc-zygote_2.0.0-0.rc1_arm64.deb", "htc-zygote-2.0.0-0.rc1.aarch64.rpm",
		"htc-zygote_2.0.0-0.rc1_amd64.deb", "README", "htc-fleetd-2.0.0-0.rc1.x86_64.rpm"} {
		put(configured, name)
	}
	want := "htc-zygote_2.0.0-0.rc1_amd64.deb htc-zygote_2.0.0-0.rc1_arm64.deb htc-zygote-2.0.0-0.rc1.x86_64.rpm htc-zygote-2.0.0-0.rc1.aarch64.rpm"
	if got := names(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// A file that changes is hashed again.
	p := filepath.Join(configured, PackagesDir, "htc-zygote_2.0.0-0.rc1_amd64.deb")
	if err := os.WriteFile(p, []byte("changed, and longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	all, _ := offered()
	if all[0].SHA256 != sum("changed, and longer") {
		t.Errorf("after a change: %+v", all[0])
	}
	write(t, filepath.Join(configured, PackagesDir), "htc-zygote_2.0.0-0.rc1_amd64.deb", "pkg htc-zygote_2.0.0-0.rc1_amd64.deb")

	// A package of another version than the builds is left out, and said so.
	put(configured, "htc-zygote_1.9.0-1_amd64.deb")
	all, err := offered()
	if err == nil || !strings.Contains(err.Error(), "htc-zygote_1.9.0-1_amd64.deb is not offered: it is not of version 2.0.0-0.rc1") || len(all) != 4 {
		t.Errorf("%d packages, %v", len(all), err)
	}
}

// A symbolic link is refused, also to a package that would be offered, and so
// is anything else that is not a file.
func TestPackagesRefuseLinks(t *testing.T) {
	pub, key := newKey(t)
	dir := t.TempDir()
	s := newSet(nil, dir)
	write(t, dir, Prefix+"amd64", "amd")
	signedUpdate(t, key, dir, "v1.0.0")
	if err := os.Mkdir(filepath.Join(dir, PackagesDir), 0o750); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, PackagesDir), "htc-zygote-1.0.0-1.x86_64.rpm", "rpm")
	p := filepath.Join(dir, PackagesDir, "htc-zygote_1.0.0-1_amd64.deb")
	// The package was offered, and its sum is known. A link to a file that
	// looks the same in size and time takes its place.
	write(t, filepath.Dir(p), filepath.Base(p), "deb")
	if all, err := s.Packages([]*mldsa.PublicKey{pub}); err != nil || len(all) != 2 {
		t.Fatalf("%v, %v", all, err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, "elsewhere.deb", "bad")
	if err := os.Chtimes(filepath.Join(dir, "elsewhere.deb"), fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "elsewhere.deb"), p); err != nil {
		t.Fatal(err)
	}
	all, err := s.Packages([]*mldsa.PublicKey{pub})
	if err == nil || !strings.Contains(err.Error(), "not a regular file") || len(all) != 1 || all[0].Format != RPM {
		t.Errorf("a link: %v, %v", all, err)
	}
	if f, err := openRegular(p); err == nil {
		_ = f.Close()
		t.Error("the link was opened")
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p, 0o750); err != nil {
		t.Fatal(err)
	}
	if all, err := s.Packages([]*mldsa.PublicKey{pub}); err == nil || !strings.Contains(err.Error(), "not a regular file") || len(all) != 1 {
		t.Errorf("a directory: %v, %v", all, err)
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

// With a signed package list in update.json, only the packages that it lists,
// with the sums it gives, are offered.
func TestPackagesListedInUpdate(t *testing.T) {
	pub, key := newKey(t)
	dir := t.TempDir()
	write(t, dir, Prefix+"amd64", "amd")
	if err := os.MkdirAll(filepath.Join(dir, PackagesDir), 0o750); err != nil {
		t.Fatal(err)
	}
	pkgs := filepath.Join(dir, PackagesDir)
	write(t, pkgs, "htc-zygote_1.2.3-1_amd64.deb", "deb")
	write(t, pkgs, "htc-zygote-1.2.3-1.x86_64.rpm", "rpm, as signed")
	write(t, pkgs, "htc-zygote-1.2.3-1.aarch64.rpm", "not listed")
	u := &release.Update{Format: release.Format, Version: "v1.2.3", Builds: map[string]string{"linux/amd64": sum("amd")}}
	f, err := release.SignUpdateFile(u, map[string]string{
		"htc-zygote_1.2.3-1_amd64.deb":  sum("deb"),
		"htc-zygote-1.2.3-1.x86_64.rpm": sum("rpm, before it was signed"),
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, UpdateFile, string(b))
	s := newSet(nil, dir)
	got, err := s.Packages([]*mldsa.PublicKey{pub})
	if len(got) != 1 || got[0].Name != "htc-zygote_1.2.3-1_amd64.deb" {
		t.Errorf("offered %v", got)
	}
	for _, want := range []string{"htc-zygote-1.2.3-1.aarch64.rpm is not offered: update.json does not list it",
		"htc-zygote-1.2.3-1.x86_64.rpm is not offered: its SHA-256 is not the one that update.json lists"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q in %v", want, err)
		}
	}
	up, err := s.Update([]*mldsa.PublicKey{pub})
	if err != nil || len(up.Packages) != 2 || up.Envelope.Digest() != f.Digest() {
		t.Errorf("update: %+v, %v", up, err)
	}
	// The envelope that hosts are sent is the update alone.
	if bytes, err := json.Marshal(up.Envelope); err != nil || strings.Contains(string(bytes), "packages") {
		t.Errorf("envelope: %s, %v", bytes, err)
	}
}
