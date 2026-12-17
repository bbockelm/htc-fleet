// Package seal encrypts values that the service keeps in its database.
//
// The database has one key, the database KEK. Each value is encrypted with
// AES-256-GCM under a fresh random key of its own (its DEK), and the DEK is
// encrypted under the database KEK, also with AES-256-GCM. The two are stored
// side by side; a row whose DEK column is empty is not encrypted. Both blobs
// begin with a version byte.
//
// The database KEK comes from one of two places:
//
//   - A KEK file, 32 bytes that the operator provides. The database KEK is
//     HKDF-SHA256 of the file's bytes, a random salt kept in the database, and
//     the label "htc-fleetd/db-kek/v1". This package never creates the file.
//   - HTCondor signing keys. Without a KEK file the database KEK is random,
//     made once, and kept in the database encrypted once under each available
//     signing key (see Wrap). Any one of them opens it.
//
// With both, the key derived from the file is also kept under the signing
// keys, so that the file can later be removed.
package seal

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/bbockelm/htc-fleet/internal/fleetd/secfile"
)

const (
	// version is the first byte of a wrapped DEK and of a sealed value:
	// AES-256-GCM with a 12-byte nonce, in both layers.
	version byte = 1

	// KeyBytes is the length of a KEK file's key, of the database KEK and
	// of a DEK.
	KeyBytes = 32

	// SaltBytes is the length of the salt from which, with a KEK file, the
	// database KEK is derived.
	SaltBytes = 32

	nonceSize = 12
	tagSize   = 16

	// maxKEKFile bounds what is read of a KEK file.
	maxKEKFile = 4 << 10
)

// fileInfo is the HKDF label that derives the database KEK from a KEK file.
const fileInfo = "htc-fleetd/db-kek/v1"

// LoadKEKFile reads a KEK file: 32 raw bytes, or 64 hexadecimal digits with
// any whitespace after them, as `openssl rand -hex 32` writes. It must belong
// to this user or to root, and nobody else may read it, as secfile checks. A
// file that does not exist is an
// error; it is never created, since a key made where nothing keeps it would
// be a different key at the next start, and nothing encrypted under the first
// could be read.
func LoadKEKFile(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the operator names the file
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("the KEK file %s does not exist, and is never created: make one with "+
			"`openssl rand -hex 32 > %s && chmod 0600 %s`, where it is kept across restarts", path, path, path)
	}
	if err != nil {
		return nil, fmt.Errorf("the KEK file: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := secfile.Check(f, "the KEK file"); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxKEKFile))
	if err != nil {
		return nil, fmt.Errorf("reading the KEK file: %w", err)
	}
	// Text that is hexadecimal is read as such, so that 32 digits are not
	// taken for 32 bytes of key.
	if dec, err := hex.DecodeString(string(bytes.TrimRight(raw, "\r\n\t "))); err == nil {
		if len(dec) == KeyBytes {
			return dec, nil
		}
	} else if len(raw) == KeyBytes {
		return raw, nil
	}
	return nil, fmt.Errorf("the KEK file %s must hold %d bytes, or %d hexadecimal digits", path, KeyBytes, 2*KeyBytes)
}

// DeriveKEK derives the database KEK from a KEK file's key and the
// database's salt.
func DeriveKEK(fileKey, salt []byte) ([]byte, error) {
	if len(fileKey) != KeyBytes {
		return nil, fmt.Errorf("the KEK is %d bytes, not %d", len(fileKey), KeyBytes)
	}
	if len(salt) == 0 {
		return nil, errors.New("no salt")
	}
	return hkdf.Key(sha256.New, fileKey, salt, fileInfo, KeyBytes)
}

// NewSalt returns a random salt.
func NewSalt() []byte {
	salt := make([]byte, SaltBytes)
	_, _ = rand.Read(salt) // never fails
	return salt
}

// NewKEK returns a random database KEK.
func NewKEK() []byte {
	k := make([]byte, KeyBytes)
	_, _ = rand.Read(k) // never fails
	return k
}

// Sealer encrypts and decrypts values under the database KEK. It is safe for
// concurrent use.
type Sealer struct {
	kek cipher.AEAD
}

// New returns a Sealer for a database KEK.
func New(kek []byte) (*Sealer, error) {
	if len(kek) != KeyBytes {
		return nil, fmt.Errorf("the database KEK is %d bytes, not %d", len(kek), KeyBytes)
	}
	a, err := newGCM(kek)
	if err != nil {
		return nil, err
	}
	return &Sealer{kek: a}, nil
}

// Seal encrypts plaintext under a fresh DEK and returns it and the DEK, the
// latter encrypted under the database KEK. The value opens only with the same
// context, which names where it is stored, so that it cannot be moved to
// another row.
//
// The wrapped DEK is the version byte, a nonce and AES-GCM(KEK, DEK). The
// value is the version byte, a nonce and AES-GCM(DEK, plaintext), and both
// authenticate the version byte, the value its context too.
func (s *Sealer) Seal(plaintext, context []byte) (data, wrappedDEK []byte, err error) {
	dek := make([]byte, KeyBytes)
	_, _ = rand.Read(dek) // never fails
	defer clear(dek)
	wrappedDEK = seal(s.kek, dek, nil)
	a, err := newGCM(dek)
	if err != nil {
		return nil, nil, err
	}
	return seal(a, plaintext, context), wrappedDEK, nil
}

// Open decrypts what Seal returned, given the same context.
func (s *Sealer) Open(data, wrappedDEK, context []byte) ([]byte, error) {
	dek, err := open(s.kek, wrappedDEK, nil)
	if err != nil {
		return nil, fmt.Errorf("opening the value's key (is it another database KEK?): %w", err)
	}
	defer clear(dek)
	if len(dek) != KeyBytes {
		return nil, errors.New("the value's key has the wrong length")
	}
	a, err := newGCM(dek)
	if err != nil {
		return nil, err
	}
	out, err := open(a, data, context)
	if err != nil {
		return nil, fmt.Errorf("opening the value: %w", err)
	}
	return out, nil
}

// Holds reports whether a wrapped DEK was made under this KEK.
func (s *Sealer) Holds(wrappedDEK []byte) bool {
	dek, err := open(s.kek, wrappedDEK, nil)
	clear(dek)
	return err == nil && len(dek) == KeyBytes
}

// associated is what is authenticated beside a value: the version, and the
// context.
func associated(context []byte) []byte { return append([]byte{version}, context...) }

func seal(a cipher.AEAD, plaintext, context []byte) []byte {
	out := make([]byte, 1+nonceSize, 1+nonceSize+len(plaintext)+tagSize)
	out[0] = version
	_, _ = rand.Read(out[1 : 1+nonceSize]) // never fails
	return a.Seal(out, out[1:1+nonceSize], plaintext, associated(context))
}

func open(a cipher.AEAD, blob, context []byte) ([]byte, error) {
	if len(blob) < 1+nonceSize+tagSize {
		return nil, errors.New("too short")
	}
	if blob[0] != version {
		return nil, fmt.Errorf("version %d is unknown", blob[0])
	}
	return a.Open(nil, blob[1:1+nonceSize], blob[1+nonceSize:], associated(context))
}

func newGCM(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}
