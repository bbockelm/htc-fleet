// Package setup puts the agent on a machine and takes it off again.
package setup

import (
	"context"
	_ "embed" // for the units
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bbockelm/htc-zygote/internal/agent"
)

//go:embed htc-zygote.service
var service string

//go:embed htc.slice
var slice string

const (
	serviceUnit = "htc-zygote.service"
	sliceUnit   = "htc.slice"

	// LocalBinary is where the installer script puts the program, and
	// PackagedBinary where a package does.
	LocalBinary    = "/usr/local/sbin/htc-zygote"
	PackagedBinary = "/usr/sbin/htc-zygote"

	localUnits    = "/etc/systemd/system"
	packagedUnits = "/usr/lib/systemd/system"
)

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Packaged reports whether a package owns the installation.
func Packaged() bool { return exists(filepath.Join(packagedUnits, serviceUnit)) }

func writeUnits(dir, binary string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // a system directory
		return err
	}
	for name, text := range map[string]string{
		serviceUnit: strings.ReplaceAll(service, "@BINARY@", binary),
		sliceUnit:   slice,
	} {
		if err := replace(filepath.Join(dir, name), []byte(text)); err != nil {
			return err
		}
	}
	return nil
}

func replace(path string, data []byte) error {
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil { //nolint:gosec // no secrets
		return err
	}
	return os.Rename(tmp, path)
}

// PackageFiles writes below root the files that a package owns, apart from
// PackagedBinary.
func PackageFiles(root string) error {
	return writeUnits(filepath.Join(root, packagedUnits), PackagedBinary)
}

// Install sets this machine up and starts the agent. Settings that are there
// already are kept.
func Install(ctx context.Context, cfg agent.Config) error {
	if !exists("/run/systemd/system") {
		return errors.New("this machine does not run systemd")
	}
	path := agent.DefaultConfigPath
	if !exists(path) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // no secrets
			return err
		}
		data, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return err
		}
		if err := replace(path, append(data, '\n')); err != nil {
			return err
		}
	}
	now, err := agent.LoadConfig(path)
	if err != nil {
		return err
	}
	if cfg.Service != "" && now.Service != cfg.Service {
		fmt.Printf("Keeping the settings in %s, which name another service: %s\n", path, now.Service)
	}
	if !Packaged() {
		binary, err := os.Executable()
		if err != nil {
			return err
		}
		if err := writeUnits(localUnits, binary); err != nil {
			return err
		}
	}
	for _, args := range [][]string{
		{"daemon-reload"},
		{"enable", "--quiet", serviceUnit},
		{"reload-or-restart", serviceUnit}, // starts it if it is not running
	} {
		if err := systemctl(ctx, args...); err != nil {
			return err
		}
	}
	return nil
}

// Stop stops the agent for good, and with it every container.
func Stop(ctx context.Context) error {
	if !exists("/run/systemd/system") || systemctl(ctx, "cat", serviceUnit) != nil {
		return nil
	}
	return systemctl(ctx, "disable", "--now", "--quiet", serviceUnit)
}

// RemoveFiles deletes what Install and the agent have written. What belongs to
// a package stays.
func RemoveFiles(ctx context.Context, cfg *agent.Config) error {
	var errs []error
	if !Packaged() {
		for _, f := range []string{filepath.Join(localUnits, serviceUnit), filepath.Join(localUnits, sliceUnit), LocalBinary} {
			if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		if exists("/run/systemd/system") {
			errs = append(errs, systemctl(ctx, "daemon-reload"))
		}
	}
	for _, d := range []string{cfg.StateDir, cfg.RunDir, filepath.Dir(agent.DefaultConfigPath)} {
		errs = append(errs, os.RemoveAll(d))
	}
	return errors.Join(errs...)
}

func systemctl(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "systemctl", args...).CombinedOutput() //nolint:gosec // fixed arguments
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
