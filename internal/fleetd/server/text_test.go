package server

import (
	"strings"
	"testing"
)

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
