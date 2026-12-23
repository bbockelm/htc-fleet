//go:build windows

package winsvc

import (
	"bufio"
	"context"
	"crypto/mldsa"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/htc-fleet/release"
	"github.com/htcondor/htc-fleet/windows/service"
	"github.com/htcondor/htc-fleet/windows/wsl"
)

// Platform is Windows, for package service.
type Platform struct {
	P   Paths
	Log *log.Logger
	Key *mldsa.PrivateKey

	tracker *tracker
	power   *powerRequest

	mu       sync.Mutex
	session  *Session
	settings *wsl.Settings
	load     loadMeter
	metered  string // what was last logged of the network's cost
}

var _ service.Platform = (*Platform)(nil)

// NewPlatform makes the platform.
func NewPlatform(p Paths, logger *log.Logger, key *mldsa.PrivateKey) (*Platform, error) {
	power, err := newPowerRequest("Jobs run in the htc-fleet WSL distribution")
	if err != nil {
		return nil, err
	}
	return &Platform{P: p, Log: logger, Key: key, tracker: newTracker(), power: power}, nil
}

// Close logs htc-fleet off and ends the helpers.
func (w *Platform) Close() {
	w.tracker.stopHelpers()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.session != nil {
		w.session.Close()
		w.session = nil
	}
}

// Settings reads the settings.
func (w *Platform) Settings() (*wsl.Settings, error) { return wsl.Load(w.P.Places()) }

// Places are where the settings are.
func (w *Platform) Places() wsl.Places { return w.P.Places() }

// vmStaleFile marks .wslconfig as changed since WSL's virtual machine last
// started.
func (w *Platform) vmStaleFile() string { return filepath.Join(w.P.State, "wslconfig-changed") }

// logon logs htc-fleet on, once.
func (w *Platform) logon() (*Session, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.session == nil {
		s, err := Logon(w.P)
		if err != nil {
			return nil, fmt.Errorf("logging htc-fleet on: %w", err)
		}
		w.session = s
	}
	return w.session, nil
}

// Prepare writes .wslconfig and registers the distribution if it is not.
func (w *Platform) Prepare(ctx context.Context, s *wsl.Settings, step func(string)) (bool, error) {
	w.mu.Lock()
	w.settings = s
	w.mu.Unlock()
	sess, err := w.logon()
	if err != nil {
		return false, err
	}
	total, err := totalMemoryMB()
	if err != nil {
		return false, err
	}
	changed, err := sess.WriteWSLConfig(wsl.VMConfig(s, total))
	if err != nil {
		return false, fmt.Errorf("writing .wslconfig: %w", err)
	}
	if changed {
		if err := os.WriteFile(w.vmStaleFile(), nil, 0o600); err != nil {
			return false, err
		}
	}
	registered, err := sess.Registered(ctx)
	if err != nil {
		return false, err
	}
	if !registered {
		step("importing the distribution, which takes a few minutes")
		if err := w.importDistribution(ctx, sess); err != nil {
			return false, err
		}
		step("setting up the distribution")
		if err := sess.Configure(ctx); err != nil {
			return false, fmt.Errorf("configuring the distribution: %w", err)
		}
	}
	_, err = os.Stat(w.vmStaleFile())
	return err == nil, nil
}

// conn is wsl.exe running the link.
type conn struct {
	io.Reader
	io.WriteCloser
	cmd *exec.Cmd
}

func (c *conn) Wait() error { return c.cmd.Wait() }

// Link runs the link: wsl.exe, as htc-fleet, runs htc-wsl-link as root in
// the distribution.
func (w *Platform) Link(ctx context.Context) (service.Conn, error) {
	sess, err := w.logon()
	if err != nil {
		return nil, err
	}
	cmd, err := sess.Command(ctx, wslExe(), "--distribution", wsl.Distribution, "--user", "root", "--exec", wsl.LinkProgram)
	if err != nil {
		return nil, err
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			if line := strings.TrimSpace(strings.ReplaceAll(sc.Text(), "\x00", "")); line != "" {
				w.Log.Printf("wsl.exe: %s", line)
			}
		}
	}()
	return &conn{Reader: out, WriteCloser: in, cmd: cmd}, nil
}

// Unregister has htc-zygote leave the fleet, and removes the distribution
// and stops WSL's virtual machine, as htc-fleet.
func (w *Platform) Unregister(ctx context.Context, line func(string)) error {
	sess, err := w.logon()
	if err != nil {
		return err
	}
	say := func(format string, args ...any) {
		l := fmt.Sprintf(format, args...)
		w.Log.Print(l)
		line(l)
	}
	err = sess.unregister(ctx, say)
	if err != nil {
		say("%s", sess.where())
	}
	return err
}

// Restart stops the distribution. For the virtual machine, it then waits for
// WSL to stop the machine once idle, which only stops htc-fleet's; with
// ZYGOTE_WSL_VM_IDLE_TIMEOUT at -1 it runs wsl --shutdown as htc-fleet.
func (w *Platform) Restart(ctx context.Context, vm bool) error {
	sess, err := w.logon()
	if err != nil {
		return err
	}
	if _, err := sess.WSL(ctx, "--terminate", wsl.Distribution); err != nil {
		return err
	}
	if !vm {
		return nil
	}
	w.mu.Lock()
	idle := w.settings.VMIdleTimeout
	w.mu.Unlock()
	if idle < 0 {
		if _, err := sess.WSL(ctx, "--shutdown"); err != nil {
			return err
		}
	} else {
		t := time.NewTimer(time.Duration(idle)*time.Millisecond + 15*time.Second)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	if err := os.Remove(w.vmStaleFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Owner is who uses the PC now.
func (w *Platform) Owner(s *wsl.Settings) wsl.Owner {
	now := time.Now()
	sessions, err := w.tracker.refresh(now)
	if err != nil {
		w.Log.Print(err)
		return wsl.Owner{Load: -1, Reason: "the sessions cannot be read"}
	}
	w.tracker.startHelpers(w.Log.Printf)
	battery, err := onBattery()
	if err != nil {
		battery = true // as if on battery: jobs stay off unless the setting allows them
	}
	metered, err := networkMetered()
	said := fmt.Sprintf("the network is metered: %v", metered)
	if err != nil {
		metered = false
		said = fmt.Sprintf("whether the network is metered cannot be told, so it counts as not metered: %v", err)
	}
	w.mu.Lock()
	load := w.load.measure(now)
	if said != w.metered {
		w.metered = said
		w.Log.Print(said)
	}
	w.mu.Unlock()
	w.tracker.mu.Lock()
	leaving := w.tracker.leaving
	w.tracker.mu.Unlock()
	boot := now.Add(-time.Duration(tickCount64()) * time.Millisecond) //nolint:gosec // milliseconds since boot fit
	return wsl.Decide(wsl.Inputs{Now: now, Boot: boot, Sessions: sessions, Load: load, Battery: battery, Metered: metered, Leaving: leaving}, s)
}

// Leaving marks Windows as shutting down.
func (w *Platform) Leaving() {
	w.tracker.mu.Lock()
	w.tracker.leaving = true
	w.tracker.mu.Unlock()
}

// Input is a helper's report.
func (w *Platform) Input(session uint32, idle time.Duration) {
	w.tracker.input(session, idle, time.Now())
}

// Host is Windows' networks.
func (w *Platform) Host() (wsl.Host, error) { return readHost() }

// Machine is what Windows knows of the PC.
func (w *Platform) Machine() wsl.Machine {
	return readMachine(release.FormatPublicKey(w.Key.PublicKey()))
}

// KeepAwake keeps Windows from sleeping while on is true.
func (w *Platform) KeepAwake(on bool) {
	if err := w.power.hold(on); err != nil {
		w.Log.Printf("keeping Windows awake: %v", err)
	}
}

// Logs is the end of the service's log.
func (w *Platform) Logs() ([]string, error) { return tail(w.P.Log, 200) }

// tail is the last n lines of a file.
func tail(path string, n int) ([]string, error) {
	f, err := os.Open(path) //nolint:gosec // the service's log
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err == nil && info.Size() > 1<<20 {
		if _, err := f.Seek(-1<<20, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > n {
			lines = lines[1:]
		}
	}
	return lines, sc.Err()
}
