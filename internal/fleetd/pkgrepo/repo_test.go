package pkgrepo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"

	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
)

func source(name string, body []byte) Source {
	sum := sha256.Sum256(body)
	return Source{Name: name, SHA256: hex.EncodeToString(sum[:]), Open: func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}}
}

// listing names the packages in dir, as the fake tools write it.
func listing(t *testing.T, dir, suffix string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), suffix) {
			names = append(names, e.Name())
		}
	}
	return strings.Join(names, "\n") + "\n"
}

// fakeRepo has tools that write the names of the packages as the indexes.
// A package that says "corrupt" cannot be read; one that says "unindexable"
// can, but createrepo_c fails at it, and apt-ftparchive leaves it out.
func fakeRepo(t *testing.T) *Repo {
	unindexable := func(dir, name string) bool {
		return strings.HasPrefix(read(t, dir, strings.TrimSpace(name)), "unindexable")
	}
	return &Repo{
		Dir: t.TempDir(),
		Key: newTestKey(t),
		CreateRepo: func(_ context.Context, dir string) error {
			for name := range strings.Lines(listing(t, dir, ".rpm")) {
				if unindexable(dir, name) {
					return errors.New("createrepo_c: cannot read " + name)
				}
			}
			if err := os.Mkdir(filepath.Join(dir, "repodata"), 0o750); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "repodata", "repomd.xml"), []byte(listing(t, dir, ".rpm")), 0o600)
		},
		FTPArchive: func(_ context.Context, dir string) error {
			var packages strings.Builder
			for name := range strings.Lines(listing(t, dir, ".deb")) {
				if !unindexable(dir, name) {
					packages.WriteString("Package: htc-zygote\nFilename: ./" + name + "\n")
				}
			}
			return errors.Join(os.WriteFile(filepath.Join(dir, "Packages"), []byte(packages.String()), 0o600),
				os.WriteFile(filepath.Join(dir, "Release"), []byte("Origin: htc-fleet\n"+listing(t, dir, ".deb")), 0o600))
		},
		Check: func(path, _ string) error {
			if strings.HasPrefix(read(t, path), "corrupt") {
				return errors.New("corrupt")
			}
			return nil
		},
	}
}

func read(t *testing.T, path ...string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(path...)) //nolint:gosec // the test names it
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func keyring(t *testing.T, k *Key) openpgp.EntityList {
	t.Helper()
	list, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(k.Public()))
	if err != nil {
		t.Fatal(err)
	}
	return list
}

const (
	deb1 = "htc-zygote_1.0.0-1_amd64.deb"
	rpm1 = "htc-zygote-1.0.0-1.x86_64.rpm"
	deb2 = "htc-zygote_1.1.0-1_amd64.deb"
	rpm2 = "htc-zygote-1.1.0-1.x86_64.rpm"
)

func TestBuildGathersEveryVersion(t *testing.T) {
	r := fakeRepo(t)
	ctx := t.Context()
	x, err := r.Build(ctx, []Source{source(deb1, []byte("deb 1")), source(rpm1, []byte("rpm 1"))})
	if err != nil {
		t.Fatal(err)
	}
	if !x.RPM || !x.Deb || !x.Current[deb1] || !x.Current[rpm1] || x.Packages != 2 || x.GPGCheck {
		t.Fatalf("index %+v", x)
	}
	if got := read(t, x.Dir, RPMDir, rpm1); got != "rpm 1" {
		t.Errorf("rpm: %q", got)
	}
	first := x.Dir

	x, err = r.Build(ctx, []Source{source(deb2, []byte("deb 2")), source(rpm2, []byte("rpm 2"))})
	if err != nil {
		t.Fatal(err)
	}
	if x.Packages != 4 || x.Current[deb1] || !x.Current[deb2] {
		t.Errorf("index %+v", x)
	}
	if got := read(t, x.Dir, RPMDir, "repodata", "repomd.xml"); got != rpm1+"\n"+rpm2+"\n" {
		t.Errorf("repomd.xml: %q", got)
	}
	if got := read(t, x.Dir, DebDir, "Release"); got != "Origin: htc-fleet\n"+deb1+"\n"+deb2+"\n" {
		t.Errorf("Release: %q", got)
	}
	if got := read(t, r.Dir, packagesDir, deb1); got != "deb 1" {
		t.Errorf("the first package: %q", got)
	}
	// The link names the new index, and the old one is gone.
	if link, err := os.Readlink(filepath.Join(r.Dir, currentLink)); err != nil || link != filepath.Base(x.Dir) {
		t.Errorf("current: %q, %v", link, err)
	}
	if _, err := os.Stat(first); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the index before: %v", err)
	}
	if !x.Offers(builds.Deb, []string{deb2}) || x.Offers(builds.Deb, []string{deb2, deb1}) || x.Offers(builds.RPM, nil) {
		t.Error("Offers")
	}
}

func TestBuildNeverReplacesAPackage(t *testing.T) {
	r := fakeRepo(t)
	ctx := t.Context()
	if _, err := r.Build(ctx, []Source{source(deb1, []byte("deb 1")), source(rpm1, []byte("rpm 1"))}); err != nil {
		t.Fatal(err)
	}
	// The same again is no change.
	x, err := r.Build(ctx, []Source{source(deb1, []byte("deb 1")), source(rpm1, []byte("rpm 1"))})
	if err != nil || !x.Current[deb1] || !x.Current[rpm1] {
		t.Fatalf("again: %+v, %v", x, err)
	}
	x, err = r.Build(ctx, []Source{source(deb1, []byte("deb 1, rebuilt")), source(rpm1, []byte("rpm 1"))})
	if err == nil || !strings.Contains(err.Error(), deb1+" is refused: the repository holds another package of that name, which is kept") {
		t.Errorf("err %v", err)
	}
	if x == nil || x.Current[deb1] || !x.Current[rpm1] || x.Offers(builds.Deb, []string{deb1}) || !x.Offers(builds.RPM, []string{rpm1}) {
		t.Fatalf("index %+v", x)
	}
	if got := read(t, r.Dir, packagesDir, deb1); got != "deb 1" {
		t.Errorf("the package was replaced: %q", got)
	}
	if got := read(t, x.Dir, DebDir, deb1); got != "deb 1" {
		t.Errorf("the index has %q", got)
	}
	// Nor is a link in its place followed or served.
	if err := os.Symlink("/etc/passwd", filepath.Join(r.Dir, packagesDir, deb2)); err != nil {
		t.Fatal(err)
	}
	x, err = r.Build(ctx, []Source{source(deb2, []byte("deb 2"))})
	if err == nil || !strings.Contains(err.Error(), deb2+" is refused") {
		t.Errorf("err %v", err)
	}
	if _, err := os.Lstat(filepath.Join(x.Dir, DebDir, deb2)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the link is in the index: %v", err)
	}
	// Even to a file of the same contents.
	same := filepath.Join(t.TempDir(), deb2)
	if err := os.WriteFile(same, []byte("deb 2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(r.Dir, packagesDir, deb2)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(same, filepath.Join(r.Dir, packagesDir, deb2)); err != nil {
		t.Fatal(err)
	}
	if _, err = r.Build(ctx, []Source{source(deb2, []byte("deb 2"))}); err == nil || !strings.Contains(err.Error(), deb2+" is refused") {
		t.Errorf("a link to the same contents: err %v", err)
	}
	// A package that changes while it is copied is not kept.
	src := source(rpm2, []byte("rpm 2"))
	src.SHA256 = strings.Repeat("0", 64)
	if _, err := r.Build(ctx, []Source{src}); err == nil || !strings.Contains(err.Error(), "changed while it was copied") {
		t.Errorf("err %v", err)
	}
	if _, err := os.Lstat(filepath.Join(r.Dir, packagesDir, rpm2)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the changed package is kept: %v", err)
	}
	if _, err := r.Build(ctx, []Source{source("../htc-zygote_1.0.0-1_amd64.deb", nil)}); err == nil {
		t.Error("a name with a directory is taken")
	}
}

// A package of the same name that another writes into the pool while one is
// copied is kept, and the copy refused.
func TestBuildKeepsAPackageWrittenMeanwhile(t *testing.T) {
	r := fakeRepo(t)
	if err := os.MkdirAll(filepath.Join(r.Dir, packagesDir), 0o750); err != nil {
		t.Fatal(err)
	}
	src := source(deb1, []byte("deb 1"))
	open := src.Open
	src.Open = func() (io.ReadCloser, error) {
		if err := os.WriteFile(filepath.Join(r.Dir, packagesDir, deb1), []byte("another"), 0o600); err != nil {
			return nil, err
		}
		return open()
	}
	if _, err := r.Build(t.Context(), []Source{src}); err == nil || !strings.Contains(err.Error(), deb1+" is refused") {
		t.Errorf("err %v", err)
	}
	if got := read(t, r.Dir, packagesDir, deb1); got != "another" {
		t.Errorf("the package was replaced: %q", got)
	}
}

// One process at a time uses a repository.
func TestLock(t *testing.T) {
	r := fakeRepo(t)
	unlock, err := r.Lock()
	if err != nil {
		t.Fatal(err)
	}
	other := &Repo{Dir: r.Dir}
	if _, err := other.Lock(); !errors.Is(err, ErrLocked) {
		t.Errorf("locked twice: %v", err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	unlock, err = other.Lock()
	if err != nil {
		t.Fatalf("after unlock: %v", err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	// The lock file is not taken for a leftover.
	if _, err := r.Build(t.Context(), []Source{source(deb1, []byte("deb 1"))}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(r.Dir, lockFileName)); err != nil {
		t.Errorf("the lock file: %v", err)
	}
}

func TestBuildRemovesLeftovers(t *testing.T) {
	r := fakeRepo(t)
	for _, d := range []string{packagesDir, indexPrefix + "cut-short", tmpPrefix + "x"} {
		if err := os.MkdirAll(filepath.Join(r.Dir, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(r.Dir, packagesDir, tmpPrefix+"123"), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	x, err := r.Build(t.Context(), []Source{source(deb1, []byte("deb 1"))})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{currentLink, filepath.Base(x.Dir), packagesDir}; !slices.Equal(names, want) {
		t.Errorf("%v, want %v", names, want)
	}
	if got := listing(t, filepath.Join(r.Dir, packagesDir), ""); got != deb1+"\n" {
		t.Errorf("pool: %q", got)
	}
}

func TestBuildWithoutCurrentPackages(t *testing.T) {
	r := fakeRepo(t)
	if _, err := r.Build(t.Context(), []Source{source(deb1, []byte("deb 1"))}); err != nil {
		t.Fatal(err)
	}
	before := listing(t, r.Dir, "")
	x, err := r.Build(t.Context(), nil)
	if x != nil || err == nil {
		t.Fatalf("index %v, error %v", x, err)
	}
	if after := listing(t, r.Dir, ""); after != before {
		t.Errorf("built %q, was %q", after, before)
	}
}

func TestBuildSigns(t *testing.T) {
	r := fakeRepo(t)
	x, err := r.Build(t.Context(), []Source{source(deb1, []byte("deb 1")), source(rpm1, []byte("rpm 1"))})
	if err != nil {
		t.Fatal(err)
	}
	keys := keyring(t, r.Key)
	check := func(data, sig string) error {
		_, err := openpgp.CheckArmoredDetachedSignature(keys, strings.NewReader(data), strings.NewReader(sig), nil)
		return err
	}
	repomd := read(t, x.Dir, RPMDir, "repodata", "repomd.xml")
	if err := check(repomd, read(t, x.Dir, RPMDir, "repodata", "repomd.xml.asc")); err != nil {
		t.Errorf("repomd.xml.asc: %v", err)
	}
	if err := check(repomd+" ", read(t, x.Dir, RPMDir, "repodata", "repomd.xml.asc")); err == nil {
		t.Error("repomd.xml.asc holds for other metadata")
	}
	release := read(t, x.Dir, DebDir, "Release")
	if err := check(release, read(t, x.Dir, DebDir, "Release.gpg")); err != nil {
		t.Errorf("Release.gpg: %v", err)
	}
	b, _ := clearsign.Decode([]byte(read(t, x.Dir, DebDir, "InRelease")))
	if b == nil {
		t.Fatal("InRelease is not signed in the clear")
	}
	if _, err := b.VerifySignature(keys, nil); err != nil {
		t.Errorf("InRelease: %v", err)
	}
	if string(b.Plaintext) != release {
		t.Errorf("InRelease holds %q", b.Plaintext)
	}
}

func TestBuildWithoutTools(t *testing.T) {
	r := fakeRepo(t)
	r.CreateRepo = nil
	pkgs := []Source{source(deb1, []byte("deb 1")), source(rpm1, []byte("rpm 1"))}
	x, err := r.Build(t.Context(), pkgs)
	if err != nil || x.RPM || !x.Deb || x.Offers(builds.RPM, []string{rpm1}) {
		t.Fatalf("index %+v, %v", x, err)
	}
	if _, err := os.Stat(filepath.Join(x.Dir, RPMDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("rpm: %v", err)
	}
	r.FTPArchive = nil
	if x, err := r.Build(t.Context(), pkgs); x != nil || err != nil {
		t.Errorf("no tools: %+v, %v", x, err)
	}
	// A package that the tool left out keeps the index from being used.
	r = fakeRepo(t)
	r.FTPArchive = func(_ context.Context, dir string) error {
		return errors.Join(os.WriteFile(filepath.Join(dir, "Packages"), nil, 0o600), os.WriteFile(filepath.Join(dir, "Release"), nil, 0o600))
	}
	x, err = r.Build(t.Context(), pkgs)
	if err == nil || !strings.Contains(err.Error(), "the Packages index leaves out "+deb1) || x.Deb {
		t.Errorf("index %+v, %v", x, err)
	}
	// What failed is said, and the rest is served.
	r = fakeRepo(t)
	r.FTPArchive = func(context.Context, string) error { return errors.New("broken") }
	x, err = r.Build(t.Context(), pkgs)
	if err == nil || !strings.Contains(err.Error(), "the apt repository: broken") || x == nil || x.Deb || !x.RPM {
		t.Errorf("index %+v, %v", x, err)
	}
}

// After a rollback, the indexes hold no version newer than the one that the
// service offers, so that machines are not upgraded past it.
func TestBuildAfterARollback(t *testing.T) {
	r := fakeRepo(t)
	ctx := t.Context()
	v1 := []Source{source(deb1, []byte("deb 1")), source(rpm1, []byte("rpm 1"))}
	if _, err := r.Build(ctx, v1); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Build(ctx, []Source{source(deb2, []byte("deb 2")), source(rpm2, []byte("rpm 2"))}); err != nil {
		t.Fatal(err)
	}
	x, err := r.Build(ctx, v1)
	if err != nil || !x.Offers(builds.Deb, []string{deb1}) || !x.Offers(builds.RPM, []string{rpm1}) || x.Packages != 4 {
		t.Fatalf("index %+v, %v", x, err)
	}
	if got := read(t, x.Dir, RPMDir, "repodata", "repomd.xml"); got != rpm1+"\n" {
		t.Errorf("repomd.xml: %q", got)
	}
	if got := read(t, x.Dir, DebDir, "Packages"); strings.Contains(got, deb2) {
		t.Errorf("Packages: %q", got)
	}
	for _, f := range []string{filepath.Join(RPMDir, rpm2), filepath.Join(DebDir, deb2)} {
		if _, err := os.Lstat(filepath.Join(x.Dir, f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is served: %v", f, err)
		}
	}
	// The newer packages are kept, for when the service offers them again.
	if got := read(t, r.Dir, packagesDir, deb2); got != "deb 2" {
		t.Errorf("deb 2: %q", got)
	}
	// Newer as dpkg has it, though not as rpm does.
	const rc, dev = "htc-zygote_1.2.3-0.rc1_amd64.deb", "htc-zygote_1.2.3-0.4.gabc1234_amd64.deb"
	if _, err := r.Build(ctx, []Source{source(rc, []byte("rc"))}); err != nil {
		t.Fatal(err)
	}
	if x, err = r.Build(ctx, []Source{source(dev, []byte("dev"))}); err != nil || !x.Offers(builds.Deb, []string{dev}) {
		t.Fatalf("index %+v, %v", x, err)
	}
	if got := read(t, x.Dir, DebDir, "Packages"); strings.Contains(got, rc) {
		t.Errorf("Packages: %q", got)
	}
}

// A package of an earlier version that cannot be read, or indexed, is left
// out with a warning, and the rest is served; one of the version offered
// keeps its format from being offered.
func TestBuildLeavesOutWhatCannotBeRead(t *testing.T) {
	const deb0, rpm0 = "htc-zygote_0.9.0-1_amd64.deb", "htc-zygote-0.9.0-1.x86_64.rpm"
	const debU, rpmU = "htc-zygote_0.8.0-1_amd64.deb", "htc-zygote-0.8.0-1.x86_64.rpm"
	r := fakeRepo(t)
	var logs bytes.Buffer
	r.Log = slog.New(slog.NewTextHandler(&logs, nil))
	ctx := t.Context()
	if _, err := r.Build(ctx, []Source{source(deb0, []byte("corrupt")), source(rpm0, []byte("corrupt"))}); err == nil {
		t.Fatal("the corrupt packages are taken")
	}
	if _, err := r.Build(ctx, []Source{source(debU, []byte("unindexable")), source(rpmU, []byte("unindexable"))}); err == nil {
		t.Fatal("the packages that cannot be indexed are taken")
	}
	x, err := r.Build(ctx, []Source{source(deb1, []byte("deb 1")), source(rpm1, []byte("rpm 1"))})
	if err != nil || !x.Offers(builds.Deb, []string{deb1}) || !x.Offers(builds.RPM, []string{rpm1}) {
		t.Fatalf("index %+v, %v", x, err)
	}
	if got := read(t, x.Dir, RPMDir, "repodata", "repomd.xml"); got != rpm1+"\n" {
		t.Errorf("repomd.xml: %q", got)
	}
	if got := read(t, x.Dir, DebDir, "Packages"); !strings.Contains(got, "Filename: ./"+deb1+"\n") || strings.Count(got, "Filename:") != 1 {
		t.Errorf("Packages: %q", got)
	}
	for _, want := range []string{"cannot be read, and is left out of the index", deb0, rpm0,
		"the index of every version cannot be written", "createrepo_c: cannot read " + rpmU,
		"the Packages index leaves out packages that apt-ftparchive cannot read", debU} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the log has no %q:\n%s", want, logs.String())
		}
	}
	// Of the version offered, the format is not, though its index holds
	// the earlier versions.
	r = fakeRepo(t)
	if _, err := r.Build(ctx, []Source{source(rpm0, []byte("rpm 0"))}); err != nil {
		t.Fatal(err)
	}
	x, err = r.Build(ctx, []Source{source(deb1, []byte("deb 1")), source(rpm1, []byte("corrupt"))})
	if err == nil || !strings.Contains(err.Error(), rpm1+" cannot be indexed: corrupt") || !x.RPM || x.Offers(builds.RPM, []string{rpm1}) || !x.Offers(builds.Deb, []string{deb1}) {
		t.Errorf("index %+v, %v", x, err)
	}
	x, err = r.Build(ctx, []Source{source(deb2, []byte("unindexable")), source(rpm2, []byte("unindexable"))})
	if err == nil || x.Offers(builds.RPM, []string{rpm2}) || x.Offers(builds.Deb, []string{deb2}) {
		t.Errorf("index %+v, %v", x, err)
	}
}

func TestGPGCheck(t *testing.T) {
	signed, unsigned := testdata(t, "signed.rpm"), testdata(t, "unsigned.rpm")
	const arm = "htc-zygote-1.0.0-1.aarch64.rpm"
	for name, c := range map[string]struct {
		pkgs   []Source
		noKey  bool
		want   bool
		errSub string
		warn   bool // that no release key verifies a signature
	}{
		"signed":               {pkgs: []Source{source(rpm1, signed), source(arm, signed), source(deb1, []byte("deb"))}, want: true},
		"unsigned":             {pkgs: []Source{source(rpm1, unsigned), source(arm, unsigned)}},
		"some":                 {pkgs: []Source{source(rpm1, signed), source(arm, unsigned)}, errSub: "Not signed: " + arm},
		"no release key":       {pkgs: []Source{source(rpm1, signed)}, noKey: true},
		"by another key":       {pkgs: []Source{source(rpm1, testdata(t, "other.rpm"))}, warn: true},
		"only debs are new":    {pkgs: []Source{source(deb1, []byte("deb"))}},
		"not an RPM after all": {pkgs: []Source{source(rpm1, []byte("rpm"))}, errSub: "reading the RPM"},
	} {
		r := fakeRepo(t)
		var logs bytes.Buffer
		r.Log = slog.New(slog.NewTextHandler(&logs, nil))
		if !c.noKey {
			r.ReleaseKey = releaseKey(t)
		}
		if name == "only debs are new" {
			if _, err := r.Build(t.Context(), []Source{source(rpm2, signed)}); err != nil {
				t.Fatal(err)
			}
		}
		x, err := r.Build(t.Context(), c.pkgs)
		if x == nil || x.GPGCheck != c.want {
			t.Errorf("%s: %+v", name, x)
		}
		if c.errSub == "" && err != nil || c.errSub != "" && (err == nil || !strings.Contains(err.Error(), c.errSub)) {
			t.Errorf("%s: %v", name, err)
		}
		if warned := strings.Contains(logs.String(), "RPMs carry signatures that none of the release keys verifies"); warned != c.warn {
			t.Errorf("%s: the log:\n%s", name, logs.String())
		}
	}
}

func TestFiles(t *testing.T) {
	k := newTestKey(t)
	repo := string(DNFRepo("https://fleet.example.org", "fleet.example.org", false))
	if want := "[htc-fleet]\nname=htc-zygote from fleet.example.org\nbaseurl=https://fleet.example.org/repo/rpm/\nenabled=1\n" +
		"repo_gpgcheck=1\ngpgcheck=0\ngpgkey=https://fleet.example.org/repo/htc-fleet-repository.asc\n"; repo != want {
		t.Errorf("repo file:\n%s", repo)
	}
	repo = string(DNFRepo("https://fleet.example.org", "fleet.example.org", true))
	if !strings.Contains(repo, "\ngpgcheck=1\ngpgkey=https://fleet.example.org/repo/htc-fleet-repository.asc https://fleet.example.org/repo/htc-fleet-packages.asc\n") {
		t.Errorf("repo file:\n%s", repo)
	}
	sources := string(AptSources("https://fleet.example.org", "fleet.example.org", k.Public()))
	if !strings.HasPrefix(sources, "# htc-zygote from fleet.example.org\nTypes: deb\nURIs: https://fleet.example.org/repo/deb/\nSuites: ./\nSigned-By:\n -----BEGIN PGP PUBLIC KEY BLOCK-----\n .\n") ||
		!strings.HasSuffix(sources, "\n -----END PGP PUBLIC KEY BLOCK-----\n") {
		t.Errorf("sources:\n%s", sources)
	}
	// Taken back out of the field, the key is the key.
	var key strings.Builder
	for line := range strings.Lines(sources) {
		if l, ok := strings.CutPrefix(line, " "); ok {
			if l == ".\n" {
				l = "\n"
			}
			key.WriteString(l)
		}
	}
	list, err := openpgp.ReadArmoredKeyRing(strings.NewReader(key.String()))
	if err != nil || len(list) != 1 || list[0].PrimaryKey.KeyId != k.Entity().PrimaryKey.KeyId {
		t.Errorf("the key in Signed-By: %v", err)
	}
}
