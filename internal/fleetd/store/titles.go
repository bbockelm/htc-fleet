package store

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// MaxTitle is the most characters a team's or an institution's title has.
const MaxTitle = 80

// fillers look like nothing, or like a space, and are letters or symbols all
// the same.
var fillers = map[rune]bool{
	'\u115F': true, '\u1160': true, '\u3164': true, '\uFFA0': true, // Hangul fillers
	'\u2800': true,                 // braille blank
	'\u180E': true,                 // Mongolian vowel separator
	'\u17B4': true, '\u17B5': true, // Khmer inherent vowels
}

// TitleOK reports whether title, trimmed, may name a team or an institution:
// 1 to MaxTitle characters, at least one a letter or a digit, with no line
// breaks, control or format characters, or characters that look like
// nothing.
func TitleOK(title string) bool {
	if title == "" || !utf8.ValidString(title) || utf8.RuneCountInString(title) > MaxTitle || title != strings.TrimSpace(title) {
		return false
	}
	seen := false
	for _, c := range title {
		switch {
		case fillers[c], unicode.In(c, unicode.C, unicode.Zl, unicode.Zp), unicode.IsSpace(c) && c != ' ':
			return false
		case unicode.IsLetter(c) || unicode.IsDigit(c):
			seen = true
		}
	}
	return seen
}

// lookalikes are characters that read as a Latin letter, by the letter.
var lookalikes = map[rune]rune{
	// Cyrillic
	'А': 'a', 'а': 'a', 'В': 'b', 'Е': 'e', 'е': 'e', 'К': 'k', 'к': 'k', 'М': 'm', 'Н': 'h', 'һ': 'h', 'О': 'o', 'о': 'o',
	'Р': 'p', 'р': 'p', 'С': 'c', 'с': 'c', 'Т': 't', 'Х': 'x', 'х': 'x', 'У': 'y', 'у': 'y', 'Ү': 'y', 'ү': 'y',
	'Ѕ': 's', 'ѕ': 's', 'І': 'l', 'і': 'i', 'Ј': 'j', 'ј': 'j', 'ԁ': 'd', 'Ԛ': 'q', 'ԛ': 'q', 'Ԝ': 'w', 'ԝ': 'w', 'Ӏ': 'l', 'ӏ': 'l',
	// Greek
	'Α': 'a', 'α': 'a', 'Β': 'b', 'Ε': 'e', 'Ζ': 'z', 'Η': 'h', 'Ι': 'l', 'ι': 'i', 'Κ': 'k', 'κ': 'k', 'Μ': 'm', 'Ν': 'n', 'ν': 'v',
	'Ο': 'o', 'ο': 'o', 'Ρ': 'p', 'ρ': 'p', 'Τ': 't', 'Υ': 'y', 'υ': 'u', 'Χ': 'x', 'χ': 'x',
	// Latin and others
	'I': 'l', '1': 'l', '|': 'l', 'ı': 'i', '0': 'o', 'ɡ': 'g', 'ɑ': 'a',
}

var fold = cases.Fold()

// TitleKey is what titles that look alike share: their compatibility form,
// case folded, with lookalike letters as the Latin ones, dashes as one
// hyphen and runs of spaces as one.
func TitleKey(title string) string {
	look := func(c rune) rune {
		if l, ok := lookalikes[c]; ok {
			return l
		}
		if unicode.Is(unicode.Pd, c) {
			return '-'
		}
		return c
	}
	s := strings.Map(look, norm.NFKC.String(title))
	s = strings.Map(look, fold.String(s))
	s = strings.NewReplacer("rn", "m", "vv", "w").Replace(s)
	return strings.Join(strings.Fields(s), " ")
}
