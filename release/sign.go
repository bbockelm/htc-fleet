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
	payload, err := json.Marshal(r)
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
		Signature: ed25519.Sign(key, append([]byte(signedPrefix), payload...)),
	}, nil
}

// ErrUntrusted means no trusted key made the signature.
var ErrUntrusted = errors.New("release is not signed by a trusted key")

// Open verifies e against the trusted keys and only then reads the release.
func Open(e *Envelope, trusted []ed25519.PublicKey) (*Release, error) {
	for _, pub := range trusted {
		if len(pub) != ed25519.PublicKeySize || KeyID(pub) != e.KeyID {
			continue
		}
		if !ed25519.Verify(pub, append([]byte(signedPrefix), e.Payload...), e.Signature) {
			return nil, ErrUntrusted
		}
		return decode(e.Payload)
	}
	return nil, ErrUntrusted
}

// decode refuses unknown fields: one this version does not know might be a
// restriction it would fail to apply.
func decode(payload []byte) (*Release, error) {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	var r Release
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("reading the release: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("reading the release: trailing data")
	}
	return &r, r.Validate()
}
