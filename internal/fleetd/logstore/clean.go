package logstore

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxLine is the length of the longest line that is kept, in bytes.
const MaxLine = 8 << 10

const (
	esc = 0x1b
	bel = 0x07
	csi = 0x9b // what ESC [ is in one character
	st  = 0x9c // ends a string, like ESC \
)

// startsString reports whether a character after ESC begins a string for the
// terminal, such as a title.
func startsString(c rune) bool { return strings.ContainsRune("]PX^_", c) }

// Clean makes a line from a machine safe to show in a page or on a terminal.
// It removes control sequences, control characters, and formatting characters
// such as those that change the direction of text, and cuts what is too long.
func Clean(s string) string {
	if len(s) <= MaxLine && plain(s) {
		return s
	}
	var out strings.Builder
	c := []rune(s)
	for i := 0; i < len(c); i++ {
		if next := afterControl(c, i); next > i {
			i = next - 1
			continue
		}
		switch r := c[i]; {
		case r == '\t' || r == '\r' || r == '\n' || r == '\v' || r == '\f' || unicode.In(r, unicode.Zl, unicode.Zp):
			out.WriteByte(' ')
		case r == utf8.RuneError || unicode.In(r, unicode.C):
		default:
			out.WriteRune(r)
		}
	}
	line := strings.TrimRight(out.String(), " ")
	if len(line) <= MaxLine {
		return line
	}
	const cut = " [cut]"
	n := MaxLine - len(cut)
	for !utf8.RuneStart(line[n]) {
		n--
	}
	return line[:n] + cut
}

// afterControl returns the index after the control sequence that starts at i,
// or i if none does.
func afterControl(c []rune, i int) int {
	switch c[i] {
	case csi:
		return endOfSequence(c, i+1) + 1
	case 0x9d, 0x90, 0x98, 0x9e, 0x9f:
		return endOfString(c, i+1) + 1
	case esc:
	default:
		return i
	}
	if i+1 == len(c) {
		return i + 1
	}
	switch r := c[i+1]; {
	case r == '[':
		return endOfSequence(c, i+2) + 1
	case startsString(r):
		return endOfString(c, i+2) + 1
	case r >= 0x20 && r <= 0x2f: // ESC ( B and the like
		for i++; i < len(c) && c[i] >= 0x20 && c[i] <= 0x2f; i++ {
			continue
		}
		return min(i+1, len(c))
	case r >= 0x30 && r <= 0x7e:
		return i + 2
	}
	return i + 1
}

// plain reports whether a line is printable ASCII.
func plain(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return !strings.HasSuffix(s, " ")
}

// endOfSequence returns the index of the last character of a control sequence
// whose parameters start at i.
func endOfSequence(c []rune, i int) int {
	for ; i < len(c); i++ {
		if c[i] >= 0x40 && c[i] <= 0x7e {
			return i
		}
		if c[i] < 0x20 || c[i] > 0x7e {
			return i - 1 // not a sequence after all
		}
	}
	return i
}

// endOfString returns the index of the last character of a terminal string
// whose content starts at i. One that does not end hides nothing.
func endOfString(c []rune, i int) int {
	for j := i; j < len(c); j++ {
		switch {
		case c[j] == bel || c[j] == st:
			return j
		case c[j] == esc && j+1 < len(c) && c[j+1] == '\\':
			return j + 1
		}
	}
	return i - 1
}
