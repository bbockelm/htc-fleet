// Package keys holds the public keys of the project that programs carry.
package keys

import (
	"embed"
	"io/fs"
	"slices"
)

//go:embed htc-fleet-packages*.asc
var packageFiles embed.FS

// PackageKey is an OpenPGP public key, armored, that signs the RPMs of
// htc-zygote, with the name of its file here.
type PackageKey struct {
	Name    string
	Armored []byte
}

// PackageKeys returns every key that signs the RPMs of htc-zygote: the files
// htc-fleet-packages*.asc, by name.
func PackageKeys() []PackageKey {
	names, _ := fs.Glob(packageFiles, "*.asc") // a valid pattern
	slices.Sort(names)
	out := make([]PackageKey, 0, len(names))
	for _, n := range names {
		data, _ := packageFiles.ReadFile(n) // embedded
		out = append(out, PackageKey{Name: n, Armored: data})
	}
	return out
}
