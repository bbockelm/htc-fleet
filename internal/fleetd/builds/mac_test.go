package builds

import (
	"strings"
	"testing"
)

func TestParseMac(t *testing.T) {
	const at = "https://github.com/o/r/releases/download/v1.2.3-rc.1/"
	sum := strings.Repeat("a", 64)
	for _, c := range []struct {
		url, sum string
		signed   bool
		want     *MacPackage
	}{
		{at + "htc-mac-v1.2.3-rc.1.pkg", sum, true, &MacPackage{Name: "htc-mac-v1.2.3-rc.1.pkg", Signed: true}},
		{at + "htc-mac-v1.2.3-rc.1-arm64-unsigned.pkg", sum, false, &MacPackage{Name: "htc-mac-v1.2.3-rc.1-arm64-unsigned.pkg"}},
		// Its name says it is not signed, whatever the build says.
		{at + "htc-mac-v1.2.3-arm64-unsigned.pkg", sum, true, &MacPackage{Name: "htc-mac-v1.2.3-arm64-unsigned.pkg"}},
		{at + "htc-mac-v1.2.3.pkg", sum, false, &MacPackage{Name: "htc-mac-v1.2.3.pkg"}},
		{"", "", false, nil},
		{at + "htc-mac-v1.2.3.pkg", "", true, nil},
		{at + "htc-mac-v1.2.3.pkg", strings.Repeat("A", 64), true, nil},
		{at + "htc-mac-v1.2.3.pkg", sum[1:], true, nil},
		{"http://github.com/o/r/htc-mac-v1.2.3.pkg", sum, true, nil},
		{"https:///htc-mac-v1.2.3.pkg", sum, true, nil},
		{at + "htc-mac-v1.2.3.pkg?x=1", sum, true, nil},
		{at + "htc-mac-v1.2.3.pkg#x", sum, true, nil},
		{at + "htc-mac-v1.2.3.dmg", sum, true, nil},
		{at + "htc-zygote-v1.2.3.pkg", sum, true, nil},
		{at + "htc-mac-v1.2.3.pkg/", sum, true, nil},
		{at + "htc-mac-v1.2.3%20x.pkg", sum, true, nil},
		{at + "htc-mac-v1.2.3'x.pkg", sum, true, nil},
	} {
		got := ParseMac(c.url, c.sum, c.signed)
		if c.want != nil {
			c.want.URL, c.want.SHA256 = c.url, c.sum
		}
		if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("ParseMac(%q, %q, %v) = %+v, want %+v", c.url, c.sum, c.signed, got, c.want)
		}
	}
}

func TestMac(t *testing.T) {
	if Mac() != nil {
		t.Fatalf("a test build has a Mac package: %+v", Mac())
	}
}
