package release

import (
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
)

// Every key in this module, a release key or a host's, is ML-DSA-87.

// keyPrefix names the algorithm in a public key's written form.
const keyPrefix = "ml-dsa-87:"

// GenerateKey makes a signing key.
func GenerateKey() (*mldsa.PrivateKey, error) {
	return mldsa.GenerateKey(mldsa.MLDSA87())
}

// FormatPublicKey writes a public key on one line: "ml-dsa-87:" and base64.
func FormatPublicKey(pub *mldsa.PublicKey) string {
	return keyPrefix + base64.StdEncoding.EncodeToString(pub.Bytes())
}

// ParsePublicKey reads what FormatPublicKey writes.
func ParsePublicKey(s string) (*mldsa.PublicKey, error) {
	encoded, ok := strings.CutPrefix(strings.TrimSpace(s), keyPrefix)
	if !ok {
		return nil, errors.New("a public key starts with " + keyPrefix)
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	return mldsa.NewPublicKey(mldsa.MLDSA87(), raw)
}

// Fingerprint is a public key's SHA-256, for people to compare.
func Fingerprint(pub *mldsa.PublicKey) string {
	sum := sha256.Sum256(pub.Bytes())
	return hex.EncodeToString(sum[:])
}

// KeyID names a public key.
func KeyID(pub *mldsa.PublicKey) string {
	return Fingerprint(pub)[:16]
}
