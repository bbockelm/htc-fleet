//go:build windows

package winsvc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/bbockelm/htc-fleet/windows/service"
	"github.com/bbockelm/htc-fleet/windows/wsl"
)

// InstallConf is the file that the installer writes from its properties.
const InstallConf = "00-install.conf"

// Setup is the command "setup", which the installer runs as SYSTEM: it
// makes htc-wsl's directories, htc-fleet and the reporting key, and writes
// the installer's properties FLEETD_URL and FLEET_RELEASE_KEYS, when given,
// to config.d\00-install.conf. The service imports the distribution when it
// starts.
func Setup(fleetd, keys string) error {
	p, err := DefaultPaths()
	if err != nil {
		return err
	}
	for _, d := range []struct{ path, sddl string }{
		{p.Data, sddlAdmins}, {p.ConfDir, sddlAdmins}, {p.State, sddlSystem}, {filepath.Dir(p.Log), sddlAdmins},
	} {
		if err := mkdirACL(d.path, d.sddl); err != nil {
			return fmt.Errorf("%s: %w", d.path, err)
		}
	}
	if fleetd != "" || keys != "" {
		text, err := wsl.InstallConf(fleetd, keys)
		if err != nil {
			return err
		}
		//nolint:gosec // settings, not secret
		if err := os.WriteFile(filepath.Join(p.ConfDir, InstallConf), []byte(text), 0o644); err != nil {
			return err
		}
	}
	sid, err := EnsureAccount(p)
	if err != nil {
		return fmt.Errorf("making htc-fleet: %w", err)
	}
	// The distribution's disk is htc-fleet's to write.
	if err := mkdirACL(p.WSL, sddlSystem+"(A;OICI;FA;;;BA)(A;OICI;FA;;;"+sid.String()+")"); err != nil {
		return fmt.Errorf("%s: %w", p.WSL, err)
	}
	if _, err := service.ReportingKey(filepath.Join(p.State, "reporting.key")); err != nil {
		return err
	}
	// Settings that do not load now would keep the service from starting.
	_, err = wsl.Load(p.Places())
	return err
}

// unregisterWait is how long the installer waits for the service to remove
// the distribution.
const unregisterWait = 5 * time.Minute

// unregisterLog is what the service said to Unregister, in htc-wsl's log
// directory, for remove.log.
const unregisterLog = "unregister.log"

// Unregister is the command "unregister", which the installer runs as
// SYSTEM when it uninstalls, before it stops the service: the service stops
// the link for good, and as htc-fleet has htc-zygote leave the fleet, removes
// the distribution and stops WSL. What it said is kept for Remove.
func Unregister(ctx context.Context, out io.Writer) error {
	p, err := DefaultPaths()
	if err != nil {
		return err
	}
	var said strings.Builder
	ctx, cancel := context.WithTimeout(ctx, unregisterWait)
	defer cancel()
	// The installer's Restart Manager stops the service before this runs.
	if err := startStopped(); err != nil {
		_, _ = fmt.Fprintf(&said, "could not start the service: %v\n", err)
	}
	code, err := ControlContext(ctx, service.Uninstall, io.MultiWriter(out, &said))
	for errors.Is(err, errNotRunning) && ctx.Err() == nil {
		// Until the service has started and named its pipe.
		t := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
		case <-t.C:
		}
		t.Stop()
		code, err = ControlContext(ctx, service.Uninstall, io.MultiWriter(out, &said))
	}
	if err == nil && code != 0 {
		err = fmt.Errorf("the service ended with %d", code)
	}
	if err != nil {
		_, _ = fmt.Fprintf(&said, "the service did not remove the distribution: %v\n", err)
		err = errors.Join(err, reportEvent(eventlog.Warning, "Before stopping the htc-wsl service, the uninstall asked it to remove the "+
			"distribution, and it did not; the uninstall goes on, and removes it without the service. This is what came back:\n"+said.String()))
	}
	return errors.Join(err, os.WriteFile(filepath.Join(filepath.Dir(p.Log), unregisterLog),
		[]byte(strings.ReplaceAll(said.String(), "\n", "\r\n")), 0o600))
}

// startStopped starts the service if it is stopped.
func startStopped() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer func() { _ = m.Disconnect() }()
	s, err := m.OpenService(ServiceName)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	st, err := s.Query()
	if err != nil || st.State != svc.Stopped {
		return err
	}
	return s.Start()
}

// logsBefore is what Unregister and the service wrote, read before remove
// deletes it.
func logsBefore(p Paths) string {
	var b strings.Builder
	//nolint:gosec // htc-wsl's own log directory
	if text, err := os.ReadFile(filepath.Join(filepath.Dir(p.Log), unregisterLog)); err == nil {
		b.WriteString("\nWhat the service said when the uninstall asked it to remove the distribution:\n" +
			strings.ReplaceAll(string(text), "\r\n", "\n"))
	} else {
		fmt.Fprintf(&b, "\nNothing came back from the service before it stopped: %v\n", err)
	}
	if lines, err := tail(p.Log, 60); err == nil {
		b.WriteString("\nThe end of htc-wsl.log:\n" + strings.Join(lines, "\n") + "\n")
	}
	return b.String()
}

// removeWait is how long Remove tries again what Windows still has in use:
// the distribution's disk and htc-fleet's profile stay open for a while after
// WSL stops.
const removeWait = time.Minute

// Remove is the command "remove", which the installer runs as SYSTEM when
// it uninstalls, after stopping the service: htc-fleet and htc-wsl's data
// go, and the distribution, if Unregister did not remove it. If something stays,
// remove.log in htc-wsl's log directory says what and why, and so does an
// error in the Application event log, from the source htc-wsl. The uninstall
// goes on either way.
func Remove(ctx context.Context, out io.Writer) error {
	p, err := DefaultPaths()
	if err != nil {
		return err
	}
	before := logsBefore(p)
	var said strings.Builder
	out = io.MultiWriter(out, &said)
	err = remove(ctx, p, out)
	if err == nil {
		return nil
	}
	_, _ = fmt.Fprintln(&said, err)
	said.WriteString(before)
	dir := filepath.Dir(p.Log)
	err = errors.Join(err, reportEvent(eventlog.Error, "Uninstalling HTC Fleet left some of it on this PC; "+
		filepath.Join(dir, "remove.log")+" has this:\n"+said.String()))
	for _, d := range []string{p.Data, dir} {
		if merr := mkdirACL(d, sddlAdmins); merr != nil {
			return errors.Join(err, merr)
		}
	}
	return errors.Join(err, os.WriteFile(filepath.Join(dir, "remove.log"), []byte(strings.ReplaceAll(said.String(), "\n", "\r\n")), 0o600))
}

func remove(ctx context.Context, p Paths, out io.Writer) error {
	say := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format+"\n", args...) }
	var errs []error
	if sess, err := Logon(p); err == nil {
		if err := sess.unregister(ctx, say); err != nil {
			errs = append(errs, err)
			say("%s", sess.where())
		}
		sess.Close()
	} else {
		say("htc-fleet could not log on, so its distribution is not unregistered: %v", err)
	}
	if err := RemoveAccount(ctx, p); err != nil {
		errs = append(errs, fmt.Errorf("removing htc-fleet: %w", err))
	}
	errs = append(errs, until(ctx, removeWait, func() error { return os.RemoveAll(p.Data) }), RemovePipeKey())
	return errors.Join(errs...)
}

// eventSource is the source of htc-wsl's events in the Application log.
const eventSource = "htc-wsl"

// reportEvent puts an event of the uninstall into the Application event log,
// where whoever uninstalled will see it: eventlog.Error or eventlog.Warning.
func reportEvent(kind uint32, text string) error {
	if err := eventlog.InstallAsEventCreate(eventSource, eventlog.Error|eventlog.Warning); err != nil &&
		!strings.HasSuffix(err.Error(), "already exists") {
		return fmt.Errorf("the event source: %w", err)
	}
	l, err := eventlog.Open(eventSource)
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	text = strings.ReplaceAll(text, "\n", "\r\n")
	if kind == eventlog.Warning {
		return l.Warning(2, text)
	}
	return l.Error(1, text)
}

// registered says whether htc-fleet has its distribution: from its registry,
// or, if that cannot be read, from wsl.exe.
func (s *Session) registered(ctx context.Context) (bool, error) {
	registered, err := s.registeredInRegistry()
	if err == nil {
		return registered, nil
	}
	registered, werr := s.Registered(ctx)
	if werr != nil {
		return false, errors.Join(fmt.Errorf("htc-fleet's registry: %w", err), werr)
	}
	return registered, nil
}

// unregister has htc-zygote leave the fleet, and deletes the distribution and
// its disk.
func (s *Session) unregister(ctx context.Context, say func(string, ...any)) error {
	registered, err := s.registered(ctx)
	if err != nil {
		say("whether the distribution is registered is not known: %v", err)
	} else if !registered {
		say("the distribution is not registered")
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if text, err := s.WSL(rctx, "--distribution", wsl.Distribution, "--user", "root", "--exec", "/usr/local/sbin/htc-zygote", "remove"); err != nil {
		say("htc-zygote remove: %v", err)
	} else if text != "" {
		say("%s", text)
	}
	err = until(ctx, removeWait, func() error {
		_, err := s.WSL(ctx, "--unregister", wsl.Distribution)
		if err != nil {
			if registered, rerr := s.registered(ctx); rerr == nil && !registered {
				return nil
			}
		}
		return err
	})
	// What WSL still runs for htc-fleet keeps its profile open.
	if _, err := s.WSL(ctx, "--shutdown"); err != nil {
		say("%v", err)
	}
	return err
}

// until runs f each second until it succeeds, and returns its last error if
// it has not after d.
func until(ctx context.Context, d time.Duration, f func() error) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	for {
		err := f()
		if err == nil {
			return nil
		}
		t := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
	}
}

// Control is htc-wsl's commands that go to the service: it prints what
// comes back and returns the exit code.
func Control(command string, out io.Writer) (int, error) {
	return ControlContext(context.Background(), command, out)
}

// ControlContext is Control, which hangs up when ctx ends; the command then
// stops in the service.
func ControlContext(ctx context.Context, command string, out io.Writer) (int, error) {
	f, err := DialPipe()
	if err != nil {
		return 1, err
	}
	defer func() { _ = f.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = f.Close() })
	defer stop()
	if err := wsl.NewReport(service.KindControl).Set("Command", command).Encode(f); err != nil {
		return 1, err
	}
	dec := wsl.NewDecoder(f)
	for {
		r, err := dec.Decode()
		if err != nil {
			return 1, fmt.Errorf("the service: %w", err)
		}
		if l, ok := r.Get("Line"); ok {
			_, _ = fmt.Fprintln(out, l)
		}
		if e, ok := r.Get("Exit"); ok {
			code, err := strconv.Atoi(e)
			if err != nil || code < 0 {
				code = 1
			}
			return code, nil
		}
	}
}
