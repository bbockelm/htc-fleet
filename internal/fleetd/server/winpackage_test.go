package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
	"github.com/bbockelm/htc-fleet/release"
	"github.com/bbockelm/htc-fleet/version"
)

// windowsSeen is what a visitor who is not signed in, a member and a member
// of staff are told of the installation of Windows PCs.
func windowsSeen(t *testing.T, f *fleet) (visitor, member, staff *webWindows) {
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
	return v.Windows, m.Windows, s.Windows
}

func TestWindowsPackage(t *testing.T) {
	const at = "https://github.com/o/r/releases/download/v1.2.3/"
	sum := strings.Repeat("c", 64)
	with := func(name string, signed bool) func(*fleet) {
		return func(f *fleet) { f.opts.windows = builds.ParseWindows(at+name, sum, signed) }
	}
	want := webWindows{Install: "irm https://fleet.example.org/install.ps1 | iex", Version: version.Version, SHA256: sum}

	t.Run("signed", func(t *testing.T) {
		f := newFleet(t, withHTTPS, with("htc-fleet-wsl-v1.2.3-x64.msi", true))
		want := want
		want.Name, want.URL, want.Signed = "htc-fleet-wsl-v1.2.3-x64.msi", at+"htc-fleet-wsl-v1.2.3-x64.msi", true
		v, m, s := windowsSeen(t, f)
		for _, got := range []*webWindows{v, m, s} {
			if got == nil || *got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
		}
	})

	t.Run("unsigned, for staff alone", func(t *testing.T) {
		f := newFleet(t, withHTTPS, with("htc-fleet-wsl-v1.2.3-x64-unsigned.msi", false))
		want := want
		want.Name, want.URL = "htc-fleet-wsl-v1.2.3-x64-unsigned.msi", at+"htc-fleet-wsl-v1.2.3-x64-unsigned.msi"
		v, m, s := windowsSeen(t, f)
		if v != nil || m != nil {
			t.Errorf("others than staff are told of an unsigned MSI: %+v %+v", v, m)
		}
		if s == nil || *s != want {
			t.Errorf("staff: got %+v, want %+v", s, want)
		}
		// Whoever staff give the command to can run it.
		resp, script := fetch(t, f, "GET", "/install.ps1", "")
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
			t.Fatalf("%d %v", resp.StatusCode, resp.Header)
		}
		for _, part := range []string{"$service = 'https://fleet.example.org'", "$msiUrl = '" + want.URL + "'", "$msiSum = '" + sum + "'",
			"$keys = '" + release.FormatPublicKey(f.key.PublicKey()) + "'"} {
			if !strings.Contains(script, part) {
				t.Errorf("the script lacks %s", part)
			}
		}
	})

	t.Run("none", func(t *testing.T) {
		f := newFleet(t)
		v, m, s := windowsSeen(t, f)
		if v != nil || m != nil || s != nil {
			t.Errorf("%+v %+v %+v", v, m, s)
		}
		if resp, body := fetch(t, f, "GET", "/install.ps1", ""); resp.StatusCode != 404 || !strings.Contains(body, "without a package for Windows") {
			t.Errorf("%d %s", resp.StatusCode, body)
		}
	})

	// A PC takes the service's address from the script, which wants https.
	t.Run("without https", func(t *testing.T) {
		f := newFleet(t, with("htc-fleet-wsl-v1.2.3-x64.msi", true))
		if v, m, s := windowsSeen(t, f); v != nil || m != nil || s != nil {
			t.Errorf("%+v %+v %+v", v, m, s)
		}
		if resp, body := fetch(t, f, "GET", "/install.ps1", ""); resp.StatusCode != 404 || !strings.Contains(body, "settings") {
			t.Errorf("%d %s", resp.StatusCode, body)
		}
	})
}
