package builds

import (
	"strings"
	"testing"
)

func TestParseWindows(t *testing.T) {
	const at = "https://github.com/o/r/releases/download/v1.2.3-rc.1/"
	sum := strings.Repeat("a", 64)
	for _, c := range []struct {
		url, sum string
		signed   bool
		want     *WindowsPackage
	}{
		{at + "htc-fleet-wsl-v1.2.3-rc.1-x64.msi", sum, true, &WindowsPackage{Name: "htc-fleet-wsl-v1.2.3-rc.1-x64.msi", Signed: true}},
		{at + "htc-fleet-wsl-v1.2.3-x64.msi", sum, false, &WindowsPackage{Name: "htc-fleet-wsl-v1.2.3-x64.msi"}},
		// Its name says it is not signed, whatever the build says.
		{at + "htc-fleet-wsl-v1.2.3-x64-unsigned.msi", sum, true, &WindowsPackage{Name: "htc-fleet-wsl-v1.2.3-x64-unsigned.msi"}},
		{"", "", false, nil},
		{at + "htc-fleet-wsl-v1.2.3-x64.msi", sum[1:], true, nil},
		{"http://github.com/o/r/htc-fleet-wsl-v1.2.3-x64.msi", sum, true, nil},
		{at + "htc-fleet-wsl-v1.2.3-x64.msi?x=1", sum, true, nil},
		{at + "htc-fleet-wsl-v1.2.3-arm64.msi", sum, true, nil},
		{at + "htc-fleet-wsl-v1.2.3-x64.exe", sum, true, nil},
		{at + "htc-mac-v1.2.3.pkg", sum, true, nil},
		{at + "htc-fleet-wsl-v1.2.3'-x64.msi", sum, true, nil},
	} {
		got := ParseWindows(c.url, c.sum, c.signed)
		if c.want != nil {
			c.want.URL, c.want.SHA256 = c.url, c.sum
		}
		if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("ParseWindows(%q, %q, %v) = %+v, want %+v", c.url, c.sum, c.signed, got, c.want)
		}
	}
}

func TestWindows(t *testing.T) {
	if Windows() != nil {
		t.Fatalf("a test build has an MSI: %+v", Windows())
	}
}
