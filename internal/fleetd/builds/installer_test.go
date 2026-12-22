package builds

import (
	"crypto/mldsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bbockelm/htc-fleet/release"
)

// served is what Serve answers to a GET of the whole file, or of a range.
func served(t *testing.T, p *Package, rangeHeader string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), "GET", "/"+p.Name, nil)
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	w := httptest.NewRecorder()
	if err := p.Serve(w, req); err != nil {
		t.Fatal(err)
	}
	return w, w.Body.String()
}

// The Mac package, the MSI and the setup program are found beside the builds
// on disk, or with the builds that are compiled in, if they have the SHA-256
// asked for.
func TestInstaller(t *testing.T) {
	const pkg, msi, exe = "htc-mac-v1.2.3.pkg", "htc-fleet-wsl-v1.2.3-x64-unsigned.msi", "htc-fleet-setup-v1.2.3-x64-unsigned.exe"
	dir := t.TempDir()
	write(t, dir, Prefix+"arm64", "arm")
	pkgs := filepath.Join(dir, PackagesDir)
	if err := os.Mkdir(pkgs, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, pkgs, pkg, "disk pkg")
	write(t, pkgs, msi, "disk msi")
	write(t, pkgs, exe, "disk exe")
	if err := os.Symlink(filepath.Join(pkgs, msi), filepath.Join(pkgs, "htc-fleet-wsl-v1.2.4-x64.msi")); err != nil {
		t.Fatal(err)
	}
	compiled := fstest.MapFS{pkg: {Data: []byte("embedded pkg")}, msi: {Data: []byte("embedded msi")}, exe: {Data: []byte("embedded exe")}}
	onDisk := newSet(map[string][]byte{Prefix + "arm64": []byte("e-arm")}, dir)
	onDisk.files = compiled
	embedded := newSet(map[string][]byte{Prefix + "arm64": []byte("e-arm")})
	embedded.files = compiled

	for _, c := range []struct {
		what       string
		set        *Set
		name, body string
		format     string
		err        string
	}{
		{"on disk", onDisk, pkg, "disk pkg", Pkg, ""},
		{"on disk", onDisk, msi, "disk msi", MSI, ""},
		{"compiled in", embedded, pkg, "embedded pkg", Pkg, ""},
		{"compiled in", embedded, msi, "embedded msi", MSI, ""},
		{"on disk", onDisk, exe, "disk exe", Exe, ""},
		{"compiled in", embedded, exe, "embedded exe", Exe, ""},
		// Beside the builds on disk, not with those that are compiled in.
		{"another file", onDisk, pkg, "embedded pkg", "", "its SHA-256 is not the one that this program was built with"},
		{"another file", embedded, msi, "disk msi", "", "its SHA-256 is not the one that this program was built with"},
		{"none", onDisk, "htc-mac-v1.2.4.pkg", "", "", ""},
		{"none", embedded, "htc-mac-v1.2.4.pkg", "", "", ""},
		{"a link", onDisk, "htc-fleet-wsl-v1.2.4-x64.msi", "disk msi", "", "not a regular file"},
		{"a path", onDisk, "../" + PackagesDir + "/" + pkg, "disk pkg", "", ""},
		{"a path", embedded, "./" + pkg, "embedded pkg", "", ""},
	} {
		p, err := c.set.Installer(c.name, sum(c.body))
		if c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) || c.err == "" && err != nil {
			t.Errorf("%s, %s: error %v, want %q", c.what, c.name, err, c.err)
		}
		if c.format == "" {
			if p != nil {
				t.Errorf("%s, %s: %+v", c.what, c.name, p)
			}
			continue
		}
		if p == nil || p.Name != c.name || p.Format != c.format || p.SHA256 != sum(c.body) {
			t.Errorf("%s, %s: %+v", c.what, c.name, p)
			continue
		}
		resp, body := served(t, p, "")
		if resp.Code != 200 || body != c.body || resp.Header().Get("ETag") != `"`+p.SHA256+`"` || resp.Header().Get("Content-Type") != p.ContentType() ||
			resp.Header().Get("Content-Disposition") != `attachment; filename="`+c.name+`"` {
			t.Errorf("%s, %s: %d %q %v", c.what, c.name, resp.Code, body, resp.Header())
		}
		// A download that was cut short goes on from where it stopped.
		if resp, body := served(t, p, "bytes=5-"); resp.Code != http.StatusPartialContent || body != c.body[5:] {
			t.Errorf("%s, %s: range: %d %q", c.what, c.name, resp.Code, body)
		}
	}

	if p, err := newSet(nil, t.TempDir()).Installer(pkg, sum("disk pkg")); p != nil || err != nil {
		t.Errorf("without builds: %+v %v", p, err)
	}
}

// The update's Mac package is found with the builds that are compiled in too.
func TestMacPackageCompiledIn(t *testing.T) {
	pub, key := newKey(t)
	name := release.MacPackage("v1.2.3")
	u := &release.Update{Format: release.Format, Version: "v1.2.3", Builds: map[string]string{"linux/arm64": sum("e-arm")}}
	f, err := release.SignUpdateFile(u, map[string]string{name: sum("embedded pkg")}, key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	with := func(files fstest.MapFS) *Set {
		s := newSet(map[string][]byte{Prefix + "arm64": []byte("e-arm"), UpdateFile: b})
		if files != nil {
			s.files = files
		}
		return s
	}
	trusted := []*mldsa.PublicKey{pub}
	if p, err := with(nil).MacPackage(trusted); p != nil || err != nil {
		t.Errorf("without files compiled in: %+v %v", p, err)
	}
	if p, err := with(fstest.MapFS{name: {Data: []byte("another pkg")}}).MacPackage(trusted); p != nil || err == nil ||
		!strings.Contains(err.Error(), "not the one that update.json lists") {
		t.Errorf("another file: %+v %v", p, err)
	}
	p, err := with(fstest.MapFS{name: {Data: []byte("embedded pkg")}}).MacPackage(trusted)
	if err != nil || p == nil || p.Name != name || p.Version != "v1.2.3" || p.Format != Pkg || p.SHA256 != sum("embedded pkg") {
		t.Fatalf("%+v %v", p, err)
	}
	if resp, body := served(t, p, ""); resp.Code != 200 || body != "embedded pkg" {
		t.Errorf("%d %q", resp.Code, body)
	}
}
