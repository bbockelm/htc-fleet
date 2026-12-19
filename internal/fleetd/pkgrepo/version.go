package pkgrepo

import (
	"cmp"
	"strconv"
	"strings"

	"github.com/bbockelm/htc-fleet/internal/fleetd/builds"
)

// compareVersions orders two versions as builds.ParsePackageName reads them,
// 1.2.3-1, as the package manager of the format (builds.RPM or builds.Deb)
// does.
func compareVersions(format, a, b string) int {
	if format == builds.Deb {
		return dpkgCompare(a, b)
	}
	return rpmCompare(a, b)
}

// rpmCompare orders versions as rpm does: the version, then the release,
// each by rpmvercmp.
func rpmCompare(a, b string) int {
	av, ar := splitVersion(a)
	bv, br := splitVersion(b)
	if c := rpmvercmp(av, bv); c != 0 {
		return c
	}
	return rpmvercmp(ar, br)
}

// dpkgCompare orders versions as dpkg does: [epoch:]upstream[-revision], by
// the epoch, then verrevcmp of the upstream version and of the revision.
func dpkgCompare(a, b string) int {
	ae, au, ar := splitDebVersion(a)
	be, bu, br := splitDebVersion(b)
	if c := cmp.Compare(ae, be); c != 0 {
		return c
	}
	if c := verrevcmp(au, bu); c != 0 {
		return c
	}
	return verrevcmp(ar, br)
}

func splitDebVersion(v string) (epoch int, upstream, revision string) {
	if e, rest, ok := strings.Cut(v, ":"); ok {
		epoch, _ = strconv.Atoi(e) // as dpkg, which refuses a bad one, the names here have none
		v = rest
	}
	upstream, revision = splitVersion(v)
	return epoch, upstream, revision
}

// verrevcmp is dpkg's comparison of two upstream versions or revisions:
// non-digits compare by character, letters before the rest, ~ before
// everything, even the end; runs of digits compare as numbers.
func verrevcmp(a, b string) int {
	at := func(s string, i int) byte {
		if i < len(s) {
			return s[i]
		}
		return 0
	}
	order := func(c byte) int {
		switch {
		case isDigit(c), c == 0:
			return 0
		case isAlpha(c):
			return int(c)
		case c == '~':
			return -1
		default:
			return int(c) + 256
		}
	}
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		for (i < len(a) && !isDigit(a[i])) || (j < len(b) && !isDigit(b[j])) {
			ac, bc := order(at(a, i)), order(at(b, j))
			if ac != bc {
				return cmp.Compare(ac, bc)
			}
			i++
			j++
		}
		for at(a, i) == '0' {
			i++
		}
		for at(b, j) == '0' {
			j++
		}
		first := 0
		for isDigit(at(a, i)) && isDigit(at(b, j)) {
			if first == 0 {
				first = cmp.Compare(a[i], b[j])
			}
			i++
			j++
		}
		if isDigit(at(a, i)) {
			return 1
		}
		if isDigit(at(b, j)) {
			return -1
		}
		if first != 0 {
			return first
		}
	}
	return 0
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
