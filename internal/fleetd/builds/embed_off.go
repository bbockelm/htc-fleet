//go:build !embed_zygote

package builds

// embedded has none without the embed_zygote build tag.
func embedded() (map[string][]byte, error) { return nil, nil }
