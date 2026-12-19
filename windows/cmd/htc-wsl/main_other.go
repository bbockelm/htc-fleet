//go:build !windows

package main

import (
	"fmt"
	"os"
)

func run(command string, _ []string) int {
	fmt.Fprintf(os.Stderr, "htc-wsl %s: only wsl-conf runs off Windows\n", command)
	return 2
}
