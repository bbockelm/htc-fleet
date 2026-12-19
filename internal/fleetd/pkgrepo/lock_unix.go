//go:build !windows

package pkgrepo

import (
	"errors"
	"os"
	"syscall"
)

// lockFile takes an exclusive lock on f, or fails at once with ErrLocked.
func lockFile(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) //nolint:gosec // a small number
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrLocked
	}
	return err
}
