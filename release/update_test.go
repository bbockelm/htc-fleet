package release

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
)

func update() *Update {
	return &Update{Format: Format, Version: "v1.2.0", Epoch: 3, Builds: map[string]string{
		"linux/amd64": strings.Repeat("a", 64),
		"linux/arm64": strings.Repeat("b", 64),
	}}
}

func TestUpdateSignatures(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	e, err := SignUpdate(update(), key)
	if err != nil {
		t.Fatal(err)
	}
	got, err := OpenUpdate(e, []ed25519.PublicKey{other, pub})
	if err != nil || got.Builds["linux/arm64"] != strings.Repeat("b", 64) || got.Epoch != 3 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := OpenUpdate(e, []ed25519.PublicKey{other}); !errors.Is(err, ErrUntrusted) {
		t.Errorf("other key: %v", err)
	}
	changed := *e
	changed.Payload = []byte(strings.Replace(string(e.Payload), "bbbb", "cccc", 1))
	if _, err := OpenUpdate(&changed, []ed25519.PublicKey{pub}); !errors.Is(err, ErrUntrusted) {
		t.Errorf("changed payload: %v", err)
	}
	// One kind of signature is never good for the other.
	if _, err := Open(e, []ed25519.PublicKey{pub}); !errors.Is(err, ErrUntrusted) {
		t.Errorf("update opened as a release: %v", err)
	}
	asRelease, err := sign(signedPrefix, update(), key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenUpdate(asRelease, []ed25519.PublicKey{pub}); !errors.Is(err, ErrUntrusted) {
		t.Errorf("release opened as an update: %v", err)
	}
}

func TestUpdateValidate(t *testing.T) {
	if err := update().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Update){
		"format":     func(u *Update) { u.Format = 2 },
		"version":    func(u *Update) { u.Version = "v1 $(id)" },
		"no version": func(u *Update) { u.Version = "" },
		"epoch":      func(u *Update) { u.Epoch = -1 },
		"no builds":  func(u *Update) { u.Builds = nil },
		"platform":   func(u *Update) { u.Builds["linux/../x"] = strings.Repeat("a", 64) },
		"short sum":  func(u *Update) { u.Builds["linux/arm64"] = "abc" },
		"upper case": func(u *Update) { u.Builds["linux/arm64"] = strings.Repeat("A", 64) },
	} {
		u := update()
		change(u)
		if u.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
