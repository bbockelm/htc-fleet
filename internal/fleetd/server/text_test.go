package server

import (
	"slices"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/api"
)

// Every text of a machine is cleaned and bounded, so what is kept of a key
// that nobody approved has a fixed size.
func TestCleanMachine(t *testing.T) {
	long := strings.Repeat("x", 15000)
	m := cleanMachine(api.Machine{Hostname: "h\u202e" + long, Product: long, Serial: "S1\u202e\a" + long, Platform: "p\u200b" + long,
		Arch: long, OS: long, GPU: long, Zygote: long, CPUs: -1, MemoryMB: -1})
	for name, v := range map[string]string{"hostname": m.Hostname, "product": m.Product, "serial": m.Serial, "platform": m.Platform,
		"arch": m.Arch, "os": m.OS, "gpu": m.GPU, "zygote": m.Zygote} {
		if len(v) > maxField+len("…") || strings.ContainsAny(v, "\u202e\a\u200b") {
			t.Errorf("%s: %d bytes, %q", name, len(v), v[:10])
		}
	}
	if m.CPUs != 0 || m.MemoryMB != 0 {
		t.Errorf("%+v", m)
	}
}

func TestCleanText(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"plain", "plain"},
		{"  a\tb  ", "a b"},
		{"not allowed:\n  one\r\n\ntwo\n", "not allowed: one; two"},
		{"a\x00b\x1b[31mc", "ab[31mc"},
		{"abc\u202edef\u200b", "abcdef"}, // text direction, zero width
		{"a\u2028b", "ab"},
		{"bad\xffbyte", "badbyte"},
		{"<b>é</b>", "<b>é</b>"}, // the page escapes it
		{strings.Repeat("é", 30), strings.Repeat("é", 20) + "…"},
	} {
		if got := cleanText(c.in, 41); got != c.want {
			t.Errorf("cleanText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// The release formats a host reports are bounded.
func TestCleanFormats(t *testing.T) {
	many := make([]int, 100000)
	for i := range many {
		many[i] = i - 5
	}
	s := &api.Status{ReleaseFormats: many}
	cleanStatus(s)
	if len(s.ReleaseFormats) != maxFormats || s.ReleaseFormats[0] != 1 || s.ReleaseFormats[maxFormats-1] != maxFormats {
		t.Errorf("%v", s.ReleaseFormats)
	}
	s = &api.Status{ReleaseFormats: []int{2, 1, 2, 1 << 40, 0}}
	cleanStatus(s)
	if !slices.Equal(s.ReleaseFormats, []int{1, 2}) {
		t.Errorf("%v", s.ReleaseFormats)
	}
}

// Of the features a host reports, those that the service knows are kept.
func TestCleanFeatures(t *testing.T) {
	s := &api.Status{ReleaseFeatures: []string{"other", "report", strings.Repeat("x", 10000), "report"}}
	cleanStatus(s)
	if !slices.Equal(s.ReleaseFeatures, []string{"report"}) {
		t.Errorf("%q", s.ReleaseFeatures)
	}
}
