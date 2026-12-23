// Package mint signs HTCondor IDTOKENs, one host at a time.
//
// The signature matches HTCondor's own: the key file is unscrambled (XOR
// 0xdeadbeef), the HMAC key is HKDF-SHA256(key, salt "htcondor", info "master
// jwt"), and the token is HS256 over header.payload. A collector that holds a
// copy of the key file in SEC_PASSWORD_DIRECTORY, under the same name,
// accepts the tokens.
package mint

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/internal/fleetd/secfile"
)

// notBeforeLeeway back-dates nbf to absorb clock skew between this service
// and the daemons that verify the token.
const notBeforeLeeway = 10 * time.Second

// keySize is the length of a key this package creates, as HTCondor's
// create_signing_key makes them.
const keySize = 64

// maxKeyFile bounds what is read as a key.
const maxKeyFile = 64 << 10

// Minter signs tokens.
type Minter struct {
	// KeyFile is the signing key, in the format HTCondor writes. Its base
	// name is the token's key id.
	KeyFile     string
	TrustDomain string        // the iss claim
	Identity    string        // the sub claim, with {host} for the host's id
	Scopes      []string      // authorization levels, such as ADVERTISE_STARTD
	Lifetime    time.Duration //
	Now         func() time.Time
}

// Token is a signed token and what is recorded about it.
type Token struct {
	Raw      string
	JTI      string
	Subject  string
	IssuedAt time.Time
	Expires  time.Time
}

var (
	keyIDRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	domainRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)
	// An identity is one {host} among plain characters.
	identityRE = regexp.MustCompile(`^[A-Za-z0-9._-]*\{host\}[A-Za-z0-9._-]*@[A-Za-z0-9][A-Za-z0-9.-]*$`)
	scopeRE    = regexp.MustCompile(`^[A-Z][A-Z_]*$`)
)

// Validate checks the settings, but not the key.
func (m *Minter) Validate() error {
	id := filepath.Base(m.KeyFile)
	switch {
	case m.KeyFile == "":
		return errors.New("no signing key file")
	case !keyIDRE.MatchString(id) || strings.Contains(id, ".."):
		return fmt.Errorf("the signing key's file name, %q, is also its key id, and must be letters, digits, '.', '_' or '-'", id)
	case strings.EqualFold(id, "POOL"):
		return errors.New("the pool's own signing key must not be used: make a key with another name for this service")
	case !domainRE.MatchString(m.TrustDomain):
		return fmt.Errorf("trust domain %q", m.TrustDomain)
	case !identityRE.MatchString(m.Identity):
		return fmt.Errorf("identity %q: want a name that contains {host}, then @ and a domain", m.Identity)
	case len(m.Scopes) == 0:
		// HTCondor takes a token with no scope as good for everything its
		// identity may do.
		return errors.New("at least one scope is required")
	case m.Lifetime < time.Minute || m.Lifetime > 30*24*time.Hour:
		return errors.New("the lifetime must be between a minute and 30 days")
	}
	for _, s := range m.Scopes {
		if err := CheckScope(s); err != nil {
			return err
		}
	}
	return nil
}

// impliedNext is HTCondor's table of the authorization level that each one
// implies, which in turn may imply another (aImpliedNext in condor_perms.cpp).
// The levels that it lacks are not given to a machine.
var impliedNext = map[string]string{
	"READ": "", "WRITE": "READ", "NEGOTIATOR": "READ", "ADMINISTRATOR": "WRITE", "CONFIG": "READ", "DAEMON": "WRITE",
	"CLIENT": "", "ADVERTISE_STARTD": "READ", "ADVERTISE_SCHEDD": "READ", "ADVERTISE_MASTER": "READ",
}

// neverGiven are the levels that a machine's token must not have, nor any
// level that implies them: with them, a machine could act as the pool's own
// daemons, the negotiator among them, or change them.
var neverGiven = []string{"DAEMON", "ADMINISTRATOR", "CONFIG", "NEGOTIATOR"}

// CheckScope reports whether a machine's token may have an authorization
// level.
func CheckScope(s string) error {
	if !scopeRE.MatchString(s) {
		return fmt.Errorf("scope %q: want an authorization level such as ADVERTISE_STARTD", s)
	}
	if _, ok := impliedNext[s]; !ok {
		return fmt.Errorf("scope %q is not an authorization level that a machine may have", s)
	}
	for l := s; l != ""; l = impliedNext[l] {
		if slices.Contains(neverGiven, l) {
			return fmt.Errorf("scope %s is never given to a machine: it would let the machine act as the pool's daemons or negotiator, or change them", s)
		}
	}
	return nil
}

// Check reports whether the settings are valid and the key can be used.
func (m *Minter) Check() error {
	if err := m.Validate(); err != nil {
		return err
	}
	_, err := m.key()
	return err
}

func scramble(in []byte) []byte {
	deadbeef := [4]byte{0xde, 0xad, 0xbe, 0xef}
	out := make([]byte, len(in))
	for i := range in {
		out[i] = in[i] ^ deadbeef[i%4]
	}
	return out
}

// key is read for each token, so a replaced file takes effect at once.
func (m *Minter) key() ([]byte, error) { return ReadKey(m.KeyFile) }

// ReadKey reads a signing key file and returns the key, unscrambled. The file
// must belong to this user or to root, and nobody else may read it.
func ReadKey(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the operator names the file
	if err != nil {
		return nil, fmt.Errorf("reading the signing key: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := secfile.Check(f, "signing key"); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxKeyFile+1))
	if err != nil {
		return nil, fmt.Errorf("reading the signing key: %w", err)
	}
	if len(data) < 32 || len(data) > maxKeyFile {
		return nil, fmt.Errorf("signing key %s is %d bytes; want at least 32", path, len(data))
	}
	return scramble(data), nil
}

// Mint signs a token for a host.
func (m *Minter) Mint(hostID string) (*Token, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	if !keyIDRE.MatchString(hostID) {
		return nil, fmt.Errorf("host id %q", hostID)
	}
	key, err := m.key()
	if err != nil {
		return nil, err
	}
	now := time.Now
	if m.Now != nil {
		now = m.Now
	}
	iat := now().Truncate(time.Second)
	jti := make([]byte, 16)
	_, _ = rand.Read(jti) // never fails
	tok := &Token{
		JTI:      hex.EncodeToString(jti),
		Subject:  strings.Replace(m.Identity, "{host}", hostID, 1),
		IssuedAt: iat,
		Expires:  iat.Add(m.Lifetime),
	}
	scopes := make([]string, len(m.Scopes))
	for i, s := range m.Scopes {
		scopes[i] = "condor:/" + s
	}
	header, err := json.Marshal(map[string]string{"alg": "HS256", "typ": "JWT", "kid": filepath.Base(m.KeyFile)})
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(map[string]any{
		"iss":   m.TrustDomain,
		"sub":   tok.Subject,
		"jti":   tok.JTI,
		"iat":   iat.Unix(),
		"nbf":   iat.Add(-notBeforeLeeway).Unix(),
		"exp":   tok.Expires.Unix(),
		"scope": strings.Join(scopes, " "),
	})
	if err != nil {
		return nil, err
	}
	signed := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	jwtKey, err := hkdf.Key(sha256.New, key, []byte("htcondor"), "master jwt", 32)
	if err != nil {
		return nil, fmt.Errorf("deriving the token key: %w", err)
	}
	mac := hmac.New(sha256.New, jwtKey)
	mac.Write([]byte(signed))
	tok.Raw = signed + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return tok, nil
}

// CreateKey makes a key file, mode 0600, in the format HTCondor writes. It
// fails if anything is already there.
func CreateKey(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // the operator names the file
	if err != nil {
		return err
	}
	key := make([]byte, keySize)
	_, _ = rand.Read(key) // never fails
	_, err = f.Write(scramble(key))
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return errors.Join(fmt.Errorf("writing %s: %w", path, err), removeIfPresent(path))
	}
	return nil
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
