package seal

import (
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
)

// wrapInfo is the HKDF label that derives, from a signing key, the key under
// which the database KEK is kept. It differs from every other label derived
// from the same keys: HTCondor's own ("master jwt") and the KEK file's.
const wrapInfo = "htc-fleetd/db-kek-wrap/v1"

// WrapVersion is the format of a Wrap: AES-256-GCM under HKDF-SHA256 with
// wrapInfo, which it authenticates. A database keeps it beside each.
const WrapVersion = 1

// wrapSaltBytes is the length of each wrapping's own salt.
const wrapSaltBytes = 16

// SigningKey is an HTCondor signing key. ID names it in messages; Material is
// the key itself, unscrambled.
type SigningKey struct {
	ID       string
	Material []byte
}

// Wrap is the database KEK encrypted under one signing key: AES-256-GCM under
// HKDF-SHA256(the key, Salt, "htc-fleetd/db-kek-wrap/v1").
type Wrap struct {
	KeyID   string
	Salt    []byte
	Nonce   []byte
	Wrapped []byte
}

// ErrNoKey is that none of the available signing keys opens a wrapping.
var ErrNoKey = errors.New("no available signing key opens the database KEK")

func wrapKey(material, salt []byte) ([]byte, error) {
	if len(material) == 0 {
		return nil, errors.New("the signing key is empty")
	}
	return hkdf.Key(sha256.New, material, salt, wrapInfo, KeyBytes)
}

// WrapKEK encrypts the database KEK under k, with a fresh salt.
func WrapKEK(kek []byte, k SigningKey) (Wrap, error) {
	salt := make([]byte, wrapSaltBytes)
	_, _ = rand.Read(salt) // never fails
	wk, err := wrapKey(k.Material, salt)
	if err != nil {
		return Wrap{}, fmt.Errorf("signing key %q: %w", k.ID, err)
	}
	defer clear(wk)
	a, err := newGCM(wk)
	if err != nil {
		return Wrap{}, err
	}
	nonce := make([]byte, nonceSize)
	_, _ = rand.Read(nonce) // never fails
	return Wrap{KeyID: k.ID, Salt: salt, Nonce: nonce, Wrapped: a.Seal(nil, nonce, kek, []byte(wrapInfo))}, nil
}

// UnwrapKEK recovers the database KEK from wrappings with any of keys. Each
// key is tried on each wrapping, so a key whose file was renamed still opens
// its own. opened[i] says whether keys[i] opened at least one, which tells the
// caller which keys still need a wrapping of their own.
//
// It returns ErrNoKey if nothing opens, and an error if two wrappings hold
// different keys: there is supposed to be one, and either could be the one
// that nothing is encrypted under.
func UnwrapKEK(wraps []Wrap, keys []SigningKey) (kek []byte, opened []bool, err error) {
	opened = make([]bool, len(keys))
	for i, k := range keys {
		for _, w := range wraps {
			got, err := unwrap(w, k)
			if err != nil {
				continue
			}
			opened[i] = true
			if kek == nil {
				kek = got
				continue
			}
			same := subtle.ConstantTimeCompare(kek, got) == 1
			clear(got)
			if !same {
				clear(kek)
				return nil, nil, fmt.Errorf("the database holds two different KEKs (one opened by signing key %q); "+
					"refusing to choose between them", k.ID)
			}
		}
	}
	if kek == nil {
		return nil, opened, ErrNoKey
	}
	return kek, opened, nil
}

func unwrap(w Wrap, k SigningKey) ([]byte, error) {
	wk, err := wrapKey(k.Material, w.Salt)
	if err != nil {
		return nil, err
	}
	defer clear(wk)
	a, err := newGCM(wk)
	if err != nil {
		return nil, err
	}
	if len(w.Nonce) != a.NonceSize() {
		return nil, errors.New("bad nonce")
	}
	got, err := a.Open(nil, w.Nonce, w.Wrapped, []byte(wrapInfo))
	if err != nil {
		return nil, err
	}
	if len(got) != KeyBytes {
		return nil, errors.New("wrong length")
	}
	return got, nil
}
