package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
)

// shippedSamples are the SHA-256 sums of the JSON files that packages have
// installed as /etc/htc-fleetd/htc-fleetd.json.
var shippedSamples = []string{
	"9a92d2e116f0535f7e91cd656c3aaceb42d0a75ef563841a84aa3079dfba25d5", // v0.1.0-rc.1 to rc.4
	"232e282bdba1d727c871c8c9ae04c4a6515d3ab7349b58bcf56fc1fed09de2a4", // v0.1.0-rc.5 on
}

// isShippedSample reports whether data is a JSON file that a package
// installed, unchanged.
func isShippedSample(data []byte) bool {
	sum := sha256.Sum256(data)
	return slices.Contains(shippedSamples, hex.EncodeToString(sum[:]))
}

// LoadDefault loads the configuration file when none is named: old, the JSON
// file of earlier releases, while it is there and is not a sample that a
// package installed and nobody changed; otherwise conf.
func LoadDefault(old, conf string) (*Config, error) {
	data, err := os.ReadFile(old) //nolint:gosec // a fixed name
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Load(conf)
	case err != nil:
		return nil, err
	case !isShippedSample(data):
		return Load(old)
	}
	c, err := Load(conf)
	if err != nil {
		return nil, err
	}
	c.warnings = append([]string{fmt.Sprintf("%s is the sample that a package installed, unchanged, and is not read: "+
		"the configuration is %s", old, conf)}, c.warnings...)
	return c, nil
}
