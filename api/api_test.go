package api

import (
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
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

// Settings are new: an older host leaves them out, and an older service
// ignores them, as it ignores every member that it does not know.
func TestStatusSettingsAreOptional(t *testing.T) {
	b, err := json.Marshal(Status{})
	if err != nil || strings.Contains(string(b), "settings") {
		t.Errorf("without settings: %s %v", b, err)
	}
	var st Status
	if err := json.Unmarshal([]byte(`{"generation":"g","settings":{"file":"/etc/x","origins":{"allow":"file"},"allow":{"images":["a/"],"later":1},"later":2}}`), &st); err != nil {
		t.Fatal(err)
	}
	if st.Settings == nil || st.Settings.File != "/etc/x" || st.Settings.Origins["allow"] != FromFile || st.Settings.Allow.Images[0] != "a/" {
		t.Errorf("%+v", st.Settings)
	}
}
