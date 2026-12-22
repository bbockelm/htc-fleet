//go:build !embed_zygote

package builds

import "io/fs"

// embedded has none without the embed_zygote build tag.
func embedded() (map[string][]byte, error) { return nil, nil }

// embeddedPackages has none without the embed_zygote build tag.
func embeddedPackages() fs.FS { return nil }
