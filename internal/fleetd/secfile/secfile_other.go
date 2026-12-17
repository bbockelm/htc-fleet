//go:build windows

package secfile

import (
	"fmt"
	"os"
)

// Check requires only a regular file: Windows has no such modes.
func Check(f *os.File, what string) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s %s is not a regular file", what, f.Name())
	}
	return nil
}
