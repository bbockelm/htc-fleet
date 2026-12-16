package release

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"regexp"
)

// Update names the builds of htc-zygote that a host may replace its own with.
// It is signed like a release, and by the same keys.
type Update struct {
	Format  int    `json:"format"`
	Version string `json:"version"` // what the builds report; not ordered

	// Epoch only rises. A host refuses an update whose epoch is below the
	// highest it has installed.
	Epoch int `json:"epoch"`

	// Builds maps a platform, such as "linux/arm64", to the SHA-256 of its
	// uncompressed binary, in lowercase hex.
	Builds map[string]string `json:"builds"`
}

const updatePrefix = "htc-zygote-update-v1\n"

var (
	updateVersion  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+~-]{0,127}$`)
	updatePlatform = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9]+$`)
	updateSum      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Validate reports whether u is well formed.
func (u *Update) Validate() error {
	if u.Format != Format {
		return fmt.Errorf("update format %d, want %d", u.Format, Format)
	}
	if !updateVersion.MatchString(u.Version) {
		return fmt.Errorf("bad update version %q", u.Version)
	}
	if u.Epoch < 0 {
		return errors.New("negative update epoch")
	}
	if len(u.Builds) == 0 {
		return errors.New("update has no builds")
	}
	for platform, sum := range u.Builds {
		if !updatePlatform.MatchString(platform) {
			return fmt.Errorf("bad platform %q", platform)
		}
		if !updateSum.MatchString(sum) {
			return fmt.Errorf("bad SHA-256 for %s", platform)
		}
	}
	return nil
}

// SignUpdate validates u and signs it.
func SignUpdate(u *Update, key ed25519.PrivateKey) (*Envelope, error) {
	if err := u.Validate(); err != nil {
		return nil, err
	}
	return sign(updatePrefix, u, key)
}

// OpenUpdate verifies e against the trusted keys and only then reads the update.
func OpenUpdate(e *Envelope, trusted []ed25519.PublicKey) (*Update, error) {
	var u Update
	if err := open(updatePrefix, e, trusted, &u); err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}
	if err := u.Validate(); err != nil {
		return nil, err
	}
	return &u, nil
}
