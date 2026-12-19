package pkgrepo

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
)

func testdata(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name) //nolint:gosec // the test names it
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func releaseKey(t *testing.T) openpgp.EntityList {
	t.Helper()
	keys, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(testdata(t, "test-key.asc")))
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func TestRPMSigned(t *testing.T) {
	keys := releaseKey(t)
	now := time.Now()
	for name, want := range map[string]bool{"signed.rpm": true, "unsigned.rpm": false, "other.rpm": false} {
		got, err := RPMSigned(bytes.NewReader(testdata(t, name)), keys, now)
		if err != nil || got != want {
			t.Errorf("%s: %v, %v; want %v", name, got, err, want)
		}
	}
	if got, err := RPMSigned(bytes.NewReader(testdata(t, "signed.rpm")), nil, now); got || err != nil {
		t.Errorf("without keys: %v, %v", got, err)
	}
	// The repository key, which signed no package.
	k := newTestKey(t)
	if got, err := RPMSigned(bytes.NewReader(testdata(t, "signed.rpm")), openpgp.EntityList{k.Entity()}, now); got || err != nil {
		t.Errorf("another key: %v, %v", got, err)
	}
}

// The signature covers the header: a package whose header changed after the
// signing is not signed.
func TestRPMSignedHeaderChanged(t *testing.T) {
	keys := releaseKey(t)
	data := testdata(t, "signed.rpm")
	// The main header starts after the lead and the padded signature header.
	n := binary.BigEndian.Uint32(data[rpmLeadSize+8:])
	size := binary.BigEndian.Uint32(data[rpmLeadSize+12:])
	sigLen := 16 + 16*int(n) + int(size)
	main := rpmLeadSize + sigLen + (8-sigLen%8)%8
	if !bytes.Equal(data[main:main+8], rpmHeaderMagic) {
		t.Fatalf("no header at %d", main)
	}
	for _, at := range []int{main + 20, len(data) - 600} {
		changed := bytes.Clone(data)
		changed[at] ^= 1
		if got, _ := RPMSigned(bytes.NewReader(changed), keys, time.Now()); got {
			t.Errorf("a change at %d of %d is not seen", at, len(data))
		}
	}
	// Changes in the payload, after the header, are rpm's digests to find.
	if got, err := RPMSigned(bytes.NewReader(data), keys, time.Now()); !got || err != nil {
		t.Errorf("unchanged: %v, %v", got, err)
	}
}

func TestRPMSignedRefusesOtherFiles(t *testing.T) {
	for name, data := range map[string][]byte{
		"a deb":     testdata(t, "test.deb"),
		"empty":     nil,
		"truncated": testdata(t, "signed.rpm")[:rpmLeadSize+20],
	} {
		if got, err := RPMSigned(bytes.NewReader(data), releaseKey(t), time.Now()); got || err == nil {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
	huge := bytes.Clone(testdata(t, "unsigned.rpm"))
	binary.BigEndian.PutUint32(huge[rpmLeadSize+12:], rpmMaxData+1)
	if _, err := RPMSigned(bytes.NewReader(huge), releaseKey(t), time.Now()); err == nil {
		t.Error("a huge header is read")
	}
}
