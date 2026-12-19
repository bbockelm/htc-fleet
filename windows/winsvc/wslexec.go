//go:build windows

package winsvc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/bbockelm/htc-fleet/windows/wsl"
)

// wslExe is the WSL command.
func wslExe() string {
	return filepath.Join(os.Getenv("SystemRoot"), "System32", "wsl.exe")
}

// Command is a program that runs as htc-fleet.
func (s *Session) Command(ctx context.Context, program string, args ...string) (*exec.Cmd, error) {
	env, err := s.Token.Environ(false)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, program, args...) //nolint:gosec // wsl.exe or htc-wsl.exe itself
	cmd.Env = append(slices.Clip(env), "WSL_UTF8=1")
	cmd.Dir = s.Profile
	cmd.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(s.Token), HideWindow: true, CreationFlags: createNoWindow}
	return cmd, nil
}

// WSL runs wsl.exe as htc-fleet and returns what it printed.
func (s *Session) WSL(ctx context.Context, args ...string) (string, error) {
	cmd, err := s.Command(ctx, wslExe(), args...)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	text := strings.TrimSpace(strings.ReplaceAll(out.String(), "\x00", ""))
	if err != nil {
		return text, fmt.Errorf("wsl %s: %w: %s", strings.Join(args, " "), err, text)
	}
	return text, nil
}

// Registered says whether htc-fleet has its distribution.
func (s *Session) Registered(ctx context.Context) (bool, error) {
	out, err := s.WSL(ctx, "--list", "--quiet")
	if err != nil {
		// wsl.exe fails when no distribution is registered at all.
		if strings.Contains(out, "no installed distributions") || strings.Contains(out, "WSL_E_DEFAULT_DISTRO_NOT_FOUND") {
			return false, nil
		}
		return false, err
	}
	return slices.Contains(strings.Fields(out), wsl.Distribution), nil
}

// Import registers the distribution from the root file system.
func (s *Session) Import(ctx context.Context, p Paths) error {
	_, err := s.WSL(ctx, "--import", wsl.Distribution, p.WSL, p.RootFS, "--version", "2")
	return err
}

// Configure turns off interop and drive mounting in the distribution's
// registration, and makes root its default user. It runs this program as
// htc-fleet, since the registration is that account's.
func (s *Session) Configure(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd, err := s.Command(ctx, exe, "wsl-flags")
	if err != nil {
		return err
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// WSLFlags is the command "wsl-flags", which runs as htc-fleet.
func WSLFlags() error {
	return configureDistribution(wsl.Distribution, 0, wslFlagsNone)
}

// WriteWSLConfig writes .wslconfig in htc-fleet's profile, and says whether
// it changed.
func (s *Session) WriteWSLConfig(text string) (bool, error) {
	path := filepath.Join(s.Profile, ".wslconfig")
	text = strings.ReplaceAll(text, "\n", "\r\n")
	if old, err := os.ReadFile(path); err == nil && string(old) == text { //nolint:gosec // htc-fleet's profile
		return false, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return true, os.WriteFile(path, []byte(text), 0o644) //nolint:gosec // WSL reads it as htc-fleet
}
