package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/builds"
	"github.com/htcondor/htc-fleet/release"
	"github.com/htcondor/htc-fleet/version"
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

// A problem with the update is not logged as one with the Mac package.
func TestMacPackageLogs(t *testing.T) {
	const name = "htc-mac-v1.2.3.pkg"
	for what, c := range map[string]struct {
		files map[string]string
		want  string
	}{
		"no update, the Mac package there": {map[string]string{name: "pkg"}, ""},
		"no update, another file":          {map[string]string{name: "another"}, "the Mac package is not offered"},
	} {
		t.Run(what, func(t *testing.T) {
			logs := &lockedBuffer{}
			f := newFleet(t, withMac(builds.ParseMac(name, hexSum("pkg"), true)), beside(c.files), func(f *fleet) {
				f.opts.Logger = slog.New(slog.NewTextHandler(logs, nil))
			})
			macSeen(t, f)
			var mac []string
			for line := range strings.Lines(logs.String()) {
				if strings.Contains(line, "Mac package") && strings.Contains(line, "not offered") {
					mac = append(mac, line)
				}
			}
			if c.want == "" && len(mac) != 0 || c.want != "" && (len(mac) != 1 || !strings.Contains(mac[0], c.want)) {
				t.Errorf("logged %q, want %q", mac, c.want)
			}
		})
	}
}

// Files that are neither packages of htc-zygote nor the service's Mac
// package, MSI or setup program are not served.
func TestOtherInstallersRefused(t *testing.T) {
	const name = "htc-mac-v1.2.3.pkg"
	f := newFleet(t, withMac(builds.ParseMac(name, hexSum("pkg"), true)), beside(map[string]string{
		name: "pkg", "htc-mac-v1.2.4.pkg": "pkg", "htc-fleet-wsl-v1.2.3-x64-unsigned.msi": "msi", "htc-fleet-setup-v1.2.3-x64-unsigned.exe": "exe",
	}))
	for _, p := range []string{"htc-mac-v1.2.4.pkg", "htc-fleet-wsl-v1.2.3-x64-unsigned.msi", "htc-fleet-setup-v1.2.3-x64-unsigned.exe", "..%2f" + name} {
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

// A download has more time with each write, up to a limit that its size sets.
func TestDownloadMoves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &deadlines{ResponseRecorder: httptest.NewRecorder()}
		d.Header().Set("Content-Length", strconv.Itoa(30*minDownloadRate))
		start := time.Now()
		w := newMoving(d, &Server{writeTimeout: time.Minute})
		if _, ok := any(w).(io.ReaderFrom); ok {
			t.Error("the wrapper lets io.Copy go around it")
		}
		write := func() {
			t.Helper()
			if _, err := w.Write([]byte("part")); err != nil {
				t.Fatal(err)
			}
		}
		write()
		time.Sleep(20 * time.Second)
		write()
		time.Sleep(30 * time.Second)
		write()
		// A minute after each write, but no later than a minute and the 30
		// seconds that the size takes at the slowest rate.
		want := []time.Time{start.Add(time.Minute), start.Add(80 * time.Second), start.Add(90 * time.Second)}
		if !slices.Equal(d.set, want) || d.Body.String() != "partpartpart" {
			t.Errorf("deadlines %v, want %v; %q", d.set, want, d.Body.String())
		}
	})
}

// A download through the service ends if it goes on at the slowest rate or
// faster, however much longer than the server's time limit it takes, and is
// cut off if it is slower.
func TestSlowDownloads(t *testing.T) {
	const msi = "htc-fleet-wsl-v1.2.3-x64-unsigned.msi"
	body := strings.Repeat("0123456789abcdef", 1<<16) // 1 MiB: 16 s at the slowest rate
	for _, path := range []string{"/download/htc-zygote-linux-arm64", api.PackagesPath + msi} {
		for _, c := range []struct {
			pause time.Duration // after each 32 KiB
			whole bool
		}{
			{250 * time.Millisecond, true},  // 8 s, 128 KiB/s
			{900 * time.Millisecond, false}, // 29 s, 36 KiB/s
		} {
			t.Run(fmt.Sprintf("%s %v", path, c.pause), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := newFleet(t, func(f *fleet) {
						f.timeout = time.Second
						f.opts.windows = builds.ParseWindows(msi, hexSum(body), false)
					}, beside(map[string]string{msi: body}))
					if err := os.WriteFile(filepath.Join(f.cfg.ZygoteDir, "htc-zygote-linux-arm64"), []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
					req, err := http.NewRequestWithContext(t.Context(), "GET", f.url+path, nil)
					if err != nil {
						t.Fatal(err)
					}
					resp, err := f.client().Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = resp.Body.Close() }()
					var got []byte
					buf := make([]byte, 32<<10)
					for {
						n, err := io.ReadFull(resp.Body, buf)
						got = append(got, buf[:n]...)
						if err != nil {
							break
						}
						time.Sleep(c.pause)
					}
					if whole := string(got) == body; resp.StatusCode != 200 || whole != c.whole {
						t.Errorf("%d: got %d bytes of %d", resp.StatusCode, len(got), len(body))
					}
				})
			})
		}
	}
}
