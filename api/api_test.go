package api

import (
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestKeyThumbprint(t *testing.T) {
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), make([]byte, mldsa.PrivateKeySize))
	if err != nil {
		t.Fatal(err)
	}
	// encoding/json sorts a map's keys, which is the order RFC 7638 wants.
	jwk, err := json.Marshal(map[string]string{
		"kty": "AKP",
		"alg": AssertionAlg,
		"pub": base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(jwk)
	if got, want := KeyThumbprint(key.PublicKey()), base64.RawURLEncoding.EncodeToString(sum[:]); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
