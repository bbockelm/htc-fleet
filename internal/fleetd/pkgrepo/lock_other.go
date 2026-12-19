//go:build windows

package pkgrepo

import "os"

// lockFile takes no lock: on Windows, nothing keeps two processes from one
// repository.
func lockFile(*os.File) error { return nil }
