package release

import (
	"crypto/mldsa"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// An Endorsement lets a key sign releases of some names, until a time, and
// optionally only for some fleets. It is signed by a key that a host or the
// service already trusts, one of its own release keys; a key it endorses
// endorses no other. Of the endorsements of one key, the one issued last is
// in effect, and one that is Revoked ends the key's endorsement. An endorsed
// key never signs an update of htc-zygote.
type Endorsement struct {
	Format int    `json:"format"` // EndorsementFormat
	Key    string `json:"key"`    // as FormatPublicKey writes it
	// Names are the names of the releases that the key may sign: a release's
	// name, or the start of one followed by "*", such as "example-*".
	Names []string `json:"names,omitempty"`
	// Fleets are the addresses of the services whose hosts take the
	// endorsement. Empty means every fleet.
	Fleets  []string  `json:"fleets,omitempty"`
	Issued  time.Time `json:"issued"`
	Expires time.Time `json:"expires,omitzero"`
	// Revoked ends the endorsement of the key. It has no names, fleets or
	// expiry.
	Revoked bool `json:"revoked,omitempty"`
	// Note is for people, such as who holds the key.
	Note string `json:"note,omitempty"`
}

// EndorsementFormat is the format of an Endorsement.
const EndorsementFormat = 1

// MaxEndorsement is the longest that an endorsement may last.
const MaxEndorsement = 3 * 365 * 24 * time.Hour

// ClockAhead is how far ahead of a host's clock an endorsement may have been
// issued.
const ClockAhead = 24 * time.Hour

const endorsementContext = "htc-release-endorsement-v1"

var (
	namePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}\*?$`)
	noteText    = 200
	maxScope    = 32
)

// Validate reports whether en is well formed.
func (en *Endorsement) Validate() error {
	if en.Format != EndorsementFormat {
		return fmt.Errorf("endorsement format %d, want %d", en.Format, EndorsementFormat)
	}
	if _, err := ParsePublicKey(en.Key); err != nil {
		return fmt.Errorf("endorsement key: %w", err)
	}
	if en.Issued.IsZero() {
		return errors.New("an endorsement has a time of issue")
	}
	if len(en.Note) > noteText || strings.ContainsFunc(en.Note, hiddenRune) {
		return fmt.Errorf("an endorsement's note is at most %d characters of plain text, on one line", noteText)
	}
	if en.Revoked {
		if len(en.Names) > 0 || len(en.Fleets) > 0 || !en.Expires.IsZero() {
			return errors.New("a revocation has no names, fleets or expiry")
		}
		return nil
	}
	if len(en.Names) == 0 || len(en.Names) > maxScope {
		return fmt.Errorf("an endorsement names between 1 and %d releases", maxScope)
	}
	for _, n := range en.Names {
		if !namePattern.MatchString(n) {
			return fmt.Errorf("endorsement name %q is not a release's name, or the start of one followed by *", n)
		}
	}
	if len(en.Fleets) > maxScope {
		return fmt.Errorf("an endorsement names at most %d fleets", maxScope)
	}
	for _, f := range en.Fleets {
		if _, err := FleetAddress(f); err != nil {
			return err
		}
	}
	if !en.Expires.After(en.Issued) {
		return errors.New("an endorsement expires after it is issued")
	}
	if en.Expires.Sub(en.Issued) > MaxEndorsement {
		return fmt.Errorf("an endorsement lasts at most %d days", MaxEndorsement/(24*time.Hour))
	}
	return nil
}

// hiddenRune reports whether r is a control character, or a format
// character such as one that changes the direction of text.
func hiddenRune(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }

// FleetAddress is a service's address as endorsements, the service and its
// machines compare it: https, the host in lower case and without a "." at its
// end, no port 443, and no "/" at the end.
func FleetAddress(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", fmt.Errorf("fleet %q is not a service's https address", s)
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return "", fmt.Errorf("fleet %q is not a service's https address", s)
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && port != "443" {
		host += ":" + port
	}
	return "https://" + host + strings.TrimRight(u.EscapedPath(), "/"), nil
}

// Covers reports whether the endorsement lets its key sign a release of the
// name.
func (en *Endorsement) Covers(name string) bool {
	for _, n := range en.Names {
		if prefix, ok := strings.CutSuffix(n, "*"); ok && strings.HasPrefix(name, prefix) || n == name {
			return true
		}
	}
	return false
}

// For reports whether the endorsement is for the fleet at the address. An
// empty address is a fleet that is not known, which every endorsement is for.
func (en *Endorsement) For(fleet string) bool {
	if len(en.Fleets) == 0 || fleet == "" {
		return true
	}
	want, err := FleetAddress(fleet)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(en.Fleets, func(f string) bool { a, _ := FleetAddress(f); return a == want })
}

// SignEndorsement validates en and signs it.
func SignEndorsement(en *Endorsement, key *mldsa.PrivateKey) (*Envelope, error) {
	if err := en.Validate(); err != nil {
		return nil, err
	}
	return sign(endorsementContext, en, key)
}

// Endorsed is an endorsement that a trusted key signed.
type Endorsed struct {
	Endorsement
	KeyID    string // of the key that it endorses
	By       string // the KeyID of the key that signed it
	Envelope *Envelope
	pub      *mldsa.PublicKey
}

// OpenEndorsement verifies e against the trusted keys, and only then reads
// the endorsement. One issued more than ClockAhead after now is refused,
// unless it is a revocation.
func OpenEndorsement(e *Envelope, trusted []*mldsa.PublicKey, now time.Time) (*Endorsed, error) {
	return openEndorsement(e, trusted, now, true)
}

func openEndorsement(e *Envelope, trusted []*mldsa.PublicKey, now time.Time, checkIssued bool) (*Endorsed, error) {
	var en Endorsement
	if err := open(endorsementContext, e, trusted, &en); err != nil {
		return nil, fmt.Errorf("endorsement: %w (key %s)", err, e.KeyID)
	}
	if err := en.Validate(); err != nil {
		return nil, err
	}
	if checkIssued && !en.Revoked && en.Issued.After(now.Add(ClockAhead)) {
		return nil, fmt.Errorf("endorsement issued on %s, which has yet to come", day(en.Issued))
	}
	pub, _ := ParsePublicKey(en.Key) // checked by Validate
	return &Endorsed{Endorsement: en, KeyID: KeyID(pub), By: e.KeyID, Envelope: e, pub: pub}, nil
}

// OpenEndorsements opens each of es as OpenEndorsement does. It returns those
// that it could, and why it could not the others.
func OpenEndorsements(es []*Envelope, trusted []*mldsa.PublicKey, now time.Time) ([]*Endorsed, error) {
	return openEndorsements(es, trusted, now, true)
}

// ReopenEndorsements opens endorsements that were taken before, as
// OpenEndorsements does but whatever their time of issue: that was checked
// when they were taken, and the clock may have gone back since.
func ReopenEndorsements(es []*Envelope, trusted []*mldsa.PublicKey) ([]*Endorsed, error) {
	return openEndorsements(es, trusted, time.Time{}, false)
}

func openEndorsements(es []*Envelope, trusted []*mldsa.PublicKey, now time.Time, checkIssued bool) ([]*Endorsed, error) {
	var out []*Endorsed
	var errs []error
	for _, e := range es {
		if e == nil {
			continue
		}
		d, err := openEndorsement(e, trusted, now, checkIssued)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, d)
	}
	return out, errors.Join(errs...)
}

// Problem says why the key signs no release for the fleet at now, or is
// empty if it may.
func (d *Endorsed) Problem(fleet string, now time.Time) string {
	switch {
	case d.Revoked:
		return "was withdrawn on " + day(d.Issued)
	case !now.Before(d.Expires):
		return "expired on " + day(d.Expires)
	case !d.For(fleet):
		return "is for other fleets"
	}
	return ""
}

// Scope says what the key may sign, for people.
func (d *Endorsed) Scope() string {
	if d.Revoked {
		return "nothing"
	}
	s := "releases named " + strings.Join(d.Names, ", ") + " until " + day(d.Expires)
	if len(d.Fleets) > 0 {
		s += " for " + strings.Join(d.Fleets, ", ")
	}
	return s
}

func day(t time.Time) string { return t.UTC().Format(time.DateOnly) }

// newer reports whether a replaces b: it was issued later, or at the same
// time and revokes, or else has the larger digest.
func newer(a, b *Endorsed) bool {
	if c := a.Issued.Compare(b.Issued); c != 0 {
		return c > 0
	}
	if a.Revoked != b.Revoked {
		return a.Revoked
	}
	return a.Envelope.Digest() > b.Envelope.Digest()
}

// Trust is what a host or the service trusts to sign releases at a time:
// its own release keys, and the keys that they endorse for its fleet.
type Trust struct {
	roots    []*mldsa.PublicKey
	endorsed map[string]*Endorsed // the one in effect, by KeyID
	fleet    string
	now      time.Time
}

// Keys trusts only its own keys.
func Keys(roots []*mldsa.PublicKey) *Trust {
	return &Trust{roots: roots, endorsed: map[string]*Endorsed{}}
}

// NewTrust trusts roots, and the keys that the endorsements endorse for the
// fleet at the address, which may be empty if it is not known. Of the
// endorsements of a key, the one issued last is in effect. Every endorsement
// must have been signed by one of roots.
func NewTrust(roots []*mldsa.PublicKey, fleet string, now time.Time, endorsements ...*Endorsed) *Trust {
	t := &Trust{roots: roots, endorsed: map[string]*Endorsed{}, fleet: fleet, now: now}
	for _, d := range endorsements {
		if have := t.endorsed[d.KeyID]; have == nil || newer(d, have) {
			t.endorsed[d.KeyID] = d
		}
	}
	return t
}

// At is t at another time.
func (t *Trust) At(now time.Time) *Trust {
	c := *t
	c.now = now
	return &c
}

// Roots are the keys of t's own.
func (t *Trust) Roots() []*mldsa.PublicKey { return slices.Clone(t.roots) }

// Endorsed are the endorsements in effect, of each key the one issued last,
// by KeyID. Some may have a Problem.
func (t *Trust) Endorsed() []*Endorsed {
	var out []*Endorsed
	for _, id := range slices.Sorted(maps.Keys(t.endorsed)) {
		out = append(out, t.endorsed[id])
	}
	return out
}

// Envelopes are those of Endorsed: what a host keeps.
func (t *Trust) Envelopes() []*Envelope {
	var out []*Envelope
	for _, d := range t.Endorsed() {
		out = append(out, d.Envelope)
	}
	return out
}

// Current are the envelopes of Endorsed that still matter at t's time: what
// the service sends. An endorsement that has expired is left out; a
// revocation never is.
func (t *Trust) Current() []*Envelope {
	var out []*Envelope
	for _, d := range t.Endorsed() {
		if d.Revoked || t.now.Before(d.Expires) {
			out = append(out, d.Envelope)
		}
	}
	return out
}

// Effect names the keys that may sign at t's time, and what they may sign. It
// changes whenever what t accepts does.
func (t *Trust) Effect() string {
	var b strings.Builder
	for _, d := range t.Endorsed() {
		if d.Problem(t.fleet, t.now) == "" && !t.IsRoot(d.KeyID) {
			b.WriteString(d.KeyID + " " + d.Envelope.Digest() + "\n")
		}
	}
	return b.String()
}

// IsRoot reports whether the key is one of t's own. An endorsement of such a
// key has no effect: the key signs anything, and nothing revokes it.
func (t *Trust) IsRoot(id string) bool {
	return slices.ContainsFunc(t.roots, func(k *mldsa.PublicKey) bool { return KeyID(k) == id })
}

// Open verifies a release against t: signed by one of its own keys, or by a
// key that is endorsed at t's time for its fleet and for the release's name.
func (t *Trust) Open(e *Envelope) (*Release, error) {
	r, _, err := t.OpenSigned(e)
	return r, err
}

// OpenSigned is Open, and also returns the endorsement of the key that signed
// the release, or nil if one of t's own keys did.
func (t *Trust) OpenSigned(e *Envelope) (*Release, *Endorsed, error) {
	r, d, why, err := t.Check(e)
	if err != nil {
		return nil, nil, err
	}
	if why != "" {
		return nil, nil, fmt.Errorf("release: %w: %s", ErrUntrusted, why)
	}
	return r, d, nil
}

// Check verifies a release as Open does, but also returns one whose key's
// endorsement no longer lets it sign at t's time, and says why it does not:
// it expired, was withdrawn, or is for other fleets. Such a release is read
// even though t does not trust it, so that the service can say what became
// of it. The error is set if no key of t's, endorsed or not, signed the
// release, or if the key may not sign a release of its name.
func (t *Trust) Check(e *Envelope) (r *Release, d *Endorsed, why string, err error) {
	if t.IsRoot(e.KeyID) {
		r, err := Open(e, t.roots)
		return r, nil, "", err
	}
	d = t.endorsed[e.KeyID]
	if d == nil {
		return nil, nil, "", fmt.Errorf("release: %w (key %s)", ErrUntrusted, e.KeyID)
	}
	r, err = Open(e, []*mldsa.PublicKey{d.pub})
	if err != nil {
		return nil, nil, "", err
	}
	if !d.Revoked && !d.Covers(r.Name) {
		return nil, nil, "", fmt.Errorf("release %s %s: %w: key %s may sign only %s", r.Name, r.Version, ErrUntrusted, e.KeyID, d.Scope())
	}
	if p := d.Problem(t.fleet, t.now); p != "" {
		why = "the endorsement of key " + e.KeyID + " " + p
	}
	return r, d, why, nil
}
