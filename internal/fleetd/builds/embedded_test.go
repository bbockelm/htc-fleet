//go:build embed_zygote

package builds

import (
	"bytes"
	"crypto/mldsa"
	"debug/elf"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/bbockelm/htc-zygote/release"
)

func embeddedSet(t *testing.T) *Set {
	t.Helper()
	files, err := embedded()
	if err != nil {
		t.Fatal(err)
	}
	return newSet(files)
}

func TestEmbedded_ZygoteBuilds(t *testing.T) {
	all, err := embeddedSet(t).All()
	if err != nil {
		t.Fatal(err)
	}
	for arch, want := range map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64} {
		b := all[arch]
		if b == nil {
			t.Errorf("there is no build for %s", arch)
			continue
		}
		f, err := elf.NewFile(bytes.NewReader(b.body))
		if err != nil {
			t.Errorf("%s: %v", arch, err)
			continue
		}
		if f.Machine != want {
			t.Errorf("the build for %s is for %v", arch, f.Machine)
		}
	}
}

// FLEETD_TEST_RELEASE_KEY is the public key that signed the update, as
// htc-release keygen writes it, or the name of its file. With it, the
// signature is checked too.
func TestEmbedded_Update(t *testing.T) {
	s := embeddedSet(t)
	e, all, err := s.readUpdate()
	if err != nil || e == nil {
		t.Fatalf("%v %v", e, err)
	}
	var u release.Update
	if err := json.Unmarshal(e.Payload, &u); err != nil {
		t.Fatal(err)
	}
	if err := u.Validate(); err != nil {
		t.Error(err)
	}
	if err := matches(&u, all); err != nil {
		t.Error(err)
	}
	text := os.Getenv("FLEETD_TEST_RELEASE_KEY")
	if text == "" {
		t.Log("FLEETD_TEST_RELEASE_KEY is not set, so the signature was not checked")
		return
	}
	if !strings.Contains(text, ":") {
		data, err := os.ReadFile(text) //nolint:gosec // whoever runs the test names the file
		if err != nil {
			t.Fatal(err)
		}
		text = string(data)
	}
	pub, err := release.ParsePublicKey(text)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update([]*mldsa.PublicKey{pub}); err != nil {
		t.Error(err)
	}
}
