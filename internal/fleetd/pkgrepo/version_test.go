package pkgrepo

import (
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
)

func TestCompareVersions(t *testing.T) {
	// Each is older than the next, for rpm and for dpkg.
	order := []string{
		"0.0.0-0.abc1234",
		"0.9.0-0.rc1",
		"0.9.0-0.rc2",
		"0.9.0-0.rc10",
		"0.9.0-1",
		"0.9.0-2",
		"0.10.0-0.rc1",
		"0.10.0-1",
		"1.0.0-0.rc1.3.gabc1234",
		"1.0.0-1",
		"1.0.0.1-1",
		"1.2.0-1",
		"10.0.0-1",
	}
	for i, a := range order {
		for j, b := range order {
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			for _, format := range []string{builds.RPM, builds.Deb} {
				if got := compareVersions(format, a, b); got != want {
					t.Errorf("compareVersions(%s, %q, %q) = %d, want %d", format, a, b, got, want)
				}
			}
		}
	}
}

// rpm's own cases, from its tests of rpmvercmp.
func TestRPMVerCmp(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.0", "1.0", 0}, {"1.0", "2.0", -1}, {"2.0", "1.0", 1},
		{"2.0.1", "2.0.1", 0}, {"2.0", "2.0.1", -1}, {"2.0.1", "2.0", 1},
		{"2.0.1a", "2.0.1a", 0}, {"2.0.1a", "2.0.1", 1}, {"2.0.1", "2.0.1a", -1},
		{"5.5p1", "5.5p1", 0}, {"5.5p1", "5.5p2", -1}, {"5.5p2", "5.5p1", 1},
		{"5.5p10", "5.5p10", 0}, {"5.5p1", "5.5p10", -1}, {"5.5p10", "5.5p1", 1},
		{"10xyz", "10.1xyz", -1}, {"10.1xyz", "10xyz", 1},
		{"xyz10", "xyz10", 0}, {"xyz10", "xyz10.1", -1}, {"xyz10.1", "xyz10", 1},
		{"xyz.4", "xyz.4", 0}, {"xyz.4", "8", -1}, {"8", "xyz.4", 1}, {"xyz.4", "2", -1}, {"2", "xyz.4", 1},
		{"5.5p2", "5.6p1", -1}, {"5.6p1", "5.5p2", 1},
		{"5.6p1", "6.5p1", -1}, {"6.5p1", "5.6p1", 1},
		{"6.0.rc1", "6.0", 1}, {"6.0", "6.0.rc1", -1},
		{"10b2", "10a1", 1}, {"10a2", "10b2", -1},
		{"1.0aa", "1.0aa", 0}, {"1.0a", "1.0aa", -1}, {"1.0aa", "1.0a", 1},
		{"10.0001", "10.0001", 0}, {"10.0001", "10.1", 0}, {"10.1", "10.0001", 0}, {"10.0001", "10.0039", -1}, {"10.0039", "10.0001", 1},
		{"4.999.9", "5.0", -1}, {"5.0", "4.999.9", 1},
		{"20101121", "20101121", 0}, {"20101121", "20101122", -1}, {"20101122", "20101121", 1},
		{"2_0", "2_0", 0}, {"2.0", "2_0", 0}, {"2_0", "2.0", 0},
		{"a", "a", 0}, {"a+", "a+", 0}, {"a+", "a_", 0}, {"a_", "a+", 0}, {"+a", "+a", 0}, {"+a", "_a", 0}, {"_a", "+a", 0}, {"+_", "+_", 0}, {"_+", "+_", 0}, {"_+", "_+", 0}, {"+", "_", 0}, {"_", "+", 0},
		{"1.0~rc1", "1.0~rc1", 0}, {"1.0~rc1", "1.0", -1}, {"1.0", "1.0~rc1", 1}, {"1.0~rc1", "1.0~rc2", -1}, {"1.0~rc2", "1.0~rc1", 1}, {"1.0~rc1~git123", "1.0~rc1~git123", 0}, {"1.0~rc1~git123", "1.0~rc1", -1}, {"1.0~rc1", "1.0~rc1~git123", 1},
		{"1.0^", "1.0^", 0}, {"1.0^", "1.0", 1}, {"1.0", "1.0^", -1}, {"1.0^git1", "1.0^git1", 0}, {"1.0^git1", "1.0", 1}, {"1.0", "1.0^git1", -1}, {"1.0^git1", "1.0^git2", -1}, {"1.0^git2", "1.0^git1", 1}, {"1.0^git1", "1.01", -1}, {"1.01", "1.0^git1", 1}, {"1.0^20160101", "1.0^20160101", 0}, {"1.0^20160101", "1.0.1", -1}, {"1.0.1", "1.0^20160101", 1}, {"1.0^20160101^git1", "1.0^20160101^git1", 0}, {"1.0^20160102", "1.0^20160101^git1", 1}, {"1.0^20160101^git1", "1.0^20160102", -1},
		{"1.0~rc1^git1", "1.0~rc1^git1", 0}, {"1.0~rc1^git1", "1.0~rc1", 1}, {"1.0~rc1", "1.0~rc1^git1", -1}, {"1.0^git1~pre", "1.0^git1~pre", 0}, {"1.0^git1", "1.0^git1~pre", 1}, {"1.0^git1~pre", "1.0^git1", -1},
	} {
		if got := rpmvercmp(c.a, c.b); got != c.want {
			t.Errorf("rpmvercmp(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// The order of dpkg --compare-versions, as testdata/dpkg-order.txt has it.
func TestDpkgCompare(t *testing.T) {
	var order [][]string
	for line := range strings.Lines(string(testdata(t, "dpkg-order.txt"))) {
		order = append(order, strings.Fields(line))
	}
	if len(order) < 30 {
		t.Fatalf("%d versions", len(order))
	}
	for i, as := range order {
		for j, bs := range order {
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			for _, a := range as {
				for _, b := range bs {
					if got := dpkgCompare(a, b); got != want {
						t.Errorf("dpkgCompare(%q, %q) = %d, want %d", a, b, got, want)
					}
				}
			}
		}
	}
}

// Where rpm and dpkg disagree, each format has its own.
func TestCompareVersionsByFormat(t *testing.T) {
	for _, c := range [][2]string{{"1.2.3-0.4.gabc1234", "1.2.3-0.rc1"}, {"0.0.0-0.0abc123", "0.0.0-0.abc1234"}} {
		if got := compareVersions(builds.Deb, c[0], c[1]); got != -1 {
			t.Errorf("dpkg: %q against %q: %d", c[0], c[1], got)
		}
		if got := compareVersions(builds.RPM, c[0], c[1]); got != 1 {
			t.Errorf("rpm: %q against %q: %d", c[0], c[1], got)
		}
	}
}

func TestNewestVersion(t *testing.T) {
	current := []Source{{Name: rpm1}, {Name: deb2}, {Name: "htc-zygote_0.9.0-1_amd64.deb"}, {Name: "other"}}
	for _, format := range []string{builds.RPM, builds.Deb} {
		if got := newestVersion(format, current); got != "1.1.0-1" {
			t.Errorf("%s: newest %q", format, got)
		}
		if got := newestVersion(format, nil); got != "" {
			t.Errorf("%s: of none: %q", format, got)
		}
	}
	// By each one's order.
	odd := []Source{{Name: "htc-zygote_1.2.3-0.4.gabc1234_amd64.deb"}, {Name: "htc-zygote-1.2.3-0.rc1.x86_64.rpm"}}
	if got := newestVersion(builds.Deb, odd); got != "1.2.3-0.rc1" {
		t.Errorf("dpkg: %q", got)
	}
	if got := newestVersion(builds.RPM, odd); got != "1.2.3-0.4.gabc1234" {
		t.Errorf("rpm: %q", got)
	}
}
