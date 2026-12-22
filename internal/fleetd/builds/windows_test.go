package builds

import (
	"strings"
	"testing"
)

func TestParseWindows(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for _, c := range []struct {
		name, sum string
		signed    bool
		want      *WindowsPackage
	}{
		{"htc-fleet-wsl-v1.2.3-rc.1-x64.msi", sum, true, &WindowsPackage{Signed: true}},
		{"htc-fleet-wsl-v1.2.3-x64.msi", sum, false, &WindowsPackage{}},
		// Its name says it is not signed, whatever the build says.
		{"htc-fleet-wsl-v1.2.3-x64-unsigned.msi", sum, true, &WindowsPackage{}},
		{"", "", false, nil},
		{"htc-fleet-wsl-v1.2.3-x64.msi", sum[1:], true, nil},
		{"https://github.com/o/r/releases/download/v1.2.3/htc-fleet-wsl-v1.2.3-x64.msi", sum, true, nil},
		{"htc-fleet-wsl-v1.2.3-arm64.msi", sum, true, nil},
		{"htc-fleet-wsl-v1.2.3-x64.exe", sum, true, nil},
		{"htc-mac-v1.2.3.pkg", sum, true, nil},
		{"htc-fleet-wsl-v1.2.3'-x64.msi", sum, true, nil},
	} {
		got := ParseWindows(c.name, c.sum, c.signed)
		if c.want != nil {
			c.want.Name, c.want.SHA256 = c.name, c.sum
		}
		if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("ParseWindows(%q, %q, %v) = %+v, want %+v", c.name, c.sum, c.signed, got, c.want)
		}
	}
}

func TestWindows(t *testing.T) {
	if Windows() != nil {
		t.Fatalf("a test build has an MSI: %+v", Windows())
	}
}
