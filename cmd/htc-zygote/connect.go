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
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/internal/agent"
	"github.com/htcondor/htc-fleet/internal/setup"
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
// screen follows. It changes nothing on a machine that is connected to
// another fleet or waits for a fleet's staff to approve it, whose settings an
// administrator wrote for another fleet, or when the service does not answer
// as a fleet.
type connector struct {
	lock func(ctx context.Context) (func(), error)
	load func() (settingsNow, error)
	// enrolled reads this machine's state without the agent.
	enrolled func() (service string, enrolled bool, err error)
	// waiting reads, without the agent, the service whose staff this
	// machine waits for, or "" if it waits for none.
	waiting func() (service string, err error)
	probe   func(ctx context.Context, service string) error
	keys    func(ctx context.Context, service string) ([]string, error)
	install func(ctx context.Context, service string, keys []string) error
	status  func(ctx context.Context) (*agent.Overview, error)
	connect func(ctx context.Context, uid int) (io.ReadCloser, error)
	out     io.Writer
	wait    time.Duration // for the agent to start with the service
	follow  time.Duration // for the enrollment's first word
}

// settingsNow is what connect needs of the machine's settings.
type settingsNow struct {
	service string
	from    string // where the service is set: a file and line, agent.FromState or agent.FromDefault
}

// administered reports whether a file of an administrator's, rather than
// install, names the service.
func (s settingsNow) administered() bool {
	return s.from != "" && s.from != agent.FromState && s.from != agent.FromDefault && !strings.HasPrefix(s.from, agent.InstallConf+":")
}

// hostOf returns the host of a service's address, or the address if it has
// none.
func hostOf(service string) string {
	if u, err := url.Parse(service); err == nil && u.Host != "" {
		return u.Host
	}
	return service
}

// waitsFor is what connect says of a machine that waits for the staff of
// waits to approve it: that it waits already, if waits is service, and
// otherwise an error.
func waitsFor(waits, service string) (string, error) {
	if waits == service {
		return fmt.Sprintf("This machine already waits for approval at %s. It connects by itself once staff approve it.", hostOf(waits)), nil
	}
	return "", fmt.Errorf("this machine waits for approval at %s; to connect it elsewhere, try again once staff there have answered", hostOf(waits))
}

// connectedElsewhere is the answer for a machine that is connected to
// another fleet, or to one that cannot be told.
func connectedElsewhere(service string) error {
	if service == "" {
		return errors.New("this machine is connected to a fleet; to connect it elsewhere, remove it there first")
	}
	return fmt.Errorf("this machine is connected to %s; to connect it elsewhere, remove it there first", service)
}

func (c *connector) run(ctx context.Context, address string, uid int) error {
	service, err := serviceAddress(address)
	if err != nil {
		return err
	}
	unlock, err := c.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(c.out, format+"\n", args...) }
	now, loadErr := c.load()
	setUp := loadErr == nil && now.service == service
	if loadErr == nil && !setUp && now.administered() {
		return fmt.Errorf("this machine's settings name another fleet, which they keep: %s, in %s", now.service, now.from)
	}
	if note, err := c.standing(ctx, service, setUp); err != nil || note != "" {
		if note != "" {
			say("%s", note)
		}
		return err
	}
	if err := c.probe(ctx, service); err != nil {
		return fmt.Errorf("%w; nothing on this machine was changed", err)
	}
	if !setUp {
		keys, err := c.keys(ctx, service)
		if err != nil {
			return err
		}
		if err := c.install(ctx, service, keys); err != nil {
			return err
		}
		if now, err = c.load(); err != nil {
			return err
		}
		if now.service != service {
			return fmt.Errorf("this machine's settings name another fleet, which they keep: %s", now.service)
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
	return c.begin(ctx, service, uid)
}

// standing says how this machine stands with service, which is set up if
// the settings name it, by the agent's word or, if it does not answer, by
// its state. It refuses if the machine is connected to another fleet or
// waits for another's staff, and returns what to say if there is nothing to
// do: the machine is connected to service, or waits for its staff.
func (c *connector) standing(ctx context.Context, service string, setUp bool) (string, error) {
	o, err := c.status(ctx)
	if err != nil {
		waits, err := c.waiting()
		if err != nil {
			return "", err
		}
		if waits != "" {
			return waitsFor(waits, service)
		}
		was, enrolled, err := c.enrolled()
		switch {
		case err != nil:
			return "", err
		case enrolled && was != service:
			return "", connectedElsewhere(was)
		}
		return "", nil
	}
	waits := o.WaitsAt
	if waits == "" && o.HostID == "" && !o.Revoked && o.Awaiting != nil && o.Awaiting.Ended == "" {
		waits = o.Service // an agent that does not say where it waits
	}
	switch {
	case waits != "":
		return waitsFor(waits, service)
	case o.Enrolled && !o.Revoked && o.Service != service:
		return "", connectedElsewhere(o.Service)
	case o.EnrolledElsewhere != "" && o.Service == service:
		return "", fmt.Errorf("this machine waits for %s to answer, and stays connected to %s until it does; try again later",
			service, o.EnrolledElsewhere)
	case o.EnrolledElsewhere != "" && o.EnrolledElsewhere != service:
		// The settings name another service, which has yet to say that it
		// knows this machine.
		return "", connectedElsewhere(o.EnrolledElsewhere)
	case o.Enrolled && !o.Revoked && setUp:
		return "This machine is connected to " + service + ".", nil
	}
	return "", nil
}

// begin starts the enrollment, which goes on by itself, and says how it
// begins.
func (c *connector) begin(ctx context.Context, service string, uid int) error {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(c.out, format+"\n", args...) }
	first, cancel := context.WithTimeout(ctx, c.follow)
	defer cancel()
	goesOn := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		say("The fleet has not answered yet. This machine goes on connecting by itself; the HTC Fleet app shows how it stands.")
		return nil
	}
	body, err := c.connect(first, uid)
	if err != nil {
		if first.Err() != nil {
			return goesOn()
		}
		return err
	}
	defer func() { _ = body.Close() }()
	var ev agent.EnrollEvent
	if err := json.NewDecoder(body).Decode(&ev); err != nil {
		if first.Err() != nil {
			return goesOn()
		}
		return errors.New("the agent stopped. To try again: sudo htc-zygote enroll")
	}
	switch {
	case ev.Code != nil:
		say("To connect this machine, open %s and check that it shows the code %s.", ev.Code.VerificationURI, ev.Code.UserCode)
	case ev.Awaiting != nil:
		say("Accepted by %s. Waiting for staff to approve it.", ev.Awaiting.Owner)
	case ev.Note != "":
		say("%s", ev.Note)
	case ev.Fail != "":
		return errors.New(ev.Fail)
	case ev.Done:
		say("This machine is connected to %s.", service)
	}
	return nil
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

// fleetKeys returns the release keys to trust for the fleet at service:
// those in the file at path, which on a Mac are the package's own.
func fleetKeys(_ context.Context, path, _ string) ([]string, error) {
	if path == "" && runtime.GOOS == "darwin" {
		path = macKeys
	}
	if path == "" {
		return nil, errors.New("want -release-keys")
	}
	return readKeys(path)
}

// connectLock keeps a second connect waiting until the first is over.
func connectLock(ctx context.Context) (func(), error) {
	dir := agent.DefaultPaths().RunDir()
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // the console socket is here too
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "connect.lock"), os.O_CREATE|os.O_RDONLY, 0o600) //nolint:gosec // our own directory
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) //nolint:gosec // a small number
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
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
		lock: connectLock,
		load: func() (settingsNow, error) {
			cfg, err := agent.LoadConfig(f.config)
			if err != nil {
				return settingsNow{}, err
			}
			return settingsNow{service: cfg.Service, from: cfg.Origins()["FLEETD_URL"]}, nil
		},
		enrolled: func() (string, bool, error) {
			cfg, err := agent.LoadConfig(f.config)
			if err != nil {
				cfg = agent.DefaultPaths()
			}
			return agent.EnrolledWith(cfg)
		},
		waiting: func() (string, error) {
			cfg, err := agent.LoadConfig(f.config)
			if err != nil {
				cfg = agent.DefaultPaths()
			}
			return agent.WaitingAt(cfg)
		},
		probe: func(ctx context.Context, service string) error {
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			cfg, _ := agent.LoadConfig(f.config) // for its roots, if it has any
			return agent.Probe(ctx, cfg, service)
		},
		keys: func(ctx context.Context, service string) ([]string, error) {
			return fleetKeys(ctx, f.keys, service)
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
		out:    os.Stdout,
		wait:   time.Minute,
		follow: 20 * time.Second,
	}
	return c.run(ctx, f.service, uid)
}
