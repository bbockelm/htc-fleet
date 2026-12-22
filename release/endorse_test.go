package release

import (
	"crypto/mldsa"
	"errors"
	"strings"
	"testing"
	"time"
)

var (
	issued = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	during = issued.Add(30 * 24 * time.Hour)
)

const fleet = "https://fleet.example.org"

// endorsing is a key of a host's own, and a key of a fleet's that it may
// endorse.
type endorsing struct {
	t         *testing.T
	root      *mldsa.PrivateKey
	fleetKey  *mldsa.PrivateKey
	stranger  *mldsa.PrivateKey
	rootPub   *mldsa.PublicKey
	fleetPub  *mldsa.PublicKey
	rootsOnly []*mldsa.PublicKey
}

func newEndorsing(t *testing.T) *endorsing {
	t.Helper()
	rootPub, root := newKey(t)
	fleetPub, fleetKey := newKey(t)
	_, stranger := newKey(t)
	return &endorsing{t: t, root: root, fleetKey: fleetKey, stranger: stranger, rootPub: rootPub, fleetPub: fleetPub,
		rootsOnly: []*mldsa.PublicKey{rootPub}}
}

func (w *endorsing) endorsement() *Endorsement {
	return &Endorsement{Format: EndorsementFormat, Key: FormatPublicKey(w.fleetPub), Names: []string{"example-*", "other"},
		Issued: issued, Expires: issued.Add(365 * 24 * time.Hour), Note: "Example"}
}

func (w *endorsing) sign(en *Endorsement, key *mldsa.PrivateKey) *Envelope {
	w.t.Helper()
	e, err := SignEndorsement(en, key)
	if err != nil {
		w.t.Fatal(err)
	}
	return e
}

// trust opens the envelopes as a host of the fleet does at now.
func (w *endorsing) trust(now time.Time, es ...*Envelope) (*Trust, error) {
	got, err := OpenEndorsements(es, w.rootsOnly, now)
	return NewTrust(w.rootsOnly, fleet, now, got...), err
}

func (w *endorsing) release(name string, key *mldsa.PrivateKey) *Envelope {
	w.t.Helper()
	r := sample()
	r.Name = name
	e, err := Sign(r, key)
	if err != nil {
		w.t.Fatal(err)
	}
	return e
}

func TestEndorsedKeySigns(t *testing.T) {
	w := newEndorsing(t)
	tr, err := w.trust(during, w.sign(w.endorsement(), w.root))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"example-spark", "example-", "other"} {
		r, d, err := tr.OpenSigned(w.release(name, w.fleetKey))
		if err != nil || r.Name != name || d == nil || d.By != KeyID(w.rootPub) || d.KeyID != KeyID(w.fleetPub) || d.Note != "Example" {
			t.Errorf("%s: %+v, %+v, %v", name, r, d, err)
		}
	}
	// The host's own key signs any name, as before.
	if r, d, err := tr.OpenSigned(w.release("anything", w.root)); err != nil || r.Name != "anything" || d != nil {
		t.Errorf("own key: %v, %v", d, err)
	}
	if tr.Effect() == "" || len(tr.Envelopes()) != 1 {
		t.Errorf("effect %q, %d envelopes", tr.Effect(), len(tr.Envelopes()))
	}
	// Changed after it was signed.
	tampered := w.release("example-spark", w.fleetKey)
	tampered.Payload = []byte(strings.Replace(string(tampered.Payload), `"version":"1"`, `"version":"2"`, 1))
	if _, err := tr.Open(tampered); !errors.Is(err, ErrUntrusted) {
		t.Errorf("tampered: %v", err)
	}
	// Without the endorsement, the same release is refused.
	if _, err := Keys(w.rootsOnly).Open(w.release("example-spark", w.fleetKey)); !errors.Is(err, ErrUntrusted) {
		t.Errorf("without the endorsement: %v", err)
	}
}

func TestEndorsementRefused(t *testing.T) {
	w := newEndorsing(t)
	good := w.sign(w.endorsement(), w.root)
	tampered := *good
	tampered.Payload = []byte(strings.Replace(string(good.Payload), "example-*", "zzzzzzz-*", 1))
	// A release's signature is never good for an endorsement.
	asRelease, err := sign(releaseContext, w.endorsement(), w.root)
	if err != nil {
		t.Fatal(err)
	}
	future := w.endorsement()
	future.Issued, future.Expires = during.Add(2*ClockAhead), during.Add(100*24*time.Hour)
	for name, c := range map[string]struct {
		e    *Envelope
		want string
	}{
		// Such as one that the service made with a key of its own.
		"untrusted signer": {w.sign(w.endorsement(), w.stranger), "not signed by a trusted key"},
		"tampered":         {&tampered, "not signed by a trusted key"},
		"other context":    {asRelease, "not signed by a trusted key"},
		"issued later":     {w.sign(future, w.root), "has yet to come"},
	} {
		tr, err := w.trust(during, c.e)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := tr.Open(w.release("example-spark", w.fleetKey)); !errors.Is(err, ErrUntrusted) {
			t.Errorf("%s: release accepted: %v", name, err)
		}
	}
}

func TestEndorsedKeyEndorsesNothing(t *testing.T) {
	w := newEndorsing(t)
	strangerPub := w.stranger.PublicKey()
	second := w.endorsement()
	second.Key = FormatPublicKey(strangerPub)
	tr, err := w.trust(during, w.sign(w.endorsement(), w.root), w.sign(second, w.fleetKey))
	if err == nil {
		t.Error("an endorsed key endorsed another")
	}
	if _, err := tr.Open(w.release("example-spark", w.stranger)); !errors.Is(err, ErrUntrusted) {
		t.Errorf("release of the key endorsed by an endorsed key: %v", err)
	}
	// Nor does it sign an update.
	if _, err := OpenUpdate(w.updateBy(t, w.fleetKey), tr.Roots()); !errors.Is(err, ErrUntrusted) {
		t.Errorf("update: %v", err)
	}
}

func (w *endorsing) updateBy(t *testing.T, key *mldsa.PrivateKey) *Envelope {
	t.Helper()
	e, err := SignUpdate(update(), key)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestEndorsementScope(t *testing.T) {
	w := newEndorsing(t)
	en := w.endorsement()
	en.Fleets = []string{"https://Other.example.org/"}
	other := w.sign(en, w.root)
	for name, c := range map[string]struct {
		es   []*Envelope
		rel  string
		at   time.Time
		want string
	}{
		"name":        {[]*Envelope{w.sign(w.endorsement(), w.root)}, "upstream-spark", during, "may sign only releases named example-*, other until 2028-01-01"},
		"prefix only": {[]*Envelope{w.sign(w.endorsement(), w.root)}, "othe", during, "may sign only"},
		"expired":     {[]*Envelope{w.sign(w.endorsement(), w.root)}, "example-spark", issued.Add(366 * 24 * time.Hour), "expired on 2028-01-01"},
		"other fleet": {[]*Envelope{other}, "example-spark", during, "is for other fleets"},
	} {
		tr, err := w.trust(c.at, c.es...)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tr.Open(w.release(c.rel, w.fleetKey)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The address is compared as a service's.
	en.Fleets = []string{"https://FLEET.example.org/"}
	tr, _ := w.trust(during, w.sign(en, w.root))
	if _, err := tr.Open(w.release("example-spark", w.fleetKey)); err != nil {
		t.Errorf("same fleet: %v", err)
	}
	// A service that does not know its address checks no fleet.
	got, _ := OpenEndorsements([]*Envelope{other}, w.rootsOnly, during)
	if _, err := NewTrust(w.rootsOnly, "", during, got...).Open(w.release("example-spark", w.fleetKey)); err != nil {
		t.Errorf("no fleet: %v", err)
	}
}

func TestRevocation(t *testing.T) {
	w := newEndorsing(t)
	endorsed := w.sign(w.endorsement(), w.root)
	revoke := &Endorsement{Format: EndorsementFormat, Key: FormatPublicKey(w.fleetPub), Issued: issued.Add(24 * time.Hour), Revoked: true}
	revoked := w.sign(revoke, w.root)
	// In either order; the later one wins.
	for _, es := range [][]*Envelope{{endorsed, revoked}, {revoked, endorsed}} {
		tr, err := w.trust(during, es...)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tr.Open(w.release("example-spark", w.fleetKey)); err == nil || !strings.Contains(err.Error(), "was withdrawn on 2027-01-02") {
			t.Errorf("revoked: %v", err)
		}
		// What a host keeps is the revocation, so the endorsement cannot be
		// sent to it again.
		if kept := tr.Envelopes(); len(kept) != 1 || kept[0] != revoked {
			t.Errorf("kept %d", len(kept))
		}
	}
	// One issued at the same time as the revocation loses to it.
	same := w.endorsement()
	same.Issued = revoke.Issued
	if tr, _ := w.trust(during, w.sign(same, w.root), revoked); tr.Endorsed()[0].Envelope != revoked {
		t.Error("an endorsement issued with the revocation won")
	}
	// A later endorsement endorses again.
	again := w.endorsement()
	again.Issued = issued.Add(48 * time.Hour)
	tr, _ := w.trust(during, endorsed, revoked, w.sign(again, w.root))
	if _, err := tr.Open(w.release("example-spark", w.fleetKey)); err != nil {
		t.Errorf("endorsed again: %v", err)
	}
	// A revocation by a key the host does not trust changes nothing.
	tr, _ = w.trust(during, endorsed, w.sign(revoke, w.stranger))
	if _, err := tr.Open(w.release("example-spark", w.fleetKey)); err != nil {
		t.Errorf("stranger's revocation: %v", err)
	}
}

func TestEndorsementValidate(t *testing.T) {
	w := newEndorsing(t)
	for name, f := range map[string]func(*Endorsement){
		"format":       func(en *Endorsement) { en.Format = 2 },
		"key":          func(en *Endorsement) { en.Key = "ml-dsa-87:AAAA" },
		"no issue":     func(en *Endorsement) { en.Issued = time.Time{} },
		"no names":     func(en *Endorsement) { en.Names = nil },
		"every name":   func(en *Endorsement) { en.Names = []string{"*"} },
		"bad name":     func(en *Endorsement) { en.Names = []string{"Example"} },
		"star inside":  func(en *Endorsement) { en.Names = []string{"ex*ample"} },
		"no expiry":    func(en *Endorsement) { en.Expires = time.Time{} },
		"too long":     func(en *Endorsement) { en.Expires = en.Issued.Add(MaxEndorsement + time.Second) },
		"backwards":    func(en *Endorsement) { en.Expires = en.Issued },
		"http fleet":   func(en *Endorsement) { en.Fleets = []string{"http://fleet.example.org"} },
		"fleet query":  func(en *Endorsement) { en.Fleets = []string{"https://fleet.example.org/?a=b"} },
		"note lines":   func(en *Endorsement) { en.Note = "a\nb" },
		"note format":  func(en *Endorsement) { en.Note = "Example \u202eelpmaxE" },
		"note joiner":  func(en *Endorsement) { en.Note = "Exa\u200bmple" },
		"revoke names": func(en *Endorsement) { en.Revoked = true },
	} {
		en := w.endorsement()
		f(en)
		if err := en.Validate(); err == nil {
			t.Errorf("%s: valid", name)
		}
		if _, err := SignEndorsement(en, w.root); err == nil {
			t.Errorf("%s: signed", name)
		}
	}
	en := w.endorsement()
	en.Expires = en.Issued.Add(MaxEndorsement)
	if err := en.Validate(); err != nil {
		t.Error(err)
	}
}

func TestTrustAt(t *testing.T) {
	w := newEndorsing(t)
	tr, _ := w.trust(during, w.sign(w.endorsement(), w.root))
	before := tr.Effect()
	later := tr.At(issued.Add(400 * 24 * time.Hour))
	if later.Effect() == before || later.Effect() != "" {
		t.Errorf("effect after expiry: %q", later.Effect())
	}
	if _, err := later.Open(w.release("example-spark", w.fleetKey)); err == nil {
		t.Error("accepted after expiry")
	}
	if _, err := tr.Open(w.release("example-spark", w.fleetKey)); err != nil {
		t.Errorf("At changed the original: %v", err)
	}
	if a, b := tr.Envelopes(), later.Envelopes(); len(a) != 1 || len(b) != 1 || !a[0].Same(b[0]) {
		t.Error("the envelopes differ")
	}
}

// A revocation is taken whenever it was issued, and one taken before is read
// again even if the clock has gone back since.
func TestEndorsementClockBack(t *testing.T) {
	w := newEndorsing(t)
	later := during.Add(10 * ClockAhead)
	revoke := &Endorsement{Format: EndorsementFormat, Key: FormatPublicKey(w.fleetPub), Issued: later, Revoked: true}
	revoked := w.sign(revoke, w.root)
	tr, err := w.trust(during, w.sign(w.endorsement(), w.root), revoked)
	if err != nil {
		t.Fatalf("a revocation issued later: %v", err)
	}
	if _, err := tr.Open(w.release("example-spark", w.fleetKey)); err == nil || !strings.Contains(err.Error(), "was withdrawn") {
		t.Errorf("revoked: %v", err)
	}
	future := w.endorsement()
	future.Issued, future.Expires = later, later.Add(100*24*time.Hour)
	if _, err := OpenEndorsements([]*Envelope{w.sign(future, w.root)}, w.rootsOnly, during); err == nil {
		t.Error("an endorsement issued later was taken")
	}
	got, err := ReopenEndorsements([]*Envelope{w.sign(future, w.root), revoked, w.sign(w.endorsement(), w.stranger)}, w.rootsOnly)
	if err == nil || len(got) != 2 {
		t.Errorf("reopened %d: %v", len(got), err)
	}
}

func TestFleetAddress(t *testing.T) {
	for in, want := range map[string]string{
		"https://fleet.example.org":            "https://fleet.example.org",
		"https://fleet.example.org/":           "https://fleet.example.org",
		"https://Fleet.Example.ORG":            "https://fleet.example.org",
		"https://fleet.example.org:443":        "https://fleet.example.org",
		"https://fleet.example.org.":           "https://fleet.example.org",
		"https://FLEET.example.org.:443/":      "https://fleet.example.org",
		"https://fleet.example.org:8443":       "https://fleet.example.org:8443",
		"https://fleet.example.org./a/":        "https://fleet.example.org/a",
		"https://[2001:DB8::1]:443":            "https://[2001:db8::1]",
		"https://[2001:db8::1]:8443/":          "https://[2001:db8::1]:8443",
		"http://fleet.example.org":             "",
		"https://":                             "",
		"https://.":                            "",
		"https://user@fleet.example.org":       "",
		"https://fleet.example.org/?a=b":       "",
		"https://fleet.example.org/?":          "",
		"https://fleet.example.org/#a":         "",
		"https://fleet.example.org:443x":       "",
		"fleet.example.org":                    "",
		"https://fleet.example.org:443/path/.": "https://fleet.example.org/path/.",
	} {
		got, err := FleetAddress(in)
		if want == "" {
			if err == nil {
				t.Errorf("%s: %s", in, got)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", in, got, err, want)
		}
	}
	// An endorsement for an address in one form is for the service in another.
	w := newEndorsing(t)
	en := w.endorsement()
	en.Fleets = []string{"https://FLEET.example.org.:443/"}
	if !en.For(fleet) || !en.For("https://fleet.example.org:443") {
		t.Error("not for the same service")
	}
}

// What the service sends leaves out endorsements that have expired, but
// never a revocation.
func TestTrustCurrent(t *testing.T) {
	w := newEndorsing(t)
	other := w.stranger.PublicKey()
	revoke := &Endorsement{Format: EndorsementFormat, Key: FormatPublicKey(other), Issued: issued, Revoked: true}
	revoked := w.sign(revoke, w.root)
	tr, err := w.trust(during, w.sign(w.endorsement(), w.root), revoked)
	if err != nil {
		t.Fatal(err)
	}
	if got := tr.Current(); len(got) != 2 {
		t.Errorf("before expiry: %d", len(got))
	}
	if got := tr.At(issued.Add(400 * 24 * time.Hour)).Current(); len(got) != 1 || got[0] != revoked {
		t.Errorf("after expiry: %d", len(got))
	}
}

// Check reads a release whose key's endorsement has lapsed, and says why it
// is not trusted; one that no endorsement covers is an error.
func TestTrustCheck(t *testing.T) {
	w := newEndorsing(t)
	tr, _ := w.trust(during, w.sign(w.endorsement(), w.root))
	r, d, why, err := tr.At(issued.Add(400 * 24 * time.Hour)).Check(w.release("example-spark", w.fleetKey))
	if err != nil || r == nil || d == nil || !strings.Contains(why, "expired on 2028-01-01") {
		t.Errorf("expired: %v %v %q %v", r, d, why, err)
	}
	if _, _, _, err := tr.Check(w.release("upstream", w.fleetKey)); !errors.Is(err, ErrUntrusted) {
		t.Errorf("other name: %v", err)
	}
	revoke := &Endorsement{Format: EndorsementFormat, Key: FormatPublicKey(w.fleetPub), Issued: during, Revoked: true}
	tr, _ = w.trust(during, w.sign(w.endorsement(), w.root), w.sign(revoke, w.root))
	if _, _, why, err := tr.Check(w.release("upstream", w.fleetKey)); err != nil || !strings.Contains(why, "was withdrawn") {
		t.Errorf("revoked: %q %v", why, err)
	}
	if _, _, why, err := tr.Check(w.release("upstream", w.root)); err != nil || why != "" {
		t.Errorf("own key: %q %v", why, err)
	}
}
