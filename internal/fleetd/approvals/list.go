// Package approvals reads lists of machines whose keys are known from
// elsewhere, and compares them with the machines that the service has heard
// from. It changes nothing.
package approvals

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bbockelm/htc-zygote/api"
)

// Key is an api.ApprovedKey and the host name that belongs to it, if that is
// known. A machine that gives itself another one waits for a person.
type Key struct {
	api.ApprovedKey
	Hostname string `json:"hostname,omitempty"`
}

// Admits reports whether a machine with this key, describing itself as m, is
// let in by k.
func (k *Key) Admits(thumbprint string, m api.Machine) bool {
	return k.ApprovedKey.Admits(thumbprint, m) && (k.Hostname == "" || SameHostname(k.Hostname, m.Hostname))
}

// SameHostname reports whether two names are one machine's. Case does not
// matter, and a name without a domain agrees with any domain.
func SameHostname(a, b string) bool {
	a, b = canonicalHostname(a), canonicalHostname(b)
	if a == b {
		return true
	}
	shortA, _, fullA := strings.Cut(a, ".")
	shortB, _, fullB := strings.Cut(b, ".")
	return shortA == shortB && fullA != fullB
}

func shortHostname(s string) string {
	short, _, _ := strings.Cut(canonicalHostname(s), ".")
	return short
}

func canonicalHostname(s string) string { return strings.TrimSuffix(strings.ToLower(s), ".") }

// List is an api.ApprovedKeys whose keys may have host names. Its JSON is the
// same otherwise.
type List struct {
	Group   string    `json:"group"`
	Source  string    `json:"source"`
	Profile string    `json:"profile"`
	Expires time.Time `json:"expires"`
	Keys    []Key     `json:"keys"`
}

// Limits of the texts in a list, in bytes.
const (
	MaxText  = 200 // also what is kept of what a machine says
	MaxLabel = 80
)

// Validate reports whether l is well formed and has not expired.
func (l *List) Validate(now time.Time) error {
	a := api.ApprovedKeys{Group: l.Group, Source: l.Source, Profile: l.Profile, Expires: l.Expires}
	for _, k := range l.Keys {
		a.Keys = append(a.Keys, k.ApprovedKey)
	}
	if err := a.Validate(now); err != nil {
		return err
	}
	for _, f := range []struct{ name, value string }{{"group", l.Group}, {"source", l.Source}} {
		if why := unfit(f.value, MaxText); why != "" {
			return fmt.Errorf("the %s %s", f.name, why)
		}
	}
	for i := range l.Keys {
		if why := l.Keys[i].unfit(); why != "" {
			return fmt.Errorf("key %s: %s", l.Keys[i].Thumbprint, why)
		}
	}
	return nil
}

func (k *Key) unfit() string {
	for _, f := range []struct {
		name, value string
		limit       int
	}{{"serial", k.Serial, MaxText}, {"hostname", k.Hostname, MaxText}, {"label", k.Label, MaxLabel}} {
		if why := unfit(f.value, f.limit); why != "" {
			return "the " + f.name + " " + why
		}
	}
	return ""
}

// unfit says why a text cannot be used. What a machine says is kept without
// such characters and within the same limit, so nothing could agree with it.
func unfit(s string, limit int) string {
	switch {
	case len(s) > limit:
		return fmt.Sprintf("is longer than %d characters", limit)
	case s != strings.TrimSpace(s):
		return "starts or ends with a space"
	case !utf8.ValidString(s) || strings.ContainsFunc(s, func(c rune) bool {
		return c == utf8.RuneError || unicode.In(c, unicode.C, unicode.Zl, unicode.Zp)
	}):
		return "has characters that cannot be shown"
	}
	return ""
}

// Digest identifies the keys of a list and what it says about them, in any
// order.
func (l *List) Digest() string {
	rows := make([][4]string, len(l.Keys))
	for i, k := range l.Keys {
		rows[i] = [4]string{k.Thumbprint, k.Serial, k.Hostname, k.Label}
	}
	slices.SortFunc(rows, func(a, b [4]string) int { return strings.Compare(a[0], b[0]) })
	return digest(rows)
}

func digest(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // plain values
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// thumbprintLength is that of a SHA-256 in base64url.
const thumbprintLength = 43

// NotAThumbprint says why a text is not the whole thumbprint of a key, or
// returns "" if it looks like one.
func NotAThumbprint(s string) string {
	switch {
	case s == "":
		return "the thumbprint is missing"
	case len(s) == 2*sha256.Size && strings.Trim(strings.ToLower(s), "0123456789abcdef") == "":
		return "this is the key's SHA-256, and the thumbprint is the line after it"
	case len(s) != thumbprintLength:
		return fmt.Sprintf("the thumbprint has %d characters, and a whole one has %d", utf8.RuneCountInString(s), thumbprintLength)
	}
	// The contract says what one is.
	a := api.ApprovedKeys{Group: "x", Source: "x", Profile: "x", Expires: time.Unix(1, 0), Keys: []api.ApprovedKey{{Thumbprint: s}}}
	if a.Validate(time.Unix(0, 0)) != nil {
		return "the thumbprint is mistyped"
	}
	return ""
}

var errEmpty = errors.New("the list has no machines")
