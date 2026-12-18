package pkgrepo

import (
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
	packages := read(t, x.Dir, DebDir, "Packages")
	if !strings.Contains(packages, "Package: htc-zygote\n") || !strings.Contains(packages, "Filename: ./htc-zygote_1.2.3-1_amd64.deb\n") {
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
