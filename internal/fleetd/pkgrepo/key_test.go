package pkgrepo

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
)

var (
	testKeyOnce sync.Once
	testKey     *Key
	testKeyErr  error
)

// newTestKey returns one key for all tests: making one takes a while.
func newTestKey(t *testing.T) *Key {
	t.Helper()
	testKeyOnce.Do(func() { testKey, testKeyErr = NewKey("htc-fleet repository", "fleet.example.org", 2048) })
	if testKeyErr != nil {
		t.Fatal(testKeyErr)
	}
	return testKey
}

func TestKeyRoundTrip(t *testing.T) {
	k := newTestKey(t)
	if got := k.UserID(); got != "htc-fleet repository (fleet.example.org)" {
		t.Errorf("user ID %q", got)
	}
	priv, err := k.Private()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(priv, []byte("-----BEGIN PGP PRIVATE KEY BLOCK-----")) {
		t.Errorf("private: %.40s", priv)
	}
	back, err := ParseKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	if back.Fingerprint() != k.Fingerprint() || len(k.Fingerprint()) != 40 {
		t.Errorf("fingerprints %s, %s", back.Fingerprint(), k.Fingerprint())
	}
	// The public key has no private part, and nothing parses it as one.
	pub := k.Public()
	if !bytes.HasPrefix(pub, []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----")) || bytes.Contains(pub, []byte("PRIVATE")) {
		t.Errorf("public: %s", pub)
	}
	if _, err := ParseKey(pub); err == nil {
		t.Error("a public key is taken for a private one")
	}
	if _, err := ParseKey([]byte("junk")); err == nil {
		t.Error("junk is taken for a key")
	}
	list, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(pub))
	if err != nil || len(list) != 1 || list[0].PrivateKey != nil || len(list[0].Subkeys) != 0 {
		t.Fatalf("public key: %v, %v", list, err)
	}
	if _, ok := list[0].SigningKey(list[0].PrimaryKey.CreationTime); !ok {
		t.Error("the public key cannot sign")
	}
}

func TestSignatures(t *testing.T) {
	k := newTestKey(t)
	other, err := NewKey("other", "", 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyring := func(k *Key) openpgp.EntityList {
		list, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(k.Public()))
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	data := []byte("Origin: htc-fleet\nDate: Fri, 18 Dec 2026 00:00:00 UTC\n- a line with a dash\n")
	sig, err := k.SignDetached(data)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(sig, []byte("-----BEGIN PGP SIGNATURE-----")) {
		t.Errorf("detached: %s", sig)
	}
	if _, err := openpgp.CheckArmoredDetachedSignature(keyring(k), bytes.NewReader(data), bytes.NewReader(sig), nil); err != nil {
		t.Errorf("detached: %v", err)
	}
	if _, err := openpgp.CheckArmoredDetachedSignature(keyring(other), bytes.NewReader(data), bytes.NewReader(sig), nil); err == nil {
		t.Error("detached: another key's")
	}
	changed := append(bytes.Clone(data), ' ')
	if _, err := openpgp.CheckArmoredDetachedSignature(keyring(k), bytes.NewReader(changed), bytes.NewReader(sig), nil); err == nil {
		t.Error("detached: changed data")
	}

	signed, err := k.ClearSign(data)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(signed), "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\n") {
		t.Errorf("clearsigned: %s", signed)
	}
	b, rest := clearsign.Decode(signed)
	if b == nil || len(bytes.TrimSpace(rest)) != 0 {
		t.Fatalf("clearsigned: %q", signed)
	}
	if !bytes.Equal(b.Plaintext, bytes.TrimSuffix(data, []byte("\n"))) && !bytes.Equal(b.Plaintext, data) {
		t.Errorf("plaintext %q", b.Plaintext)
	}
	if _, err := b.VerifySignature(keyring(k), nil); err != nil {
		t.Errorf("clearsigned: %v", err)
	}
	if _, err := b.VerifySignature(keyring(other), nil); err == nil {
		t.Error("clearsigned: another key's")
	}
	tampered := bytes.Replace(signed, []byte("Origin: htc-fleet"), []byte("Origin: htc-fleeT"), 1)
	if tb, _ := clearsign.Decode(tampered); tb == nil {
		t.Fatal("tampered does not decode")
	} else if _, err := tb.VerifySignature(keyring(k), nil); err == nil {
		t.Error("clearsigned: changed text")
	}
}
