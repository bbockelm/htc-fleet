package release

import (
	"bytes"
	"crypto/mldsa"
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

// Same reports whether o is the same envelope as e.
func (e *Envelope) Same(o *Envelope) bool {
	return e.KeyID == o.KeyID && bytes.Equal(e.Payload, o.Payload) && bytes.Equal(e.Signature, o.Signature)
}

// releaseContext is the signature's context string. It keeps a release
// signature from being valid for anything else.
const releaseContext = "htc-release-v1"

// Digest identifies the release an envelope carries.
func (e *Envelope) Digest() string {
	sum := sha256.Sum256(e.Payload)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Sign validates r and signs it.
func Sign(r *Release, key *mldsa.PrivateKey) (*Envelope, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return sign(releaseContext, r, key)
}

func sign(context string, v any, key *mldsa.PrivateKey) (*Envelope, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	pub := key.PublicKey()
	if pub.Parameters() != mldsa.MLDSA87() {
		return nil, fmt.Errorf("the key is %s, want ML-DSA-87", pub.Parameters())
	}
	signature, err := key.Sign(nil, payload, &mldsa.Options{Context: context})
	if err != nil {
		return nil, err
	}
	return &Envelope{KeyID: KeyID(pub), Payload: payload, Signature: signature}, nil
}

// ErrUntrusted means no trusted key made the signature.
var ErrUntrusted = errors.New("not signed by a trusted key")

// Open verifies e against the trusted keys and only then reads the release.
func Open(e *Envelope, trusted []*mldsa.PublicKey) (*Release, error) {
	var r Release
	if err := open(releaseContext, e, trusted, &r); err != nil {
		return nil, fmt.Errorf("release: %w", err)
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

func open(context string, e *Envelope, trusted []*mldsa.PublicKey, v any) error {
	for _, pub := range trusted {
		if pub.Parameters() != mldsa.MLDSA87() || KeyID(pub) != e.KeyID {
			continue
		}
		if mldsa.Verify(pub, e.Payload, e.Signature, &mldsa.Options{Context: context}) != nil {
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
