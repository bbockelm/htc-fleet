package pkgrepo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// With the real tools, where they are installed: the image's tests run them
// in CI.
func TestBuildWithTools(t *testing.T) {
	createRepo, ftpArchive, missing := Tools()
	if len(missing) > 0 {
		t.Skipf("%s not installed", strings.Join(missing, " and "))
	}
	r := &Repo{Dir: t.TempDir(), Key: newTestKey(t), ReleaseKey: releaseKey(t), CreateRepo: createRepo, FTPArchive: ftpArchive}
	// Packages of earlier versions, damaged, are left out; one of a later
	// version is too.
	if err := os.MkdirAll(filepath.Join(r.Dir, packagesDir), 0o750); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"htc-zygote_1.0.0-1_amd64.deb":  testdata(t, "test.deb")[:len(testdata(t, "test.deb"))/2],
		"htc-zygote-1.0.0-1.x86_64.rpm": testdata(t, "signed.rpm")[:rpmLeadSize+200],
		"htc-zygote_1.1.0-1_amd64.deb":  []byte("!<arch>\n"),
		"htc-zygote_2.0.0-1_amd64.deb":  testdata(t, "test.deb"),
		"htc-zygote-2.0.0-1.x86_64.rpm": testdata(t, "signed.rpm"),
	} {
		if err := os.WriteFile(filepath.Join(r.Dir, packagesDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	x, err := r.Build(t.Context(), []Source{
		source("htc-zygote_1.2.3-1_amd64.deb", testdata(t, "test.deb")),
		source("htc-zygote-1.2.3-1.x86_64.rpm", testdata(t, "signed.rpm")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !x.RPM || !x.Deb || !x.GPGCheck {
		t.Fatalf("index %+v", x)
	}
	if got := read(t, x.Dir, RPMDir, "repodata", "repomd.xml"); !strings.Contains(got, "primary") {
		t.Errorf("repomd.xml: %s", got)
	}
	if entries, err := os.ReadDir(filepath.Join(x.Dir, RPMDir)); err != nil || len(entries) != 2 {
		t.Errorf("the dnf repository holds %v, %v", entries, err)
	}
	packages := read(t, x.Dir, DebDir, "Packages")
	if !strings.Contains(packages, "Package: htc-zygote\n") || !strings.Contains(packages, "Filename: ./htc-zygote_1.2.3-1_amd64.deb\n") ||
		strings.Count(packages, "Filename: ") != 1 {
		t.Errorf("Packages: %s", packages)
	}
	release := read(t, x.Dir, DebDir, "Release")
	for _, want := range []string{"Origin: htc-fleet\n", " Packages\n", " Packages.gz\n", "SHA256:"} {
		if !strings.Contains(release, want) {
			t.Errorf("Release has no %q: %s", want, release)
		}
	}
	if strings.Contains(release, "InRelease") || strings.Contains(release, "Release.gpg") {
		t.Errorf("Release lists itself: %s", release)
	}
}
