package server

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"

	"github.com/htcondor/htc-fleet/internal/fleetd/pkgrepo"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/keys"
)

// fakeTools write, in place of createrepo_c and apt-ftparchive, the names of
// the packages they find.
func fakeTools() *repoTools {
	list := func(dir, suffix string) []byte {
		entries, _ := os.ReadDir(dir)
		var b bytes.Buffer
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), suffix) {
				b.WriteString(e.Name() + "\n")
			}
		}
		return b.Bytes()
	}
	return &repoTools{
		createRepo: func(_ context.Context, dir string) error {
			if err := os.Mkdir(filepath.Join(dir, "repodata"), 0o750); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "repodata", "repomd.xml"), list(dir, ".rpm"), 0o600)
		},
		ftpArchive: func(_ context.Context, dir string) error {
			var packages bytes.Buffer
			for name := range bytes.Lines(list(dir, ".deb")) {
				packages.WriteString("Filename: ./" + string(name))
			}
			return errors.Join(os.WriteFile(filepath.Join(dir, "Packages"), packages.Bytes(), 0o600),
				os.WriteFile(filepath.Join(dir, "Release"), append([]byte("Origin: htc-fleet\n"), list(dir, ".deb")...), 0o600))
		},
		check: func(string, string) error { return nil },
	}
}

func withRepository(f *fleet) { f.opts.tools = fakeTools() }

// repoKeyring is the repository key that the service serves.
func repoKeyring(t *testing.T, f *fleet) openpgp.EntityList {
	t.Helper()
	resp, body := fetch(t, f, "GET", "/repo/"+pkgrepo.KeyFile, "")
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/pgp-keys" {
		t.Fatalf("the key: %d %v", resp.StatusCode, resp.Header)
	}
	list, err := openpgp.ReadArmoredKeyRing(strings.NewReader(body))
	if err != nil || len(list) != 1 || list[0].PrivateKey != nil {
		t.Fatalf("the key: %v", err)
	}
	return list
}

func get200(t *testing.T, f *fleet, path string) string {
	t.Helper()
	resp, body := fetch(t, f, "GET", path, "")
	if resp.StatusCode != 200 {
		t.Fatalf("%s: %d %q", path, resp.StatusCode, body)
	}
	return body
}

func TestRepository(t *testing.T) {
	f, _, logs := packageFleet(t, withRepository)
	ring := repoKeyring(t, f)
	if uid := ring[0].PrimaryIdentity().Name; uid != "htc-fleet repository ("+strings.TrimPrefix(f.url, "http://")+")" {
		t.Errorf("user ID %q", uid)
	}

	repo := get200(t, f, "/repo/htc-fleet.repo")
	for _, want := range []string{"baseurl=" + f.url + "/repo/rpm/\n", "repo_gpgcheck=1\n", "gpgcheck=0\n",
		"gpgkey=" + f.url + "/repo/htc-fleet-repository.asc\n"} {
		if !strings.Contains(repo, want) {
			t.Errorf("the repo file has no %q:\n%s", want, repo)
		}
	}
	sources := get200(t, f, "/repo/htc-fleet.sources")
	if !strings.Contains(sources, "URIs: "+f.url+"/repo/deb/\nSuites: ./\nSigned-By:\n -----BEGIN PGP PUBLIC KEY BLOCK-----\n") {
		t.Errorf("sources:\n%s", sources)
	}
	// The RPMs are not signed, so the release's key is not offered.
	if resp, _ := fetch(t, f, "GET", "/repo/"+pkgrepo.ReleaseKeyFile, ""); resp.StatusCode != 404 {
		t.Errorf("the release key: %d", resp.StatusCode)
	}
	if !strings.Contains(logs.String(), "reading the RPM's lead") {
		t.Errorf("the test's RPMs, which are not RPMs, are not logged:\n%s", logs)
	}

	repomd := get200(t, f, "/repo/rpm/repodata/repomd.xml")
	if repomd != "htc-zygote-1.2.3-1.aarch64.rpm\nhtc-zygote-1.2.3-1.x86_64.rpm\n" {
		t.Errorf("repomd.xml: %q", repomd)
	}
	sig := get200(t, f, "/repo/rpm/repodata/repomd.xml.asc")
	if _, err := openpgp.CheckArmoredDetachedSignature(ring, strings.NewReader(repomd), strings.NewReader(sig), nil); err != nil {
		t.Errorf("repomd.xml.asc: %v", err)
	}
	release := get200(t, f, "/repo/deb/Release")
	if _, err := openpgp.CheckArmoredDetachedSignature(ring, strings.NewReader(release), strings.NewReader(get200(t, f, "/repo/deb/Release.gpg")), nil); err != nil {
		t.Errorf("Release.gpg: %v", err)
	}
	b, _ := clearsign.Decode([]byte(get200(t, f, "/repo/deb/InRelease")))
	if b == nil {
		t.Fatal("InRelease")
	}
	if _, err := b.VerifySignature(ring, nil); err != nil || string(b.Plaintext) != release {
		t.Errorf("InRelease: %v %q", err, b.Plaintext)
	}
	for _, name := range packageNames {
		dir := "deb"
		if strings.HasSuffix(name, ".rpm") {
			dir = "rpm"
		}
		resp, body := fetch(t, f, "GET", "/repo/"+dir+"/"+name, "")
		if resp.StatusCode != 200 || body != "package "+name {
			t.Errorf("%s: %d %q", name, resp.StatusCode, body)
		}
	}
	// Nothing else, and nothing outside.
	for _, p := range []string{"/repo/rpm/", "/repo/rpm/repodata", "/repo/rpm/../packages/" + packageNames[2], "/repo/rpm/%2e%2e/deb/Release",
		"/repo/rpm/..%2f..%2frepository.key", "/repo/deb/" + packageNames[2], "/repo/rpm/" + packageNames[0], "/repo/other",
		"/repo/deb/htc-zygote_1.2.2-1_amd64.deb", "/repo/packages/" + packageNames[0], "/repo/rpm//etc/passwd"} {
		if resp, body := fetch(t, f, "GET", p, ""); resp.StatusCode != 404 && resp.StatusCode != 301 && resp.StatusCode != 307 {
			t.Errorf("%s: %d %q", p, resp.StatusCode, body)
		}
	}
	if resp, _ := fetch(t, f, "POST", "/repo/htc-fleet.repo", ""); resp.StatusCode != 405 {
		t.Errorf("POST: %d", resp.StatusCode)
	}

	var s webSessionInfo
	f.owner().get("/session", &s)
	if s.Repository["deb"] != f.url+"/repo/htc-fleet.sources" || s.Repository["rpm"] != f.url+"/repo/htc-fleet.repo" || len(s.Packages) != 4 {
		t.Errorf("session: %+v", s)
	}
}

func TestReleaseKeys(t *testing.T) {
	f, _, _ := packageFleet(t)
	resp, body := fetch(t, f, "GET", releaseKeysPath, "")
	if resp.StatusCode != 200 || body != strings.Join(f.cfg.ReleaseKeys, "\n")+"\n" || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Errorf("%d %q %v", resp.StatusCode, body, resp.Header)
	}
	// Also without builds.
	none := newFleet(t)
	if _, body := fetch(t, none, "GET", releaseKeysPath, ""); body != none.cfg.ReleaseKeys[0]+"\n" {
		t.Errorf("%q", body)
	}
}

// The repository gathers every version that the service offered, keeps its
// key, and never replaces a package.
func TestRepositoryAcrossStarts(t *testing.T) {
	f, dir, logs := packageFleet(t, withRepository)
	before := repoKeyring(t, f)[0].PrimaryKey.Fingerprint
	keyFile := filepath.Join(f.cfg.DataDir, repoKeyFile)
	if fi, err := os.Stat(keyFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("without a database key, the key is in a file of its own: %v %v", fi, err)
	}
	f.stop()

	// The next version, and a deb of the last one built again.
	next := map[string]string{"htc-zygote_1.2.4-1_amd64.deb": "1.2.4 deb", "htc-zygote-1.2.4-1.x86_64.rpm": "1.2.4 rpm"}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, body := range next {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.putUpdate("v1.2.4", f.key)
	f.start()
	if after := repoKeyring(t, f)[0].PrimaryKey.Fingerprint; !bytes.Equal(after, before) {
		t.Error("the key changed")
	}
	if got := get200(t, f, "/repo/rpm/repodata/repomd.xml"); got != "htc-zygote-1.2.3-1.aarch64.rpm\nhtc-zygote-1.2.3-1.x86_64.rpm\nhtc-zygote-1.2.4-1.x86_64.rpm\n" {
		t.Errorf("repomd.xml: %q", got)
	}
	if got := get200(t, f, "/repo/deb/htc-zygote_1.2.3-1_arm64.deb"); got != "package htc-zygote_1.2.3-1_arm64.deb" {
		t.Errorf("the old deb: %q", got)
	}
	var s webSessionInfo
	f.owner().get("/session", &s)
	if len(s.Repository) != 2 {
		t.Errorf("session: %+v", s.Repository)
	}
	f.stop()

	// 1.2.4's deb, built again, differs: the first is kept, and the page
	// offers the plain download of the deb.
	if err := os.WriteFile(filepath.Join(dir, "htc-zygote_1.2.4-1_amd64.deb"), []byte("1.2.4 deb, again"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.start()
	if got := get200(t, f, "/repo/deb/htc-zygote_1.2.4-1_amd64.deb"); got != "1.2.4 deb" {
		t.Errorf("the deb was replaced: %q", got)
	}
	if !strings.Contains(logs.String(), "htc-zygote_1.2.4-1_amd64.deb is refused") {
		t.Errorf("not logged:\n%s", logs)
	}
	s = webSessionInfo{}
	f.owner().get("/session", &s)
	if s.Repository["deb"] != "" || s.Repository["rpm"] == "" || len(s.Packages) != 2 {
		t.Errorf("session: %+v", s)
	}
}

// With a database key, the repository's key is kept in the database; one in
// a file is taken in, and the file removed.
func TestRepositoryKeyInDatabase(t *testing.T) {
	f, _, _ := packageFleet(t, withRepository)
	before := repoKeyring(t, f)[0].PrimaryKey.Fingerprint
	f.stop()
	keyFile := filepath.Join(f.cfg.DataDir, repoKeyFile)
	withPoolTokens(f)
	f.start()
	if after := repoKeyring(t, f)[0].PrimaryKey.Fingerprint; !bytes.Equal(after, before) {
		t.Error("the key changed")
	}
	if _, err := os.Stat(keyFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file is left: %v", err)
	}
	db, err := sql.Open("sqlite", filepath.Join(f.cfg.DataDir, store.FileName))
	if err != nil {
		t.Fatal(err)
	}
	var data, dek []byte
	err = db.QueryRowContext(t.Context(), `SELECT data, data_dek FROM secrets WHERE name = ?`, repoKeyName).Scan(&data, &dek)
	if err := errors.Join(err, db.Close()); err != nil || len(dek) == 0 {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("PRIVATE KEY")) {
		t.Error("the key is in the clear")
	}
	f.stop()
	f.start()
	if after := repoKeyring(t, f)[0].PrimaryKey.Fingerprint; !bytes.Equal(after, before) {
		t.Error("the key changed")
	}
}

// RPMs that a release key signed are checked by dnf, with every release key.
func TestRepositoryGPGCheck(t *testing.T) {
	signed, err := os.ReadFile("../pkgrepo/testdata/signed.rpm")
	if err != nil {
		t.Fatal(err)
	}
	releaseKey, err := os.ReadFile("../pkgrepo/testdata/test-key.asc")
	if err != nil {
		t.Fatal(err)
	}
	f, _, _ := packageFleet(t, withRepository, func(f *fleet) {
		// The key that signed them is not the last.
		f.opts.releasePackageKeys = append([]keys.PackageKey{{Name: "htc-fleet-packages-0.asc", Armored: releaseKey}}, keys.PackageKeys()...)
		dir := filepath.Join(f.cfg.ZygoteDir, "packages")
		for _, name := range []string{"htc-zygote-1.2.3-1.x86_64.rpm", "htc-zygote-1.2.3-1.aarch64.rpm"} {
			if err := os.WriteFile(filepath.Join(dir, name), signed, 0o600); err != nil { //nolint:gosec // the test names it
				t.Fatal(err)
			}
		}
	})
	repo := get200(t, f, "/repo/htc-fleet.repo")
	if !strings.Contains(repo, "\ngpgcheck=1\ngpgkey="+f.url+"/repo/htc-fleet-repository.asc "+f.url+"/repo/htc-fleet-packages.asc\n") {
		t.Errorf("repo file:\n%s", repo)
	}
	// One file holds every key, so that a machine finds a new one at the
	// address that it has.
	if got := get200(t, f, "/repo/"+pkgrepo.ReleaseKeyFile); got != string(releaseKey)+string(keys.PackageKeys()[0].Armored) {
		t.Errorf("the release keys: %q", got)
	}

}

// A repository key that is lost is made again, and the log says that
// machines must add it.
func TestRepositoryKeyLost(t *testing.T) {
	f, _, logs := packageFleet(t, withRepository)
	before := repoKeyring(t, f)[0].PrimaryKey.Fingerprint
	f.stop()
	if strings.Contains(logs.String(), "lost") {
		t.Errorf("a new repository's key is lost:\n%s", logs)
	}
	if err := os.Remove(filepath.Join(f.cfg.DataDir, repoKeyFile)); err != nil {
		t.Fatal(err)
	}
	f.start()
	if after := repoKeyring(t, f)[0].PrimaryKey.Fingerprint; bytes.Equal(after, before) {
		t.Error("the key is the same")
	}
	if !strings.Contains(logs.String(), "the repository was signed with a key that is lost; machines that use the repository must add the new key from "+
		f.url+"/repo/htc-fleet-repository.asc") {
		t.Errorf("log:\n%s", logs)
	}
}

// While another process uses the repository, there is none, and that index
// is left alone; once the other lets go, the service takes the repository
// and offers it.
func TestRepositoryInUse(t *testing.T) {
	var index string
	var unlock func() error
	retry, tried := make(chan time.Time), make(chan bool)
	f, _, logs := packageFleet(t, withRepository, func(f *fleet) {
		f.opts.tools.retry, f.opts.tools.tried = retry, tried
		held := &pkgrepo.Repo{Dir: filepath.Join(f.cfg.DataDir, repoDir)}
		if err := os.MkdirAll(filepath.Join(held.Dir, "index-other", "rpm"), 0o750); err != nil {
			t.Fatal(err)
		}
		index = filepath.Join(held.Dir, "index-other")
		var err error
		if unlock, err = held.Lock(); err != nil {
			t.Fatal(err)
		}
	})
	if resp, body := fetch(t, f, "GET", "/repo/htc-fleet.repo", ""); resp.StatusCode != 404 || !strings.Contains(body, "no repository") {
		t.Errorf("the repo file: %d %q", resp.StatusCode, body)
	}
	if !strings.Contains(logs.String(), "another process uses the repository") {
		t.Errorf("log:\n%s", logs)
	}
	var s webSessionInfo
	f.owner().get("/session", &s)
	if s.Repository != nil || len(s.Packages) != 4 {
		t.Errorf("session: %+v", s)
	}
	// Still held.
	retry <- time.Now()
	if <-tried {
		t.Fatal("took a repository that another holds")
	}
	if _, err := os.Stat(index); err != nil {
		t.Errorf("the other's index: %v", err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	retry <- time.Now()
	if !<-tried {
		t.Fatal("did not take the repository")
	}
	if repo := get200(t, f, "/repo/htc-fleet.repo"); !strings.Contains(repo, "repo_gpgcheck=1\n") {
		t.Errorf("the repo file:\n%s", repo)
	}
	f.owner().get("/session", &s)
	if len(s.Repository) != 2 {
		t.Errorf("session: %+v", s.Repository)
	}
	if _, err := os.Stat(index); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the other's index is left: %v", err)
	}
}

// Without the programs that write the indexes, the packages are offered for
// download, and there is no repository.
func TestNoRepositoryWithoutTools(t *testing.T) {
	f, _, logs := packageFleet(t, func(f *fleet) { f.opts.tools = &repoTools{} })
	for _, p := range []string{"/repo/htc-fleet.repo", "/repo/htc-fleet.sources", "/repo/" + pkgrepo.KeyFile, "/repo/rpm/repodata/repomd.xml"} {
		if resp, body := fetch(t, f, "GET", p, ""); resp.StatusCode != 404 || !strings.Contains(body, "no repository") {
			t.Errorf("%s: %d %q", p, resp.StatusCode, body)
		}
	}
	var s webSessionInfo
	f.owner().get("/session", &s)
	if s.Repository != nil || len(s.Packages) != 4 {
		t.Errorf("session: %+v", s)
	}
	if n := strings.Count(logs.String(), "no repository"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, logs)
	}
	if _, err := os.Stat(filepath.Join(f.cfg.DataDir, repoKeyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a key was made: %v", err)
	}
	// With only one of them, the other repository is there.
	g, _, _ := packageFleet(t, func(f *fleet) {
		f.opts.tools = &repoTools{ftpArchive: fakeTools().ftpArchive, check: fakeTools().check}
	})
	var gs webSessionInfo
	g.owner().get("/session", &gs)
	if got := slices.Sorted(maps.Keys(gs.Repository)); !slices.Equal(got, []string{"deb"}) {
		t.Errorf("session: %+v", gs.Repository)
	}
	if resp, _ := fetch(t, g, "GET", "/repo/htc-fleet.repo", ""); resp.StatusCode != 404 {
		t.Errorf("the repo file: %d", resp.StatusCode)
	}
	if resp, _ := fetch(t, g, "GET", "/repo/rpm/"+packageNames[2], ""); resp.StatusCode != 404 {
		t.Errorf("an RPM: %d", resp.StatusCode)
	}
}
