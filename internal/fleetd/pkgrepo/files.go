package pkgrepo

import (
	"bytes"
	"fmt"
	"strings"
)

// Where the service serves the repository, below its address.
const (
	Path = "/repo/"
	// RepoFile is the dnf repository file, and SourcesFile the apt one.
	RepoFile    = "htc-fleet.repo"
	SourcesFile = "htc-fleet.sources"
	// KeyFile is the repository key, and ReleaseKeyFile every key that signs
	// the RPMs of releases.
	KeyFile        = "htc-fleet-repository.asc"
	ReleaseKeyFile = "htc-fleet-packages.asc"
	// ID names the repository on a machine.
	ID = "htc-fleet"
)

// DNFRepo is the file for /etc/yum.repos.d of a service at a URL, without a
// trailing slash. dnf checks the signature of the metadata with the
// repository key, and with gpgcheck that of each RPM with the release keys.
func DNFRepo(service, host string, gpgcheck bool) []byte {
	base := service + Path
	keys := base + KeyFile
	check := 0
	if gpgcheck {
		keys += " " + base + ReleaseKeyFile
		check = 1
	}
	return fmt.Appendf(nil, "[%s]\nname=htc-zygote from %s\nbaseurl=%s%s/\nenabled=1\nrepo_gpgcheck=1\ngpgcheck=%d\ngpgkey=%s\n",
		ID, host, base, RPMDir, check, keys)
}

// AptSources is the file for /etc/apt/sources.list.d of a service at a URL,
// without a trailing slash: a flat repository, signed by the armored key.
func AptSources(service, host string, key []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "# htc-zygote from %s\nTypes: deb\nURIs: %s%s%s/\nSuites: ./\nSigned-By:\n", host, service, Path, DebDir)
	for line := range strings.Lines(strings.TrimSpace(string(key))) {
		line = strings.TrimRight(line, "\r\n")
		if strings.TrimSpace(line) == "" {
			line = "."
		}
		b.WriteString(" " + line + "\n")
	}
	return b.Bytes()
}
