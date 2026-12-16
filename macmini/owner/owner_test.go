//go:build darwin

package owner

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIdle(t *testing.T) {
	for _, c := range []struct {
		name            string
		p               Presence
		strict, lenient int // without and with jobs while somebody is logged in
	}{
		{"away", Presence{InputIdle: 900, TerminalIdle: 1200}, 900, 900},
		{"left without logging out", Presence{InputIdle: 900, TerminalIdle: 1200, LoggedIn: true}, 0, 900},
		{"types over SSH", Presence{InputIdle: 900, TerminalIdle: 3, LoggedIn: true}, 0, 3},
		{"watches the screen from elsewhere", Presence{InputIdle: 900, TerminalIdle: 900, ScreenSharing: true}, 0, 0},
		{"input cannot be read", Presence{InputIdle: -1, TerminalIdle: 900}, 0, 0},
		{"simulated", Simulate("900\n"), 900, 900},
		{"simulated login", Simulate("900 login\n"), 0, 900},
		{"simulation missing", Simulate(""), 0, 0},
	} {
		if got := c.p.Idle(false); got != c.strict {
			t.Errorf("%s: %d, want %d", c.name, got, c.strict)
		}
		if got := c.p.Idle(true); got != c.lenient {
			t.Errorf("%s, login allowed: %d, want %d", c.name, got, c.lenient)
		}
	}
}

const session = `<dictionary> {
  SessionInfo : <array> {
    0 : <dictionary> {
      kCGSSessionOnConsoleKey : FALSE
      kCGSSessionUserNameKey : student
    }
  }
}`

func TestLoggedIn(t *testing.T) {
	if !loggedIn(session) {
		t.Error("a session put aside by fast user switching was missed")
	}
	for _, text := range []string{"  No such key\n", "  kCGSSessionUserNameKey : loginwindow\n"} {
		if loggedIn(text) {
			t.Errorf("nobody is logged in: %q", text)
		}
	}
}

func TestScreenSharing(t *testing.T) {
	const head = "Proto Recv-Q Send-Q  Local Address          Foreign Address        (state)\n"
	for text, want := range map[string]bool{
		head + "tcp4       0      0  10.0.0.5.5900          10.0.0.9.52011         ESTABLISHED\n": true,
		head + "tcp4       0      0  10.0.0.5.52011         10.0.0.9.5900          ESTABLISHED\n": false, // this Mac looks at another
		head + "tcp4       0      0  *.5900                 *.*                    LISTEN\n":      false,
	} {
		if shared(text) != want {
			t.Errorf("want %v for %q", want, text)
		}
	}
}

func TestTerminalIdle(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	if got := terminalIdle(filepath.Join(dir, "ttys*"), now, 77); got != 77 {
		t.Error("no terminal:", got)
	}
	for name, ago := range map[string]time.Duration{"ttys001": time.Hour, "ttys002": time.Minute} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now.Add(-ago), now); err != nil {
			t.Fatal(err)
		}
	}
	if got := terminalIdle(filepath.Join(dir, "ttys*"), now, 1<<30); got != 60 {
		t.Error("the busiest terminal counts:", got)
	}
}
