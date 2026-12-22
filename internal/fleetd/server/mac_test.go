package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
	"github.com/bbockelm/htc-fleet/release"
	"github.com/bbockelm/htc-fleet/version"
)

func withMac(m *builds.MacPackage) func(*fleet) {
	return func(f *fleet) { f.opts.mac = m }
}

func hexSum(body string) string {
	s := sha256.Sum256([]byte(body))
	return hex.EncodeToString(s[:])
}

// beside puts a build in the service's directory, and the files in its
// directory of packages.
func beside(files map[string]string) func(*fleet) {
	return func(f *fleet) {
		f.cfg.ZygoteDir = f.t.TempDir()
		dir := filepath.Join(f.cfg.ZygoteDir, builds.PackagesDir)
		if err := os.Mkdir(dir, 0o700); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.cfg.ZygoteDir, "htc-zygote-linux-arm64"), []byte("arm build"), 0o600); err != nil {
			f.t.Fatal(err)
		}
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}
	}
}

// macSeen is the Mac package that a visitor who is not signed in, a member
// and a member of staff are told of.
func macSeen(t *testing.T, f *fleet) (visitor, member, staff *webMacPackage) {
	t.Helper()
	resp, body := fetch(t, f, "GET", webPrefix+"/session", "")
	var v, m, s webSessionInfo
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	f.owner().get("/session", &m)
	f.staff().get("/session", &s)
	if m.Staff || !s.Staff {
		t.Fatalf("staff: %v %v", m.Staff, s.Staff)
	}
	return v.Mac, m.Mac, s.Mac
}

// The page links to the package that the service itself serves.
func TestMacPackage(t *testing.T) {
	const body = "the Mac package"
	sum := hexSum(body)

	t.Run("signed", func(t *testing.T) {
		const name = "htc-mac-v1.2.3.pkg"
		f := newFleet(t, withMac(builds.ParseMac(name, sum, true)), beside(map[string]string{name: body}))
		want := webMacPackage{Name: name, Version: version.Version, SHA256: sum, URL: f.url + api.PackagesPath + name, Signed: true}
		v, m, s := macSeen(t, f)
		for _, got := range []*webMacPackage{v, m, s} {
			if got == nil || *got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
		}
		resp, got := fetch(t, f, "GET", api.PackagesPath+name, "")
		if resp.StatusCode != 200 || got != body || resp.Header.Get("ETag") != `"`+sum+`"` ||
			resp.Header.Get("Cache-Control") != "public, no-cache" || resp.Header.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("download: %d %q %v", resp.StatusCode, got, resp.Header)
		}
	})

	t.Run("unsigned, for staff alone", func(t *testing.T) {
		const name = "htc-mac-v1.2.3-arm64-unsigned.pkg"
		f := newFleet(t, withMac(builds.ParseMac(name, sum, false)), beside(map[string]string{name: body}))
		v, m, s := macSeen(t, f)
		if v != nil || m != nil {
			t.Errorf("others than staff are told of an unsigned package: %+v %+v", v, m)
		}
		want := webMacPackage{Name: name, Version: version.Version, SHA256: sum, URL: f.url + api.PackagesPath + name}
		if s == nil || *s != want {
			t.Errorf("staff: got %+v, want %+v", s, want)
		}
		if resp, got := fetch(t, f, "GET", api.PackagesPath+name, ""); resp.StatusCode != 200 || got != body {
			t.Errorf("download: %d %q", resp.StatusCode, got)
		}
	})

	// The program names a package that the service does not have, or has
	// another file of that name.
	for what, files := range map[string]map[string]string{
		"not beside the builds": {},
		"another file":          {"htc-mac-v1.2.3.pkg": "another package"},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFleet(t, withMac(builds.ParseMac("htc-mac-v1.2.3.pkg", sum, true)), beside(files))
			if v, m, s := macSeen(t, f); v != nil || m != nil || s != nil {
				t.Errorf("%+v %+v %+v", v, m, s)
			}
			if resp, _ := fetch(t, f, "GET", api.PackagesPath+"htc-mac-v1.2.3.pkg", ""); resp.StatusCode != 404 {
				t.Errorf("download: %d", resp.StatusCode)
			}
		})
	}

	// The update's Mac package, which Macs install themselves, without one
	// that the program was built with.
	t.Run("listed in the update", func(t *testing.T) {
		f := newFleet(t, withMacUpdate)
		name := release.MacPackage("v2")
		want := webMacPackage{Name: name, Version: "v2", SHA256: hexSum(macPackageBody), URL: f.url + api.PackagesPath + name, Signed: true}
		v, m, s := macSeen(t, f)
		for _, got := range []*webMacPackage{v, m, s} {
			if got == nil || *got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
		}
	})

	t.Run("none", func(t *testing.T) {
		v, m, s := macSeen(t, newFleet(t))
		if v != nil || m != nil || s != nil {
			t.Errorf("%+v %+v %+v", v, m, s)
		}
	})
}

// Files that are neither packages of htc-zygote nor the service's Mac
// package or MSI are not served.
func TestOtherInstallersRefused(t *testing.T) {
	const name = "htc-mac-v1.2.3.pkg"
	f := newFleet(t, withMac(builds.ParseMac(name, hexSum("pkg"), true)), beside(map[string]string{
		name: "pkg", "htc-mac-v1.2.4.pkg": "pkg", "htc-fleet-wsl-v1.2.3-x64-unsigned.msi": "msi",
	}))
	for _, p := range []string{"htc-mac-v1.2.4.pkg", "htc-fleet-wsl-v1.2.3-x64-unsigned.msi", "..%2f" + name} {
		if resp, _ := fetch(t, f, "GET", api.PackagesPath+p, ""); resp.StatusCode != 404 {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
	}
	if resp, body := fetch(t, f, "GET", api.PackagesPath+name, ""); resp.StatusCode != 200 || body != "pkg" {
		t.Errorf("%d %q", resp.StatusCode, body)
	}
}

// deadlines is a ResponseWriter that records the write deadlines it is given.
type deadlines struct {
	*httptest.ResponseRecorder
	set []time.Time
}

func (d *deadlines) SetWriteDeadline(t time.Time) error {
	d.set = append(d.set, t)
	return nil
}

// A download has more time with each write, so that a large one ends.
func TestDownloadMoves(t *testing.T) {
	d := &deadlines{ResponseRecorder: httptest.NewRecorder()}
	w := &moving{ResponseWriter: d, s: &Server{writeTimeout: time.Hour}}
	before := time.Now()
	for range 2 {
		if _, err := w.Write([]byte("part")); err != nil {
			t.Fatal(err)
		}
	}
	if len(d.set) != 2 || d.Body.String() != "partpart" {
		t.Fatalf("%v %q", d.set, d.Body.String())
	}
	for _, at := range d.set {
		if at.Before(before.Add(time.Hour)) {
			t.Errorf("deadline %v, want an hour after %v", at, before)
		}
	}
}
