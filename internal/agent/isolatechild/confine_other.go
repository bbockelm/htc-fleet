//go:build !linux

package isolatechild

// Confine does nothing: only Linux isolates, and there is no process to
// confine elsewhere.
func Confine() error { return nil }

// SetAside does nothing: there is no CAP_NET_ADMIN.
func SetAside() error { return nil }
