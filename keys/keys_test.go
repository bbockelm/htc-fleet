package keys

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
)

func TestPackageKeys(t *testing.T) {
	keys := PackageKeys()
	if len(keys) == 0 || keys[0].Name != "htc-fleet-packages.asc" {
		t.Fatalf("keys: %v", keys)
	}
	for _, k := range keys {
		if !strings.HasPrefix(k.Name, "htc-fleet-packages") || !strings.HasSuffix(k.Name, ".asc") {
			t.Errorf("%s: the name", k.Name)
		}
		list, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(k.Armored))
		if err != nil || len(list) != 1 {
			t.Errorf("%s: %d keys, %v", k.Name, len(list), err)
			continue
		}
		if list[0].PrivateKey != nil {
			t.Errorf("%s holds a private key", k.Name)
		}
		if _, ok := list[0].SigningKey(time.Now()); !ok {
			t.Errorf("%s has no key that signs", k.Name)
		}
	}
}
