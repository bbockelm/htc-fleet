package builds

import (
	"strings"
	"testing"
)

func TestParseMac(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for _, c := range []struct {
		name, sum string
		signed    bool
		want      *MacPackage
	}{
		{"htc-mac-v1.2.3-rc.1.pkg", sum, true, &MacPackage{Signed: true}},
		{"htc-mac-v1.2.3-rc.1-arm64-unsigned.pkg", sum, false, &MacPackage{}},
		// Its name says it is not signed, whatever the build says.
		{"htc-mac-v1.2.3-arm64-unsigned.pkg", sum, true, &MacPackage{}},
		{"htc-mac-v1.2.3.pkg", sum, false, &MacPackage{}},
		{"", "", false, nil},
		{"htc-mac-v1.2.3.pkg", "", true, nil},
		{"htc-mac-v1.2.3.pkg", strings.Repeat("A", 64), true, nil},
		{"htc-mac-v1.2.3.pkg", sum[1:], true, nil},
		{"https://github.com/o/r/releases/download/v1.2.3/htc-mac-v1.2.3.pkg", sum, true, nil},
		{"dir/htc-mac-v1.2.3.pkg", sum, true, nil},
		{"htc-mac-v1.2.3.dmg", sum, true, nil},
		{"htc-zygote-v1.2.3.pkg", sum, true, nil},
		{"htc-mac-v1.2.3.pkg/", sum, true, nil},
		{"htc-mac-v1.2.3 x.pkg", sum, true, nil},
		{"htc-mac-v1.2.3'x.pkg", sum, true, nil},
	} {
		got := ParseMac(c.name, c.sum, c.signed)
		if c.want != nil {
			c.want.Name, c.want.SHA256 = c.name, c.sum
		}
		if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("ParseMac(%q, %q, %v) = %+v, want %+v", c.name, c.sum, c.signed, got, c.want)
		}
	}
}

func TestMac(t *testing.T) {
	if Mac() != nil {
		t.Fatalf("a test build has a Mac package: %+v", Mac())
	}
}
