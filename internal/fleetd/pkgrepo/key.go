// Package pkgrepo keeps the fleet's apt and dnf repository of htc-zygote: the
// packages that the service has offered, their indexes, and the OpenPGP key
// that signs the indexes.
package pkgrepo

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"errors"
	"fmt"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// KeyBits is the size of a new repository key.
const KeyBits = 4096

// Key is an OpenPGP key that signs a repository's indexes.
type Key struct {
	entity *openpgp.Entity
}

func signingConfig(now time.Time) *packet.Config {
	return &packet.Config{DefaultHash: crypto.SHA512, Time: func() time.Time { return now }}
}

// NewKey makes an RSA key of bits with one user ID and no subkeys, which
// certifies and signs and never expires.
func NewKey(name, comment string, bits int) (*Key, error) {
	priv, err := rsa.GenerateKey(nil, bits) //nolint:staticcheck // the reader is ignored
	if err != nil {
		return nil, err
	}
	// RFC 9580 has p < q. OpenPGP writes Primes[1] as p.
	if priv.Primes[0].Cmp(priv.Primes[1]) < 0 {
		priv.Primes[0], priv.Primes[1] = priv.Primes[1], priv.Primes[0]
		priv.Precomputed = rsa.PrecomputedValues{}
		priv.Precompute()
	}
	now := time.Now().Truncate(time.Second)
	cfg := signingConfig(now)
	primary := packet.NewSignerPrivateKey(now, priv)
	e := &openpgp.Entity{PrimaryKey: &primary.PublicKey, PrivateKey: primary, Identities: map[string]*openpgp.Identity{}}
	if err := e.AddUserId(name, comment, "", cfg); err != nil {
		return nil, err
	}
	return &Key{entity: e}, nil
}

// ParseKey reads what Private wrote.
func ParseKey(armored []byte) (*Key, error) {
	list, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(armored))
	if err != nil {
		return nil, fmt.Errorf("the repository key: %w", err)
	}
	if len(list) != 1 || list[0].PrivateKey == nil || list[0].PrivateKey.Encrypted {
		return nil, errors.New("the repository key is not one unencrypted private key")
	}
	k := &Key{entity: list[0]}
	if _, ok := k.entity.SigningKey(time.Now()); !ok {
		return nil, errors.New("the repository key cannot sign")
	}
	return k, nil
}

// Private is the key with its private part, armored.
func (k *Key) Private() ([]byte, error) {
	var b bytes.Buffer
	w, err := armor.Encode(&b, openpgp.PrivateKeyType, nil)
	if err != nil {
		return nil, err
	}
	if err := k.entity.SerializePrivateWithoutSigning(w, nil); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}

// Public is the public key, armored.
func (k *Key) Public() []byte {
	var b bytes.Buffer
	w, _ := armor.Encode(&b, openpgp.PublicKeyType, nil) // writes to memory
	_ = k.entity.Serialize(w)                            // likewise
	_ = w.Close()
	b.WriteByte('\n')
	return b.Bytes()
}

// Fingerprint is the key's fingerprint, in uppercase hex.
func (k *Key) Fingerprint() string { return fmt.Sprintf("%X", k.entity.PrimaryKey.Fingerprint) }

// UserID is the key's user ID.
func (k *Key) UserID() string {
	if id := k.entity.PrimaryIdentity(); id != nil {
		return id.Name
	}
	return ""
}

// Entity is the key, for checking signatures.
func (k *Key) Entity() *openpgp.Entity { return k.entity }

// SignDetached returns an armored signature of data, as repomd.xml.asc and
// Release.gpg are.
func (k *Key) SignDetached(data []byte) ([]byte, error) {
	var b bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&b, k.entity, bytes.NewReader(data), signingConfig(time.Now())); err != nil {
		return nil, err
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}

// ClearSign returns data signed in the clear, as InRelease is.
func (k *Key) ClearSign(data []byte) ([]byte, error) {
	var b bytes.Buffer
	w, err := clearsign.Encode(&b, k.entity.PrivateKey, signingConfig(time.Now()))
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}
