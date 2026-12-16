// Command testhost plays a host against a fleet service and prints what
// happens to it as lines of JSON. It runs nothing.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/internal/fleetd/testhost"
)

func main() {
	url := flag.String("url", "", "the service's URL")
	name := flag.String("name", "test-host", "the host name to claim")
	version := flag.String("zygote-version", "v0", "the version of htc-zygote to claim")
	updates := flag.String("self-update", api.SelfUpdateOn, "on, package or off")
	problem := flag.String("update-error", "", "why it cannot install an update; none if empty")
	registered := flag.Bool("registered", false, "print the key and wait until staff register it")
	flag.Parse()
	h := testhost.New(*url, *name)
	h.Machine.Zygote, h.SelfUpdate, h.UpdateError, h.Registered = *version, *updates, *problem, *registered
	if err := run(h); err != nil {
		os.Exit(1)
	}
}

func run(h *testhost.Host) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	out := json.NewEncoder(os.Stdout)
	say := func(event string, v any) { _ = out.Encode(map[string]any{"event": event, "data": v}) }
	err := h.Run(ctx, say)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	say("ended", map[string]string{"code": testhost.Code(err), "error": fmt.Sprint(err)})
	return err
}
