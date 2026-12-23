package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/builds"
	"github.com/htcondor/htc-fleet/release"
	"github.com/htcondor/htc-fleet/version"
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

// The page and the script name the MSI that the service itself serves.
func TestWindowsPackage(t *testing.T) {
	const body = "the MSI"
	sum := hexSum(body)
	with := func(name string, signed bool, files map[string]string) []func(*fleet) {
		return []func(*fleet){func(f *fleet) { f.opts.windows = builds.ParseWindows(name, sum, signed) }, beside(files)}
	}
	want := webWindows{Install: "irm https://fleet.example.org/install.ps1 | iex", Version: version.Version, SHA256: sum}

	t.Run("signed", func(t *testing.T) {
		const name = "htc-fleet-wsl-v1.2.3-x64.msi"
		f := newFleet(t, append(with(name, true, map[string]string{name: body}), withHTTPS)...)
		want := want
		want.Name, want.URL, want.Signed = name, "https://fleet.example.org"+api.PackagesPath+name, true
		v, m, s := windowsSeen(t, f)
		for _, got := range []*webWindows{v, m, s} {
			if got == nil || *got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
		}
		resp, got := fetch(t, f, "GET", api.PackagesPath+name, "")
		if resp.StatusCode != 200 || got != body || resp.Header.Get("ETag") != `"`+sum+`"` ||
			resp.Header.Get("Cache-Control") != "public, no-cache" || resp.Header.Get("Content-Type") != "application/x-msi" {
			t.Errorf("download: %d %q %v", resp.StatusCode, got, resp.Header)
		}
	})

	t.Run("unsigned, for staff alone", func(t *testing.T) {
		const name = "htc-fleet-wsl-v1.2.3-x64-unsigned.msi"
		f := newFleet(t, append(with(name, false, map[string]string{name: body}), withHTTPS)...)
		want := want
		want.Name, want.URL = name, "https://fleet.example.org"+api.PackagesPath+name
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
		if resp, got := fetch(t, f, "GET", api.PackagesPath+name, ""); resp.StatusCode != 200 || got != body {
			t.Errorf("download: %d %q", resp.StatusCode, got)
		}
	})

	none := func(t *testing.T, f *fleet, why string) {
		t.Helper()
		v, m, s := windowsSeen(t, f)
		if v != nil || m != nil || s != nil {
			t.Errorf("%+v %+v %+v", v, m, s)
		}
		if resp, body := fetch(t, f, "GET", "/install.ps1", ""); resp.StatusCode != 404 || !strings.Contains(body, why) {
			t.Errorf("%d %s", resp.StatusCode, body)
		}
	}

	t.Run("none", func(t *testing.T) {
		none(t, newFleet(t), "without a package for Windows")
	})

	// The program names an MSI that the service does not have, or has
	// another file of that name.
	for what, c := range map[string]struct {
		files map[string]string
		why   string
	}{
		"not beside the builds": {map[string]string{}, "built with htc-fleet-wsl-v1.2.3-x64.msi, but does not have the file"},
		"another file":          {map[string]string{"htc-fleet-wsl-v1.2.3-x64.msi": "another MSI"}, "built with htc-fleet-wsl-v1.2.3-x64.msi, but cannot offer its copy"},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFleet(t, append(with("htc-fleet-wsl-v1.2.3-x64.msi", true, c.files), withHTTPS)...)
			none(t, f, c.why)
			if resp, _ := fetch(t, f, "GET", api.PackagesPath+"htc-fleet-wsl-v1.2.3-x64.msi", ""); resp.StatusCode != 404 {
				t.Errorf("download: %d", resp.StatusCode)
			}
		})
	}

	// A PC takes the service's address from the script, which wants https.
	t.Run("without https", func(t *testing.T) {
		const name = "htc-fleet-wsl-v1.2.3-x64.msi"
		none(t, newFleet(t, with(name, true, map[string]string{name: body})...), "settings")
	})
}

// The setup program is offered beside the MSI, and signed with it.
func TestWindowsSetupProgram(t *testing.T) {
	const body = "the MSI"
	sum := hexSum(body)
	const msi, exe, exeBody = "htc-fleet-wsl-v1.2.3-x64.msi", "htc-fleet-setup-v1.2.3-x64.exe", "the setup program"
	withSetup := func(name string, files map[string]string) []func(*fleet) {
		return []func(*fleet){func(f *fleet) {
			f.opts.windows = builds.ParseWindows(msi, sum, true).WithSetup(builds.ParseWindowsSetup(name, hexSum(exeBody)))
		}, beside(files), withHTTPS}
	}
	f := newFleet(t, withSetup(exe, map[string]string{msi: body, exe: exeBody})...)
	want := webSetup{Name: exe, SHA256: hexSum(exeBody), URL: "https://fleet.example.org" + api.PackagesPath + exe}
	v, m, st := windowsSeen(t, f)
	for _, got := range []*webWindows{v, m, st} {
		if got == nil || !got.Signed || got.Setup == nil || *got.Setup != want {
			t.Errorf("got %+v, want the setup program %+v", got, want)
		}
	}
	resp, got := fetch(t, f, "GET", api.PackagesPath+exe, "")
	if resp.StatusCode != 200 || got != exeBody || resp.Header.Get("ETag") != `"`+hexSum(exeBody)+`"` ||
		resp.Header.Get("Content-Type") != "application/vnd.microsoft.portable-executable" ||
		resp.Header.Get("Content-Disposition") != `attachment; filename="`+exe+`"` {
		t.Errorf("download: %d %q %v", resp.StatusCode, got, resp.Header)
	}

	// An unsigned setup program makes the installation one for staff.
	const unsigned = "htc-fleet-setup-v1.2.3-x64-unsigned.exe"
	f = newFleet(t, withSetup(unsigned, map[string]string{msi: body, unsigned: exeBody})...)
	if v, m, st := windowsSeen(t, f); v != nil || m != nil || st == nil || st.Signed || st.Setup == nil || st.Setup.Name != unsigned {
		t.Errorf("unsigned: %+v %+v %+v", v, m, st)
	}

	// Without its file, or with another, the MSI is offered alone.
	for _, files := range []map[string]string{{msi: body}, {msi: body, exe: "another program"}} {
		f := newFleet(t, withSetup(exe, files)...)
		if v, _, _ := windowsSeen(t, f); v == nil || v.Setup != nil {
			t.Errorf("%v: %+v", files, v)
		}
		if resp, _ := fetch(t, f, "GET", api.PackagesPath+exe, ""); resp.StatusCode != 404 {
			t.Errorf("%v: download: %d", files, resp.StatusCode)
		}
	}

	// Without the MSI, neither is offered.
	f = newFleet(t, withSetup(exe, map[string]string{exe: exeBody})...)
	if resp, _ := fetch(t, f, "GET", api.PackagesPath+exe, ""); resp.StatusCode != 404 {
		t.Errorf("without the MSI: download: %d", resp.StatusCode)
	}
}
