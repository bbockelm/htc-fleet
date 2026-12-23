// Command jobsocket serves the Docker socket of one component with
// docker_jobs, as htc-zygote does, for tests/agent:
//
//	jobsocket [-gpus] [-apparmor PROFILE] [-dir DIR] COMPONENT.json
//
// COMPONENT.json is the component, as htc-release render writes it. The
// socket is DIR/NAME/docker.sock. Each refusal is a line on standard error
// that starts with "refused". The local volume of each of the component's
// binds for jobs is made as the agent makes it, and removed at the end.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/htcondor/htc-fleet/internal/agent/dockerproxy"
	"github.com/htcondor/htc-fleet/internal/docker"
	"github.com/htcondor/htc-fleet/release"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "jobsocket:", err)
		os.Exit(1)
	}
}

func run() error {
	gpus := flag.Bool("gpus", false, "the component has the GPUs")
	apparmor := flag.String("apparmor", "", "the component's AppArmor profile")
	dir := flag.String("dir", "/run/htc-zygote/docker", "where the sockets go")
	upstream := flag.String("docker", "/var/run/docker.sock", "Docker's socket")
	flag.Parse()
	if flag.NArg() != 1 {
		return fmt.Errorf("usage: jobsocket [-gpus] [-apparmor PROFILE] [-dir DIR] COMPONENT.json")
	}
	data, err := os.ReadFile(flag.Arg(0))
	if err != nil {
		return err
	}
	var c release.Component
	if err := json.Unmarshal(data, &c); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	d := docker.New(*upstream)
	if _, err := d.Info(ctx); err != nil {
		return err
	}
	name, digest, _ := strings.Cut(c.Image, "@")
	if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
		name = name[:colon]
	}
	p, err := dockerproxy.ForComponent(&c, name+"@"+digest, *gpus, *apparmor)
	if err != nil {
		return err
	}
	p.Reserved = []string{c.Name, "htc-" + c.Name}
	for _, b := range p.Binds {
		v := docker.Volume{Name: b.Volume, Driver: "local", Options: dockerproxy.BindVolumeOptions(b.Path),
			Labels: map[string]string{"org.htcondor.zygote.volume": b.Volume, "org.htcondor.zygote.bind": c.JobLabel}}
		if _, err := d.CreateVolume(ctx, v); err != nil {
			return err
		}
		defer func() { _ = d.RemoveVolume(context.WithoutCancel(ctx), b.Volume) }()
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	m := dockerproxy.New(*upstream, *dir, log, func(r dockerproxy.Refusal) {
		fmt.Fprintf(os.Stderr, "refused %s for %s: %s (%d more)\n", r.Request, r.Component, r.Reason, r.Repeats)
	})
	at, err := m.Serve(c.Name, p)
	if err != nil {
		return err
	}
	log.Info("serving", "socket", at+"/"+dockerproxy.SocketName)
	<-ctx.Done()
	m.Close()
	return nil
}
