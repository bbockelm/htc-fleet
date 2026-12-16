// Package secret generates random secrets and codes, and the hashes stored in
// their place.
//
// Every secret is uniformly random, so a single unsalted SHA-256 is a sound
// way to store it.
package secret

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"strings"
)

// New returns a fresh 256-bit secret, base64url-encoded without padding.
func New() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails
	return base64.RawURLEncoding.EncodeToString(b)
}

// Hash returns the hex SHA-256 of s.
func Hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Equal reports whether a and b are equal, in time independent of where they
// differ.
func Equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// codeAlphabet has no vowels, so a code spells no words, and no letter or
// digit easily taken for another (RFC 8628, section 6.1).
const codeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"

// hostAlphabet has no vowels, 0, 1 or l.
const hostAlphabet = "bcdfghjkmnpqrstvwxz23456789"

func pick(alphabet string, n int) string {
	out := make([]byte, 0, n)
	// Bytes at or above the largest multiple of the alphabet's size are
	// dropped, so every character is equally likely.
	limit := 256 - 256%len(alphabet)
	buf := make([]byte, 2*n)
	for len(out) < n {
		_, _ = rand.Read(buf)
		for _, b := range buf {
			if int(b) < limit && len(out) < n {
				out = append(out, alphabet[int(b)%len(alphabet)])
			}
		}
	}
	return string(out)
}

// UserCode returns a code for a person to compare or type: eight letters,
// 34.5 bits, as XXXX-XXXX.
func UserCode() string {
	c := pick(codeAlphabet, 8)
	return c[:4] + "-" + c[4:]
}

// NormalizeUserCode reads a code as a person may type it: in any case, with
// any spacing or dashes. It returns "" for what cannot be a code.
func NormalizeUserCode(s string) string {
	var b strings.Builder
	for _, c := range strings.ToUpper(s) {
		switch {
		case c == '-' || c == ' ' || c == '\t':
		case strings.ContainsRune(codeAlphabet, c):
			b.WriteRune(c)
		default:
			return ""
		}
	}
	if b.Len() != 8 {
		return ""
	}
	return b.String()[:4] + "-" + b.String()[4:]
}

// HostID returns a fresh host identifier, such as "h-7kq2m9xw4c".
func HostID() string { return ID("h-") }

// ID returns a fresh identifier with a prefix.
func ID(prefix string) string { return prefix + pick(hostAlphabet, 10) }
