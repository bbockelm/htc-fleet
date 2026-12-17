package seal

import (
	"bytes"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func random(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func newSealer(t *testing.T) *Sealer {
	t.Helper()
	s, err := New(random(t, KeyBytes))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRoundTrip(t *testing.T) {
	s := newSealer(t)
	deks := map[string]bool{}
	for _, pt := range [][]byte{nil, []byte("hello"), bytes.Repeat([]byte{0xff}, 4096)} {
		data, dek, err := s.Seal(pt, []byte("sessions\x00abc"))
		if err != nil {
			t.Fatal(err)
		}
		if deks[string(dek)] {
			t.Error("a DEK was used twice")
		}
		deks[string(dek)] = true
		if data[0] != version || dek[0] != version {
			t.Errorf("version bytes %d %d", data[0], dek[0])
		}
		if len(pt) > 0 && bytes.Contains(data, pt) {
			t.Error("the plaintext is in the sealed value")
		}
		got, err := s.Open(data, dek, []byte("sessions\x00abc"))
		if err != nil || !bytes.Equal(got, pt) {
			t.Errorf("%q %v", got, err)
		}
	}
}

func TestOpenRefuses(t *testing.T) {
	s := newSealer(t)
	ctx := []byte("sessions\x00abc")
	data, dek, err := s.Seal([]byte("the value"), ctx)
	if err != nil {
		t.Fatal(err)
	}
	flip := func(b []byte, i int) []byte {
		out := bytes.Clone(b)
		out[i] ^= 1
		return out
	}
	other := newSealer(t)
	for name, try := range map[string]func() ([]byte, error){
		"changed value":    func() ([]byte, error) { return s.Open(flip(data, len(data)-1), dek, ctx) },
		"changed DEK":      func() ([]byte, error) { return s.Open(data, flip(dek, len(dek)-1), ctx) },
		"changed nonce":    func() ([]byte, error) { return s.Open(flip(data, 1), dek, ctx) },
		"other context":    func() ([]byte, error) { return s.Open(data, dek, []byte("sessions\x00abd")) },
		"no context":       func() ([]byte, error) { return s.Open(data, dek, nil) },
		"other KEK":        func() ([]byte, error) { return other.Open(data, dek, ctx) },
		"unknown version":  func() ([]byte, error) { return s.Open(append([]byte{2}, data[1:]...), dek, ctx) },
		"DEK version":      func() ([]byte, error) { return s.Open(data, append([]byte{2}, dek[1:]...), ctx) },
		"truncated value":  func() ([]byte, error) { return s.Open(data[:10], dek, ctx) },
		"truncated DEK":    func() ([]byte, error) { return s.Open(data, dek[:10], ctx) },
		"value as its DEK": func() ([]byte, error) { return s.Open(dek, data, ctx) },
	} {
		if got, err := try(); err == nil {
			t.Errorf("%s: opened, to %q", name, got)
		}
	}
	if !s.Holds(dek) || other.Holds(dek) || s.Holds(data) {
		t.Error("Holds")
	}
	if _, err := New(random(t, 16)); err == nil {
		t.Error("a 16-byte KEK was taken")
	}
}

func TestDeriveKEK(t *testing.T) {
	key, salt := random(t, KeyBytes), NewSalt()
	a, err := DeriveKEK(key, salt)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := DeriveKEK(key, salt)
	c, _ := DeriveKEK(key, NewSalt())
	if !bytes.Equal(a, b) || bytes.Equal(a, c) || bytes.Equal(a, key) {
		t.Error("the derived KEK depends on the key and the salt alone, and is neither")
	}
	if _, err := DeriveKEK(key, nil); err == nil {
		t.Error("no salt was taken")
	}
	if _, err := DeriveKEK(key[:16], salt); err == nil {
		t.Error("a short key was taken")
	}
}

func writeKEK(t *testing.T, content []byte, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "kek")
	if err := os.WriteFile(p, content, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadKEKFile(t *testing.T) {
	key := random(t, KeyBytes)
	// Whitespace at the end of 32 raw bytes is part of the key.
	spaced := append(bytes.Clone(key[:31]), '\n')
	for name, content := range map[string][]byte{
		"raw":        key,
		"hex":        []byte(hex.EncodeToString(key) + "\n"),
		"hex crlf":   []byte(hex.EncodeToString(key) + "\r\n"),
		"raw spaced": spaced,
	} {
		want := key
		if name == "raw spaced" {
			want = spaced
		}
		got, err := LoadKEKFile(writeKEK(t, content, 0o600))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, content := range map[string][]byte{
		"short":     key[:31],
		"short hex": []byte(hex.EncodeToString(key[:16])),
		"long":      append(bytes.Clone(key), 1),
		"not hex":   []byte(strings.Repeat("z", 64)),
		"empty":     nil,
	} {
		if _, err := LoadKEKFile(writeKEK(t, content, 0o600)); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	if _, err := LoadKEKFile(t.TempDir()); err == nil {
		t.Error("a directory was taken")
	}
}

// A file that is missing is an error, and is not made.
func TestLoadKEKFileNeverCreates(t *testing.T) {
	p := filepath.Join(t.TempDir(), "kek")
	_, err := LoadKEKFile(p)
	if err == nil || !strings.Contains(err.Error(), "never created") {
		t.Errorf("%v", err)
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file was made: %v", err)
	}
}

func TestLoadKEKFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no permission bits")
	}
	key := random(t, KeyBytes)
	// The rule is secfile's, which its tests cover: a group may read only a
	// file of root's, as Kubernetes mounts a secret, and this one is ours.
	for _, mode := range []os.FileMode{0o604, 0o602, 0o601, 0o644, 0o640, 0o440, 0o660, 0o060} {
		if _, err := LoadKEKFile(writeKEK(t, key, mode)); err == nil {
			t.Errorf("%04o: taken", mode)
		}
	}
	for _, mode := range []os.FileMode{0o400, 0o600} {
		if _, err := LoadKEKFile(writeKEK(t, key, mode)); err != nil {
			t.Errorf("%04o: %v", mode, err)
		}
	}
}

func TestWrapAndUnwrap(t *testing.T) {
	kek := NewKEK()
	a := SigningKey{ID: "a", Material: random(t, 64)}
	b := SigningKey{ID: "b", Material: random(t, 64)}
	c := SigningKey{ID: "c", Material: random(t, 64)}
	wa, err := WrapKEK(kek, a)
	if err != nil {
		t.Fatal(err)
	}
	wb, err := WrapKEK(kek, b)
	if err != nil {
		t.Fatal(err)
	}
	got, opened, err := UnwrapKEK([]Wrap{wa, wb}, []SigningKey{c, b})
	if err != nil || !bytes.Equal(got, kek) || opened[0] || !opened[1] {
		t.Errorf("%v %v", opened, err)
	}
	// Matched by the key, not by its name.
	renamed := SigningKey{ID: "c", Material: a.Material}
	if got, _, err := UnwrapKEK([]Wrap{wb, wa}, []SigningKey{renamed}); err != nil || !bytes.Equal(got, kek) {
		t.Errorf("renamed: %v", err)
	}
	// The same name with other material is another key.
	imposter := SigningKey{ID: "a", Material: random(t, 64)}
	if _, opened, err := UnwrapKEK([]Wrap{wa}, []SigningKey{imposter}); !errors.Is(err, ErrNoKey) || opened[0] {
		t.Errorf("imposter: %v", err)
	}
	if _, _, err := UnwrapKEK(nil, []SigningKey{a}); !errors.Is(err, ErrNoKey) {
		t.Error(err)
	}
	if _, err := WrapKEK(kek, SigningKey{ID: "empty"}); err == nil {
		t.Error("an empty key was used")
	}
	// A changed wrapping opens with nothing.
	bad := wa
	bad.Wrapped = bytes.Clone(wa.Wrapped)
	bad.Wrapped[0] ^= 1
	if _, _, err := UnwrapKEK([]Wrap{bad}, []SigningKey{a}); !errors.Is(err, ErrNoKey) {
		t.Error(err)
	}
}

// Two wrappings that hold different KEKs are refused rather than one chosen.
func TestUnwrapRefusesTwoKEKs(t *testing.T) {
	k := SigningKey{ID: "k", Material: random(t, 64)}
	w1, _ := WrapKEK(NewKEK(), k)
	w2, _ := WrapKEK(NewKEK(), k)
	if _, _, err := UnwrapKEK([]Wrap{w1, w2}, []SigningKey{k}); err == nil || errors.Is(err, ErrNoKey) {
		t.Errorf("%v", err)
	}
}

// The wrapping key is not one that any other use derives from the same
// signing key.
func TestWrapLabelIsOwn(t *testing.T) {
	material, salt := random(t, 64), random(t, wrapSaltBytes)
	wk, err := wrapKey(material, salt)
	if err != nil {
		t.Fatal(err)
	}
	jwt, _ := hkdf.Key(sha256.New, material, []byte("htcondor"), "master jwt", KeyBytes)
	file, _ := hkdf.Key(sha256.New, material, salt, fileInfo, KeyBytes)
	if bytes.Equal(wk, jwt) || bytes.Equal(wk, file) || wrapInfo == fileInfo {
		t.Error("the wrapping key is derived as another key is")
	}
}
