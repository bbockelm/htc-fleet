package secret

import (
	"regexp"
	"testing"
)

func TestCodes(t *testing.T) {
	code := regexp.MustCompile(`^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$`)
	host := regexp.MustCompile(`^h-[bcdfghjkmnpqrstvwxz2-9]{10}$`)
	seen := map[string]bool{}
	for range 2000 {
		c, h := UserCode(), HostID()
		if !code.MatchString(c) || !host.MatchString(h) {
			t.Fatalf("code %q, host %q", c, h)
		}
		if NormalizeUserCode(c) != c {
			t.Fatalf("%q is not its own normal form", c)
		}
		if seen[h] {
			t.Fatalf("host id %s repeated", h)
		}
		seen[h] = true
	}
}

func TestNormalizeUserCode(t *testing.T) {
	for _, c := range [][2]string{
		{"bcdf-ghjk", "BCDF-GHJK"},
		{" BCDF GHJK ", "BCDF-GHJK"},
		{"bcdfghjk", "BCDF-GHJK"},
		{"BCDF-GHJ", ""},
		{"BCDF-GHJKL", ""},
		{"ABCD-EFGH", ""}, // A and E are not in the alphabet
		{"BCDF-GHJ1", ""},
		{"", ""},
	} {
		if got := NormalizeUserCode(c[0]); got != c[1] {
			t.Errorf("NormalizeUserCode(%q) = %q, want %q", c[0], got, c[1])
		}
	}
}
