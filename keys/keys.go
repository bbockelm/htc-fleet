// Package keys holds the public keys of the project that programs carry.
package keys

import _ "embed"

// Packages is the OpenPGP public key, armored, that signs the RPMs of
// htc-zygote.
//
//go:embed htc-fleet-packages.asc
var Packages []byte
