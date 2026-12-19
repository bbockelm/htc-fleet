//go:build windows

package winsvc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/windows/service"
	"github.com/bbockelm/htc-fleet/windows/wsl"
)

// InstallConf is the file that the installer writes from its one property.
const InstallConf = "00-install.conf"

// Setup is the command "setup", which the installer runs as SYSTEM: it
// makes htc-wsl's directories, htc-fleet and the reporting key, and writes
// FLEETD_URL, when given, to config.d\00-install.conf. The service imports
// the distribution when it starts.
func Setup(fleetd string) error {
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
	if fleetd != "" {
		if err := writeInstallConf(p, fleetd); err != nil {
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

// writeInstallConf writes FLEETD_URL as the installer was given it.
func writeInstallConf(p Paths, fleetd string) error {
	u, err := url.Parse(fleetd)
	if err != nil || u.Scheme != "https" || u.Host == "" || strings.ContainsAny(fleetd, " \t\r\n\\$") {
		return fmt.Errorf("FLEETD_URL %q is not an https address", fleetd)
	}
	text := "# Written by the installer from its FLEETD_URL property; it writes it again on each install.\n" +
		wsl.KnobURL + " = " + fleetd + "\n"
	return os.WriteFile(filepath.Join(p.ConfDir, InstallConf), []byte(text), 0o644) //nolint:gosec // settings, not secret
}

// Remove is the command "remove", which the installer runs as SYSTEM when
// it uninstalls, after stopping the service: htc-zygote leaves the fleet,
// and the distribution, htc-fleet and htc-wsl's data go.
func Remove(ctx context.Context, out io.Writer) error {
	p, err := DefaultPaths()
	if err != nil {
		return err
	}
	var errs []error
	if sess, err := Logon(p); err == nil {
		if registered, err := sess.Registered(ctx); err == nil && registered {
			rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			if text, err := sess.WSL(rctx, "--distribution", wsl.Distribution, "--user", "root", "--exec",
				"/usr/bin/htc-zygote", "remove"); err != nil {
				_, _ = fmt.Fprintf(out, "htc-zygote remove: %v\n", err)
			} else if text != "" {
				_, _ = fmt.Fprintln(out, text)
			}
			cancel()
			if _, err := sess.WSL(ctx, "--unregister", wsl.Distribution); err != nil {
				errs = append(errs, err)
			}
		}
		sess.Close()
	} else {
		_, _ = fmt.Fprintf(out, "htc-fleet could not log on, so its distribution stays: %v\n", err)
	}
	if err := RemoveAccount(p); err != nil {
		errs = append(errs, fmt.Errorf("removing htc-fleet: %w", err))
	}
	if err := os.RemoveAll(p.Data); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Control is htc-wsl's commands that go to the service: it prints what
// comes back and returns the exit code.
func Control(command string, out io.Writer) (int, error) {
	f, err := DialPipe()
	if err != nil {
		return 1, err
	}
	defer func() { _ = f.Close() }()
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
