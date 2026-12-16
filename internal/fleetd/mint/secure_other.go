//go:build windows

package mint

import "os"

func checkSecure(*os.File) error { return nil }
