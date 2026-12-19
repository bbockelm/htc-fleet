package pkgrepo

import (
	"bytes"
	"crypto"
	"encoding/base64"
	"encoding/binary"
	"os"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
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

func TestCheckRPM(t *testing.T) {
	keys := releaseKey(t)
	now := time.Now()
	for name, want := range map[string]RPMSignature{"signed.rpm": KeySignature, "unsigned.rpm": NoSignature, "other.rpm": OtherSignature} {
		got, err := CheckRPM(bytes.NewReader(testdata(t, name)), keys, now)
		if err != nil || got != want {
			t.Errorf("%s: %v, %v; want %v", name, got, err, want)
		}
	}
	if got, err := CheckRPM(bytes.NewReader(testdata(t, "signed.rpm")), nil, now); got != OtherSignature || err != nil {
		t.Errorf("without keys: %v, %v", got, err)
	}
	// The repository key, which signed no package.
	k := newTestKey(t)
	if got, err := CheckRPM(bytes.NewReader(testdata(t, "signed.rpm")), openpgp.EntityList{k.Entity()}, now); got != OtherSignature || err != nil {
		t.Errorf("another key: %v, %v", got, err)
	}
}

// A signature that a key made before it expired holds after the key
// expires, as rpm has it; one made after, or by a revoked key, does not.
func TestCheckRPMExpiredKey(t *testing.T) {
	signed := testdata(t, "signed.rpm")
	_, _, raw, err := rpmHeader(bytes.NewReader(signed[rpmLeadSize:]))
	if err != nil {
		t.Fatal(err)
	}
	main := signed[rpmLeadSize+len(raw)+(8-len(raw)%8)%8:]
	_, _, header, err := rpmHeader(bytes.NewReader(main))
	if err != nil {
		t.Fatal(err)
	}
	// An RPM with a signature made at a time by a key.
	rpmAt := func(priv *packet.PrivateKey, at time.Time) []byte {
		t.Helper()
		sig := &packet.Signature{Version: 4, SigType: packet.SigTypeBinary, PubKeyAlgo: priv.PubKeyAlgo, Hash: crypto.SHA256,
			CreationTime: at, IssuerKeyId: &priv.KeyId}
		h, err := sig.PrepareSign(nil)
		if err != nil {
			t.Fatal(err)
		}
		h.Write(header)
		var out bytes.Buffer
		if err := sig.Sign(h, priv, nil); err != nil {
			t.Fatal(err)
		}
		if err := sig.Serialize(&out); err != nil {
			t.Fatal(err)
		}
		return withSignatures(signed[:rpmLeadSize], []rpmEntry{{rpmSigRSA, rpmTypeBin, 0, uint32(out.Len())}}, out.Bytes(), main) //nolint:gosec // a few
	}
	then := time.Now().Add(-48 * time.Hour)
	before, after := then.Add(time.Minute), then.Add(2*time.Hour)
	expiring := &packet.Config{Time: func() time.Time { return then }, KeyLifetimeSecs: 3600, Algorithm: packet.PubKeyAlgoEdDSA}

	// The primary key expires.
	key, err := openpgp.NewEntity("expiring", "", "", expiring)
	if err != nil {
		t.Fatal(err)
	}
	keys := openpgp.EntityList{key}
	check := func(what string, rpm []byte, want RPMSignature) {
		t.Helper()
		if got, err := CheckRPM(bytes.NewReader(rpm), keys, time.Now()); got != want || err != nil {
			t.Errorf("%s: %v, %v; want %v", what, got, err, want)
		}
	}
	check("made before the key expired", rpmAt(key.PrivateKey, before), KeySignature)
	check("made after the key expired", rpmAt(key.PrivateKey, after), OtherSignature)
	check("made before the key was", rpmAt(key.PrivateKey, then.Add(-time.Hour)), OtherSignature)

	// The signing subkey expires, and the primary key does not.
	key, err = openpgp.NewEntity("lasting", "", "", &packet.Config{Time: expiring.Time, Algorithm: packet.PubKeyAlgoEdDSA})
	if err != nil {
		t.Fatal(err)
	}
	if err := key.AddSigningSubkey(expiring); err != nil {
		t.Fatal(err)
	}
	keys = openpgp.EntityList{key}
	sub := key.Subkeys[len(key.Subkeys)-1].PrivateKey
	check("made before the subkey expired", rpmAt(sub, before), KeySignature)
	check("made after the subkey expired", rpmAt(sub, after), OtherSignature)
	check("by the primary key, after", rpmAt(key.PrivateKey, after), KeySignature)

	if err := key.RevokeKey(packet.KeyCompromised, "", expiring); err != nil {
		t.Fatal(err)
	}
	check("by a revoked key", rpmAt(sub, before), OtherSignature)
}

// The signature covers the header: a package whose header changed after the
// signing is not signed.
func TestCheckRPMHeaderChanged(t *testing.T) {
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
		if got, _ := CheckRPM(bytes.NewReader(changed), keys, time.Now()); got == KeySignature {
			t.Errorf("a change at %d of %d is not seen", at, len(data))
		}
	}
	// Changes in the payload, after the header, are rpm's digests to find.
	if got, err := CheckRPM(bytes.NewReader(data), keys, time.Now()); got != KeySignature || err != nil {
		t.Errorf("unchanged: %v, %v", got, err)
	}
}

// The signature can be in RPMSIGTAG_OPENPGP, in base64, as rpm 6 writes it,
// rather than in RPMSIGTAG_RSA.
func TestCheckRPMOpenPGPTag(t *testing.T) {
	keys := releaseKey(t)
	data := testdata(t, "signed.rpm")
	entries, store, raw, err := rpmHeader(bytes.NewReader(data[rpmLeadSize:]))
	if err != nil {
		t.Fatal(err)
	}
	var sig []byte
	for _, e := range entries {
		if e.tag == rpmSigRSA {
			sig = store[e.offset : e.offset+e.count]
		}
	}
	if sig == nil {
		t.Fatal("signed.rpm has no RPMSIGTAG_RSA")
	}
	main := data[rpmLeadSize+len(raw)+(8-len(raw)%8)%8:]
	for name, c := range map[string]struct {
		values []string
		want   bool
	}{
		"the signature":                 {[]string{base64.StdEncoding.EncodeToString(sig)}, true},
		"the signature after another":   {[]string{"not base64", base64.StdEncoding.EncodeToString(sig)}, true},
		"a signature of something else": {[]string{base64.StdEncoding.EncodeToString(sig[:len(sig)-1])}, false},
	} {
		var values []byte
		for _, v := range c.values {
			values = append(append(values, v...), 0)
		}
		rpm := withSignatures(data[:rpmLeadSize], []rpmEntry{{rpmSigOpenPGP, rpmTypeStringArray, 0, uint32(len(c.values))}}, values, main) //nolint:gosec // a few
		if got, err := CheckRPM(bytes.NewReader(rpm), keys, time.Now()); (got == KeySignature) != c.want || err != nil {
			t.Errorf("%s: %v, %v; want %v", name, got, err, c.want)
		}
	}
}

// withSignatures makes an RPM of a lead, a signature header of entries and
// their data, and the rest of an RPM.
func withSignatures(lead []byte, entries []rpmEntry, store, rest []byte) []byte {
	out := append(bytes.Clone(lead), rpmHeaderMagic...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(entries))) //nolint:gosec // a test's few
	out = binary.BigEndian.AppendUint32(out, uint32(len(store)))   //nolint:gosec // a test's few
	for _, e := range entries {
		for _, v := range []uint32{e.tag, e.typ, e.offset, e.count} {
			out = binary.BigEndian.AppendUint32(out, v)
		}
	}
	out = append(out, store...)
	for (len(out)-len(lead))%8 != 0 {
		out = append(out, 0)
	}
	return append(out, rest...)
}

func TestCheckRPMRefusesOtherFiles(t *testing.T) {
	for name, data := range map[string][]byte{
		"a deb":     testdata(t, "test.deb"),
		"empty":     nil,
		"truncated": testdata(t, "signed.rpm")[:rpmLeadSize+20],
	} {
		if got, err := CheckRPM(bytes.NewReader(data), releaseKey(t), time.Now()); got != NoSignature || err == nil {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
	huge := bytes.Clone(testdata(t, "unsigned.rpm"))
	binary.BigEndian.PutUint32(huge[rpmLeadSize+12:], rpmMaxData+1)
	if _, err := CheckRPM(bytes.NewReader(huge), releaseKey(t), time.Now()); err == nil {
		t.Error("a huge header is read")
	}
}
