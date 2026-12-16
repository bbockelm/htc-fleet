// Package installer makes the script that installs htc-zygote, for one service.
package installer

import (
	_ "embed" // for the script
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

//go:embed install.sh.in
var script string

// Params says what the script installs.
type Params struct {
	ServiceURL  string           // https://fleet.example.org, no trailing slash
	ReleaseKeys []string         // base64 ed25519 public keys
	Builds      map[string]Build // by Go architecture name
}

// Build is a binary of htc-zygote for Linux.
type Build struct{ URL, SHA256 string }

var (
	urlRE  = regexp.MustCompile(`^https://[A-Za-z0-9\[\]._~:/@%+=,-]+$`)
	archRE = regexp.MustCompile(`^[a-z0-9]+$`)
	sumRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Render returns the script. The characters that p may contain mean nothing to
// a shell, and are quoted besides.
func Render(p Params) ([]byte, error) {
	if err := checkURL(p.ServiceURL); err != nil {
		return nil, fmt.Errorf("service: %w", err)
	}
	if strings.HasSuffix(p.ServiceURL, "/") {
		return nil, errors.New("service: the URL ends in a slash")
	}
	if len(p.ReleaseKeys) == 0 {
		return nil, errors.New("no release keys")
	}
	var keys []string
	for _, k := range p.ReleaseKeys {
		// Encoded again, since the decoder skips line breaks.
		raw, err := base64.StdEncoding.DecodeString(k)
		if err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("release key %q is not an Ed25519 public key in base64", k)
		}
		keys = append(keys, "-release-key "+quote(base64.StdEncoding.EncodeToString(raw)))
	}
	if len(p.Builds) == 0 {
		return nil, errors.New("no builds")
	}
	var builds []string
	for _, arch := range slices.Sorted(maps.Keys(p.Builds)) {
		b := p.Builds[arch]
		if !archRE.MatchString(arch) {
			return nil, fmt.Errorf("architecture %q", arch)
		}
		if err := checkURL(b.URL); err != nil {
			return nil, fmt.Errorf("build for %s: %w", arch, err)
		}
		if !sumRE.MatchString(b.SHA256) {
			return nil, fmt.Errorf("build for %s: %q is not a SHA-256 in lowercase hex", arch, b.SHA256)
		}
		builds = append(builds, fmt.Sprintf("        %s) url=%s sum=%s ;;", arch, quote(b.URL), quote(b.SHA256)))
	}
	return []byte(strings.NewReplacer(
		"@SERVICE@", p.ServiceURL,
		"@SERVICE_QUOTED@", quote(p.ServiceURL),
		"@KEYS@", strings.Join(keys, " "),
		"@BUILDS@", strings.Join(builds, "\n"),
	).Replace(script)), nil
}

func checkURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || !urlRE.MatchString(s) || u.Host == "" || u.User != nil {
		return fmt.Errorf("%q is not a plain https URL", s)
	}
	return nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
