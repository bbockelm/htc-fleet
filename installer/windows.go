package installer

import (
	_ "embed" // for the script
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/htcondor/htc-fleet/release"
)

//go:embed install.ps1.in
var windowsScript string

// wslScript is what install.ps1 and the setup program both run: the checks
// of Windows, and WSL's installation.
//
//go:embed wsl.ps1
var wslScript string

//go:embed prepare.ps1.in
var prepareScript string

// PrepareScript returns what the setup program runs before it installs the
// MSI: the steps of install.ps1 that come before it. It exits with 0 when
// WSL is ready, 3010 when Windows must restart first, and 1 when it cannot
// go on, with why on its last line.
func PrepareScript() string {
	return strings.ReplaceAll(prepareScript, "@WSL@\n", wslScript)
}

// WindowsParams says what install.ps1 installs.
type WindowsParams struct {
	ServiceURL  string   // https://fleet.example.org, no trailing slash
	ReleaseKeys []string // as release.FormatPublicKey writes them
	MSI         Build    // htc-fleet-wsl-VERSION-x64.msi

	// LoopbackMSI lets MSI.URL be http on 127.0.0.1, where the Windows
	// workflow serves it. htc-fleetd never sets it.
	LoopbackMSI bool
}

// loopbackRE is an http address on the machine itself.
var loopbackRE = regexp.MustCompile(`^http://127\.0\.0\.1:[0-9]+/[A-Za-z0-9._~/%+=,-]*$`)

// RenderWindows returns install.ps1. What p may contain means nothing inside
// PowerShell's single quotes.
func RenderWindows(p WindowsParams) ([]byte, error) {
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
		pub, err := release.ParsePublicKey(k)
		if err != nil {
			return nil, fmt.Errorf("release key: %w", err)
		}
		keys = append(keys, release.FormatPublicKey(pub))
	}
	if !p.LoopbackMSI || !loopbackRE.MatchString(p.MSI.URL) {
		if err := checkURL(p.MSI.URL); err != nil {
			return nil, fmt.Errorf("MSI: %w", err)
		}
	} else if _, err := url.Parse(p.MSI.URL); err != nil {
		return nil, fmt.Errorf("MSI: %w", err)
	}
	if !sumRE.MatchString(p.MSI.SHA256) {
		return nil, fmt.Errorf("MSI: %q is not a SHA-256 in lowercase hex", p.MSI.SHA256)
	}
	return []byte(strings.NewReplacer(
		"@WSL@\n", wslScript,
		"@SERVICE@", p.ServiceURL,
		"@SERVICE_QUOTED@", p.ServiceURL,
		"@KEYS@", strings.Join(keys, ","),
		"@MSI_URL@", p.MSI.URL,
		"@MSI_SHA256@", p.MSI.SHA256,
	).Replace(windowsScript)), nil
}
