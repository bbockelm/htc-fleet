//go:build windows

package main

import (
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/bbockelm/htc-fleet/windows/service"
	"github.com/bbockelm/htc-fleet/windows/winsvc"
)

func run(command string, args []string) int {
	var err error
	switch {
	case command == "service":
		err = winsvc.RunService()
	case command == "session":
		err = winsvc.Helper()
	case command == "setup" && len(args) <= 1:
		url := ""
		if len(args) == 1 {
			url = args[0]
		}
		err = winsvc.Setup(url)
	case command == "remove" && len(args) == 0:
		err = winsvc.Remove(context.Background(), os.Stdout)
	case command == "wsl-flags":
		err = winsvc.WSLFlags()
	case slices.Contains(service.Controls, command) && len(args) == 0:
		code, cerr := winsvc.Control(command, os.Stdout)
		if cerr != nil {
			fmt.Fprintf(os.Stderr, "htc-wsl %s: %v\n", command, cerr)
		}
		return code
	default:
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "htc-wsl %s: %v\n", command, err)
		return 1
	}
	return 0
}
