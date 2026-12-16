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

	"github.com/bbockelm/htc-zygote/internal/fleetd/testhost"
)

func main() {
	url := flag.String("url", "", "the service's URL")
	name := flag.String("name", "test-host", "the host name to claim")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	out := json.NewEncoder(os.Stdout)
	say := func(event string, v any) { _ = out.Encode(map[string]any{"event": event, "data": v}) }
	err := testhost.New(*url, *name).Run(ctx, say)
	if errors.Is(err, context.Canceled) {
		return
	}
	say("ended", map[string]string{"code": testhost.Code(err), "error": fmt.Sprint(err)})
	os.Exit(1)
}
