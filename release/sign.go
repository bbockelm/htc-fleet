package release

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Envelope carries a release as the exact bytes that were signed.
type Envelope struct {
	KeyID     string `json:"key_id"`
	Payload   []byte `json:"payload"`
	Signature []byte `json:"signature"`
}

// signedPrefix keeps a release signature from being valid for anything else.
const signedPrefix = "htc-release-v1\n"

// KeyID names a public key.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// Digest identifies the release an envelope carries.
func (e *Envelope) Digest() string {
	sum := sha256.Sum256(e.Payload)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Sign validates r and signs it.
func Sign(r *Release, key ed25519.PrivateKey) (*Envelope, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return sign(signedPrefix, r, key)
}

func sign(prefix string, v any, key ed25519.PrivateKey) (*Envelope, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	pub, ok := key.Public().(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("not an ed25519 key")
	}
	return &Envelope{
		KeyID:     KeyID(pub),
		Payload:   payload,
		Signature: ed25519.Sign(key, append([]byte(prefix), payload...)),
	}, nil
}

// ErrUntrusted means no trusted key made the signature.
var ErrUntrusted = errors.New("not signed by a trusted key")

// Open verifies e against the trusted keys and only then reads the release.
func Open(e *Envelope, trusted []ed25519.PublicKey) (*Release, error) {
	var r Release
	if err := open(signedPrefix, e, trusted, &r); err != nil {
		return nil, fmt.Errorf("release: %w", err)
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

func open(prefix string, e *Envelope, trusted []ed25519.PublicKey, v any) error {
	for _, pub := range trusted {
		if len(pub) != ed25519.PublicKeySize || KeyID(pub) != e.KeyID {
			continue
		}
		if !ed25519.Verify(pub, append([]byte(prefix), e.Payload...), e.Signature) {
			return ErrUntrusted
		}
		return decode(e.Payload, v)
	}
	return ErrUntrusted
}

// decode refuses unknown fields: one this version does not know might be a
// restriction it would fail to apply.
func decode(payload []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}
	return nil
}
