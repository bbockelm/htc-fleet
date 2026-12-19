package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
	"github.com/bbockelm/htc-fleet/version"
)

func withMac(m *builds.MacPackage) func(*fleet) {
	return func(f *fleet) { f.opts.mac = m }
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

func TestMacPackage(t *testing.T) {
	const at = "https://github.com/o/r/releases/download/v1.2.3/"
	sum := strings.Repeat("c", 64)

	t.Run("signed", func(t *testing.T) {
		f := newFleet(t, withMac(builds.ParseMac(at+"htc-mac-v1.2.3.pkg", sum, true)))
		want := webMacPackage{Name: "htc-mac-v1.2.3.pkg", Version: version.Version, SHA256: sum, URL: at + "htc-mac-v1.2.3.pkg", Signed: true}
		v, m, s := macSeen(t, f)
		for _, got := range []*webMacPackage{v, m, s} {
			if got == nil || *got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
		}
	})

	t.Run("unsigned, for staff alone", func(t *testing.T) {
		f := newFleet(t, withMac(builds.ParseMac(at+"htc-mac-v1.2.3-arm64-unsigned.pkg", sum, false)))
		v, m, s := macSeen(t, f)
		if v != nil || m != nil {
			t.Errorf("others than staff are told of an unsigned package: %+v %+v", v, m)
		}
		want := webMacPackage{Name: "htc-mac-v1.2.3-arm64-unsigned.pkg", Version: version.Version, SHA256: sum, URL: at + "htc-mac-v1.2.3-arm64-unsigned.pkg"}
		if s == nil || *s != want {
			t.Errorf("staff: got %+v, want %+v", s, want)
		}
	})

	t.Run("none", func(t *testing.T) {
		v, m, s := macSeen(t, newFleet(t))
		if v != nil || m != nil || s != nil {
			t.Errorf("%+v %+v %+v", v, m, s)
		}
	})
}
