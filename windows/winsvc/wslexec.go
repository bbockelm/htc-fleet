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

	"golang.org/x/sys/windows/registry"

	"github.com/bbockelm/htc-fleet/windows/wsl"
)

// wslExe is the WSL command.
func wslExe() string {
	return filepath.Join(os.Getenv("SystemRoot"), "System32", "wsl.exe")
}

// Command is a program that runs as htc-fleet, with pipes of its own: the
// service runs the link so.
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
	out, err := s.run(ctx, append([]string{wslExe()}, args...))
	text := strings.TrimSpace(strings.ReplaceAll(string(out), "\x00", ""))
	if err != nil {
		return text, fmt.Errorf("wsl %s: %w: %s", strings.Join(args, " "), err, text)
	}
	return text, nil
}

// run runs a program as htc-fleet, in its profile, until it ends.
func (s *Session) run(ctx context.Context, argv []string) ([]byte, error) {
	env, err := s.Token.Environ(false)
	if err != nil {
		return nil, err
	}
	return runAs(ctx, s.Token, s.Profile, append(env, "WSL_UTF8=1"), argv)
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

// Import registers the distribution from the root file system, and returns
// what wsl.exe printed.
func (s *Session) Import(ctx context.Context, p Paths) (string, error) {
	return s.WSL(ctx, "--import", wsl.Distribution, p.WSL, p.RootFS, "--version", "2")
}

// Configure turns off interop and drive mounting in the distribution's
// registration, and makes root its default user. It runs this program as
// htc-fleet, since the registration is that account's.
func (s *Session) Configure(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if out, err := s.run(ctx, []string{exe, "wsl-flags"}); err != nil {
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

// lxssKey is where WSL keeps a user's distributions, in the user's registry.
const lxssKey = `Software\Microsoft\Windows\CurrentVersion\Lxss`

// registeredInRegistry says whether htc-fleet has its distribution, from its
// registry, which Logon loaded, and without wsl.exe.
func (s *Session) registeredInRegistry() (bool, error) {
	u, err := s.Token.GetTokenUser()
	if err != nil {
		return false, err
	}
	k, err := registry.OpenKey(registry.USERS, u.User.Sid.String()+`\`+lxssKey, registry.ENUMERATE_SUB_KEYS)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = k.Close() }()
	names, err := k.ReadSubKeyNames(-1)
	if err != nil {
		return false, err
	}
	for _, name := range names {
		d, err := registry.OpenKey(k, name, registry.QUERY_VALUE)
		if err != nil {
			return false, err
		}
		v, _, err := d.GetStringValue("DistributionName")
		_ = d.Close()
		if err == nil && strings.EqualFold(v, wsl.Distribution) {
			return true, nil
		}
	}
	return false, nil
}
