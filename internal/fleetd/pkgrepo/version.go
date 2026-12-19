package pkgrepo

import (
	"strings"
)

// compareVersions orders two versions as builds.ParsePackageName reads them,
// 1.2.3-1, as rpm does: the version, then the release, each compared by
// rpmvercmp. dpkg orders the versions that packaging/version.sh writes the
// same way.
func compareVersions(a, b string) int {
	av, ar := splitVersion(a)
	bv, br := splitVersion(b)
	if c := rpmvercmp(av, bv); c != 0 {
		return c
	}
	return rpmvercmp(ar, br)
}

func splitVersion(v string) (version, release string) {
	if i := strings.LastIndexByte(v, '-'); i >= 0 {
		return v[:i], v[i+1:]
	}
	return v, ""
}

func isDigit(c byte) bool { return '0' <= c && c <= '9' }
func isAlpha(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

// separator is what rpmvercmp skips: all but ASCII letters, digits, ~ and ^.
func separator(r rune) bool {
	return r >= 128 || !isDigit(byte(r)) && !isAlpha(byte(r)) && r != '~' && r != '^' //nolint:gosec // ASCII here
}

// rpmvercmp is rpm's comparison of two version or release strings: runs of
// digits compare as numbers, runs of letters as strings, a number is newer
// than letters, ~ sorts before everything, even the end, and ^ after the end
// but before anything else.
func rpmvercmp(a, b string) int {
	if a == b {
		return 0
	}
	for len(a) > 0 || len(b) > 0 {
		a, b = strings.TrimLeftFunc(a, separator), strings.TrimLeftFunc(b, separator)
		// A tilde sorts before everything.
		if strings.HasPrefix(a, "~") || strings.HasPrefix(b, "~") {
			if !strings.HasPrefix(a, "~") {
				return 1
			}
			if !strings.HasPrefix(b, "~") {
				return -1
			}
			a, b = a[1:], b[1:]
			continue
		}
		// A caret sorts after the end, and before anything else.
		if strings.HasPrefix(a, "^") || strings.HasPrefix(b, "^") {
			switch {
			case a == "":
				return -1
			case b == "":
				return 1
			case !strings.HasPrefix(a, "^"):
				return 1
			case !strings.HasPrefix(b, "^"):
				return -1
			}
			a, b = a[1:], b[1:]
			continue
		}
		if a == "" || b == "" {
			break
		}
		numeric := isDigit(a[0])
		take := isAlpha
		if numeric {
			take = isDigit
		}
		i := 0
		for i < len(a) && take(a[i]) {
			i++
		}
		j := 0
		for j < len(b) && take(b[j]) {
			j++
		}
		sa, sb := a[:i], b[:j]
		a, b = a[i:], b[j:]
		if sb == "" {
			// Of different kinds: a number is newer.
			if numeric {
				return 1
			}
			return -1
		}
		if numeric {
			sa, sb = strings.TrimLeft(sa, "0"), strings.TrimLeft(sb, "0")
			if len(sa) != len(sb) {
				if len(sa) > len(sb) {
					return 1
				}
				return -1
			}
		}
		if c := strings.Compare(sa, sb); c != 0 {
			return c
		}
	}
	switch {
	case a == "" && b == "":
		return 0
	case a == "":
		return -1
	default:
		return 1
	}
}
