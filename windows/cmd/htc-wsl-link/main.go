// Command htc-wsl-link runs in the htc-fleet WSL distribution, started by
// htc-wsl through wsl.exe, with htc-wsl's reports on its standard input and
// its own on its standard output.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/windows/link"
)

func main() {
	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "htc-wsl-link: run as root")
		os.Exit(2)
	}
	if err := serve(); err != nil {
		fmt.Fprintln(os.Stderr, "htc-wsl-link:", err)
		os.Exit(1)
	}
}

func serve() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	l := link.New(link.DefaultPaths, os.Stdout)
	if err := l.RememberBoot(); err != nil {
		fmt.Fprintln(os.Stderr, "htc-wsl-link:", err)
	}
	return l.Serve(ctx, os.Stdin, 5*time.Second)
}
