package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/htcondor/htc-fleet/windows/wsl"
)

// What the people who use htc-wsl send the service, over its pipe.
const (
	KindInput   = "input"   // a session's helper: IdleMs
	KindControl = "control" // htc-wsl's commands: Command
)

// Client is who is on the other end of the pipe.
type Client struct {
	Session uint32
	User    string
	Admin   bool // a member of the administrators, elevated
	System  bool // LocalSystem: the installer
}

// Uninstall is the installer's command, before it stops the service: the
// link stops for good, and htc-zygote leaves the fleet, and the distribution
// goes, from the service.
const Uninstall = "uninstall"

// Controls are the commands that people may give, and whether only
// administrators may.
var Controls = []string{"status", "pause", "resume", "enroll", "key", "logs"}

// Allowed says whether a client may give a command.
func Allowed(command string, c Client, s *wsl.Settings) bool {
	switch command {
	case "status":
		return true
	case "pause", "resume":
		return c.Admin || s != nil && s.UsersMayPause
	case "enroll", "key", "logs":
		return c.Admin
	case Uninstall:
		return c.System
	}
	return false
}

// Serve answers one client of the pipe until it hangs up.
func (s *Service) Serve(ctx context.Context, rw io.ReadWriter, c Client) error {
	var mu sync.Mutex
	send := func(r *wsl.Report) error {
		mu.Lock()
		defer mu.Unlock()
		return r.Encode(rw)
	}
	// A command stops when its client hangs up.
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	var busy atomic.Bool
	defer func() {
		cancel()
		running.Wait()
	}()
	dec := wsl.NewDecoder(rw)
	for {
		r, err := dec.Decode()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch r.Kind {
		case KindInput:
			v, _ := r.Get("IdleMs")
			ms, err := strconv.ParseUint(v, 10, 32)
			if err != nil {
				return fmt.Errorf("an input report with IdleMs = %q", v)
			}
			s.P.Input(c.Session, time.Duration(ms)*time.Millisecond)
		case KindControl:
			name, _ := r.Get("Command")
			if !busy.CompareAndSwap(false, true) {
				_ = send(wsl.NewReport(wsl.KindResult).Set("Line", "one command at a time").Set("Exit", "2"))
				continue
			}
			running.Go(func() {
				line := func(l string) { _ = send(wsl.NewReport(wsl.KindResult).Set("Line", l)) }
				code := s.control(ctx, name, c, line)
				busy.Store(false)
				_ = send(wsl.NewReport(wsl.KindResult).Set("Exit", strconv.Itoa(code)))
			})
		default:
			return fmt.Errorf("a report of kind %q", r.Kind)
		}
	}
}

// control carries out one command.
func (s *Service) control(ctx context.Context, name string, c Client, line func(string)) int {
	s.mu.Lock()
	settings := s.settings
	s.mu.Unlock()
	if !Allowed(name, c, settings) {
		if name == Uninstall {
			s.logf("%s asked to remove the distribution, and only LocalSystem may", who(c))
			line(fmt.Sprintf("only LocalSystem may do that; this client is %s, in session %d", who(c), c.Session))
			return 2
		}
		if name == "pause" || name == "resume" {
			line("only administrators may " + name + " lending on this PC")
		} else {
			line(fmt.Sprintf("%q: only administrators may do that, or there is no such command", name))
		}
		return 2
	}
	switch name {
	case Uninstall:
		s.logf("%s asked to remove the distribution, to uninstall", who(c))
		return s.uninstall(ctx, line)
	case "logs":
		lines, err := s.P.Logs()
		for _, l := range lines {
			line(l)
		}
		if err != nil {
			line(err.Error())
			return 1
		}
		return 0
	case "status":
		for _, l := range s.status() {
			line(l)
		}
		if settings != nil {
			line("Settings:")
			for l := range strings.SplitSeq(strings.TrimSpace(settings.Text()), "\n") {
				line("  " + l)
			}
		}
	case "enroll":
		url := ""
		if settings != nil {
			url = settings.URL
		}
		inner := line
		line = func(l string) { inner(OnlyFleetd(l, url)) }
	}
	if name != "status" {
		s.logf("%s asked to %s", who(c), name)
	}
	// What htc-zygote tells people to run goes through htc-wsl here.
	code, err := s.command(ctx, name, func(l string) { line(strings.ReplaceAll(l, "sudo htc-zygote ", "htc-wsl ")) })
	if err != nil {
		line(err.Error())
		return 1
	}
	return code
}

func who(c Client) string {
	if c.User == "" {
		return fmt.Sprintf("session %d", c.Session)
	}
	return c.User
}

// status is the service's own part of "htc-wsl status".
func (s *Service) status() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	if s.conn == nil {
		out = append(out, "Distribution: not running")
		if s.step != "" {
			out = append(out, "Step: "+s.step)
		}
		if s.lastErr != "" {
			out = append(out, "Problem: "+s.lastErr)
		}
		if s.advice != "" {
			out = append(out, "What to do: "+s.advice)
		}
	} else {
		out = append(out, "Distribution: running")
		if s.state.known {
			out = append(out, fmt.Sprintf("Jobs running: %d", s.state.jobs))
			if s.state.problem != "" {
				out = append(out, "Problem: "+s.state.problem)
			}
		}
	}
	switch {
	case !s.known:
	case s.reason == "":
		out = append(out, "Owner: away")
	default:
		out = append(out, "Owner: here ("+s.reason+")")
	}
	if s.vmStale || s.state.known && !s.state.wslConfCurrent {
		out = append(out, "Restart: waiting for jobs to finish, for new settings")
	}
	return out
}

var urlRE = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>]+`)

// OnlyFleetd hides, in what "htc-zygote enroll" prints, any address that is
// not under FLEETD_URL.
func OnlyFleetd(line, fleetd string) string {
	prefix := strings.TrimRight(fleetd, "/")
	return urlRE.ReplaceAllStringFunc(line, func(u string) string {
		if prefix != "" && (u == prefix || strings.HasPrefix(u, prefix+"/") || strings.HasPrefix(u, prefix+"?")) {
			return u
		}
		return "(an address not under FLEETD_URL)"
	})
}
