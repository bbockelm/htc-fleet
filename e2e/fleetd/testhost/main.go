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
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/testhost"
)

func main() {
	url := flag.String("url", "", "the service's URL")
	name := flag.String("name", "test-host", "the host name to claim")
	version := flag.String("zygote-version", "v0", "the version of htc-zygote to claim")
	updates := flag.String("self-update", api.SelfUpdateOn, "on, package or off")
	problem := flag.String("update-error", "", "why it cannot install an update; none if empty")
	registered := flag.Bool("registered", false, "print the key and wait until staff register it")
	feed := flag.String("feed", "", "send an audit trail and logs, and keep the trail in this `directory`")
	logs := flag.Bool("logs", true, "false if the owner turned the logs off")
	serial := flag.String("serial", "", "the serial number to claim")
	flag.Parse()
	h := testhost.New(*url, *name)
	h.Machine.Serial = *serial
	h.Machine.Zygote, h.SelfUpdate, h.UpdateError, h.Registered = *version, *updates, *problem, *registered
	h.SendsLogs = *logs
	if err := run(h, *feed); err != nil {
		os.Exit(1)
	}
}

func run(h *testhost.Host, feed string) error {
	if feed != "" {
		t, err := testhost.OpenTrail(feed, h.Machine.Hostname)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return err
		}
		defer func() { _ = t.Close() }()
		h.Feed = &testhost.Feed{Trail: t, Every: time.Second}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	out := json.NewEncoder(os.Stdout)
	say := func(event string, v any) { _ = out.Encode(map[string]any{"event": event, "data": v}) }
	say("thumbprint", h.ClientID())
	err := h.Run(ctx, say)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	say("ended", map[string]string{"code": testhost.Code(err), "error": fmt.Sprint(err)})
	return err
}
