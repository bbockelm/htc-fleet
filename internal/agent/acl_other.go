//go:build !darwin

package agent

// checkACL is for macOS, where an access control entry can let a user change
// what only root could by its mode.
func checkACL(string) error { return nil }
