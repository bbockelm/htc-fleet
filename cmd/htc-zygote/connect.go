package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/internal/agent"
	"github.com/bbockelm/htc-fleet/internal/setup"
)

// macKeys are the release keys of the Mac package.
const macKeys = "/opt/htc-zygote/release-keys"

// serviceAddress checks the address of a fleet service that somebody was
// given, and returns it without a final slash. It must be https, and plain
// enough to show and to pass on unquoted.
func serviceAddress(s string) (string, error) {
	u, err := url.Parse(s)
	switch {
	case err != nil:
		return "", fmt.Errorf("%q is not an address: %w", s, err)
	case !strings.HasPrefix(s, "https://") || u.Host == "" || u.Opaque != "":
		return "", fmt.Errorf("%q is not an https address", s)
	case u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return "", fmt.Errorf("%q has more than a host and a path", s)
	}
	for _, r := range s {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~:/[]", r) {
			return "", fmt.Errorf("%q has a character that a fleet's address does not: %q", s, r)
		}
	}
	return strings.TrimRight(s, "/"), nil
}

// connector connects a machine to a fleet service: it sets htc-zygote up
// for the service if it is not, and starts an enrollment that a user at the
// screen follows.
type connector struct {
	load    func() (*agent.Config, error)
	keys    func() ([]string, error)
	install func(ctx context.Context, service string, keys []string) error
	status  func(ctx context.Context) (*agent.Overview, error)
	connect func(ctx context.Context, uid int) (io.ReadCloser, error)
	out     io.Writer
	wait    time.Duration // for the agent to start with the service
}

func (c *connector) run(ctx context.Context, address string, uid int) error {
	service, err := serviceAddress(address)
	if err != nil {
		return err
	}
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(c.out, format+"\n", args...) }
	cfg, err := c.load()
	if err != nil || cfg.Service != service {
		if err == nil {
			if o, err := c.status(ctx); err == nil && o.Enrolled && !o.Revoked {
				return fmt.Errorf("this machine is connected to %s; to connect it elsewhere, remove it there first", o.Service)
			}
		}
		keys, err := c.keys()
		if err != nil {
			return err
		}
		if err := c.install(ctx, service, keys); err != nil {
			return err
		}
		if cfg, err = c.load(); err != nil {
			return err
		}
		if cfg.Service != service {
			return fmt.Errorf("this machine's settings name another fleet, which they keep: %s", cfg.Service)
		}
	}
	o, err := c.agentFor(ctx, service)
	if err != nil {
		return err
	}
	if o.Enrolled && !o.Revoked {
		say("This machine is connected to %s.", service)
		return nil
	}
	body, err := c.connect(ctx, uid)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	dec := json.NewDecoder(body)
	for {
		var ev agent.EnrollEvent
		if err := dec.Decode(&ev); err != nil {
			return errors.New("the agent stopped. To try again: sudo htc-zygote enroll")
		}
		switch {
		case ev.Code != nil:
			say("To connect this machine, open %s and check that it shows the code %s.", ev.Code.VerificationURI, ev.Code.UserCode)
			return nil
		case ev.Awaiting != nil:
			say("Accepted by %s. Waiting for staff to approve it.", ev.Awaiting.Owner)
			return nil
		case ev.Note != "":
			say("%s", ev.Note)
		case ev.Fail != "":
			return errors.New(ev.Fail)
		case ev.Done:
			say("This machine is connected to %s.", service)
			return nil
		}
	}
}

// agentFor waits for the agent to answer for the service.
func (c *connector) agentFor(ctx context.Context, service string) (*agent.Overview, error) {
	deadline := time.Now().Add(c.wait)
	for {
		o, err := c.status(ctx)
		if err == nil && o.Service == service {
			return o, nil
		}
		if time.Now().After(deadline) {
			if err == nil {
				err = fmt.Errorf("it answers for %s", o.Service)
			}
			return nil, fmt.Errorf("the agent did not start for %s: %w", service, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// connectCommand is "htc-zygote connect -service URL -for UID": what the Mac
// app runs, once an administrator approved it, to connect the Mac. UID is the
// user who may follow the enrollment on the console socket.
func connectCommand(ctx context.Context, f flags) error {
	if f.config != agent.ConfigFile {
		return errors.New("connect takes no -config")
	}
	uid := f.forUID
	if uid < 0 {
		var err error
		if uid, err = strconv.Atoi(os.Getenv("SUDO_UID")); err != nil {
			return errors.New("want -for and the ID of the user who follows the enrollment")
		}
	}
	c := &connector{
		load: func() (*agent.Config, error) { return agent.LoadConfig(f.config) },
		keys: func() ([]string, error) {
			path := f.keys
			if path == "" && runtime.GOOS == "darwin" {
				path = macKeys
			}
			if path == "" {
				return nil, errors.New("want -release-keys")
			}
			return readKeys(path)
		},
		install: setup.Install,
		status: func(ctx context.Context) (*agent.Overview, error) {
			cfg, err := agent.LoadConfig(f.config)
			if err != nil {
				return nil, err
			}
			resp, err := ask(ctx, cfg, http.MethodGet, "/status")
			if err != nil {
				return nil, err
			}
			defer func() { _ = resp.Body.Close() }()
			var o agent.Overview
			return &o, json.NewDecoder(resp.Body).Decode(&o)
		},
		connect: func(ctx context.Context, uid int) (io.ReadCloser, error) {
			cfg, err := agent.LoadConfig(f.config)
			if err != nil {
				return nil, err
			}
			resp, err := ask(ctx, cfg, http.MethodPost, "/connect?for="+strconv.Itoa(uid))
			if err != nil {
				return nil, err
			}
			return resp.Body, nil
		},
		out:  os.Stdout,
		wait: time.Minute,
	}
	return c.run(ctx, f.service, uid)
}
