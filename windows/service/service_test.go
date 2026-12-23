package service

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/windows/distress"
	"github.com/htcondor/htc-fleet/windows/link"
	"github.com/htcondor/htc-fleet/windows/wsl"
)

// fake is Windows for the service, with the real link behind io.Pipes.
type fake struct {
	t      *testing.T
	places wsl.Places
	lp     link.Paths

	mu         sync.Mutex
	vmStale    bool
	linkErr    error
	links      int
	restarts   []bool
	stopped    bool // the distribution is stopped, so the next link starts a new boot
	awake      bool
	inputs     map[uint32]time.Duration
	current    *fakeConn
	ran        [][]string
	settingsN  int
	noZygote   bool          // htc-zygote is not installed, and cannot be
	block      chan struct{} // commands wait on it, or on the link ending
	cancelled  []string      // the commands that stopped before block let them go
	removed    []int         // for each Unregister, how many links had started by then
	linkUp     bool          // a link runs
	prepareErr error         // what Prepare returns
}

type fakeConn struct {
	io.Reader
	in   *io.PipeWriter
	done chan error
}

func (c *fakeConn) Write(p []byte) (int, error) { return c.in.Write(p) }
func (c *fakeConn) Close() error                { return c.in.Close() }
func (c *fakeConn) Wait() error                 { return <-c.done }

func newFake(t *testing.T, conf string) *fake {
	dir := t.TempDir()
	f := &fake{t: t, inputs: map[uint32]time.Duration{}}
	f.places = wsl.Places{Conf: filepath.Join(dir, "win", "htc-fleet.conf"), Dir: filepath.Join(dir, "win", "config.d")}
	f.lp = link.Paths{
		Run:       filepath.Join(dir, "run"),
		WSLConf:   filepath.Join(dir, "etc", "wsl.conf"),
		ZygoteDir: filepath.Join(dir, "etc", "htc-zygote", "config.d"),
		CA:        filepath.Join(dir, "etc", "htc-zygote", "windows-ca.pem"),
		Jobs:      filepath.Join(dir, "jobs"),
		Uptime:    filepath.Join(dir, "uptime"),
	}
	for _, d := range []string{f.places.Dir, filepath.Dir(f.lp.WSLConf), f.lp.Jobs} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, f.places.Conf, conf)
	write(t, f.lp.Uptime, "100.0 50.0\n")
	write(t, f.lp.WSLConf, wsl.DistroConf())
	return f
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *fake) Settings() (*wsl.Settings, error) {
	f.mu.Lock()
	f.settingsN++
	f.mu.Unlock()
	return wsl.Load(f.places)
}

func (f *fake) Prepare(_ context.Context, _ *wsl.Settings, step func(string)) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prepareErr != nil {
		step("importing the distribution")
		return false, f.prepareErr
	}
	return f.vmStale, nil
}

// Link starts the real link, as wsl.exe would. The link remembers the
// wsl.conf the distribution started with, once per boot.
func (f *fake) Link(ctx context.Context) (Conn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.linkErr != nil {
		return nil, f.linkErr
	}
	if f.stopped {
		if err := os.RemoveAll(f.lp.Run); err != nil {
			return nil, err
		}
		f.stopped = false
	}
	f.links++
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	l := link.New(f.lp, outW)
	l.Run = func(ctx context.Context, args []string, line func(string)) (int, error) {
		f.mu.Lock()
		f.ran = append(f.ran, args)
		block, noZygote := f.block, f.noZygote
		f.mu.Unlock()
		if noZygote && args[0] != "htc-zygote" {
			line("Docker does not answer")
			return 1, nil
		}
		if block != nil && args[0] == "htc-zygote" {
			select {
			case <-block:
			case <-ctx.Done():
				f.mu.Lock()
				f.cancelled = append(f.cancelled, strings.Join(args, " "))
				f.mu.Unlock()
				return -1, ctx.Err()
			}
		}
		line("ran " + strings.Join(args, " "))
		if args[len(args)-1] == "enroll" {
			line("To try again: sudo htc-zygote enroll")
		}
		return 0, nil
	}
	if err := l.RememberBoot(); err != nil {
		return nil, err
	}
	c := &fakeConn{Reader: outR, in: inW, done: make(chan error, 1)}
	go func() {
		err := l.Serve(ctx, inR, 10*time.Millisecond)
		_ = outW.Close()
		_ = inR.Close()
		f.mu.Lock()
		f.linkUp = false
		f.mu.Unlock()
		c.done <- err
	}()
	go func() {
		<-ctx.Done()
		_ = inW.Close()
	}()
	f.current, f.linkUp = c, true
	return c, nil
}

// Restart stops the distribution, as wsl --terminate would. The link goes on
// as a wsl.exe does that has not noticed yet: it sends the state of the
// stopped distribution until the service closes it.
func (f *fake) Restart(_ context.Context, vm bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restarts = append(f.restarts, vm)
	f.stopped = true
	if vm {
		f.vmStale = false
	}
	return nil
}

func (f *fake) Places() wsl.Places { return f.places }

func (f *fake) Owner(*wsl.Settings) wsl.Owner {
	return wsl.Owner{IdleSeconds: 600, Load: 0.25, Sessions: 1}
}

func (f *fake) Input(session uint32, idle time.Duration) {
	f.mu.Lock()
	f.inputs[session] = idle
	f.mu.Unlock()
}

func (f *fake) Host() (wsl.Host, error) {
	return wsl.HostFrom([]wsl.Route{{Prefix: netip.MustParsePrefix("0.0.0.0/0"), NextHop: netip.MustParseAddr("10.0.0.1"),
		Hardware: true, Up: true}}, []netip.Addr{netip.MustParseAddr("10.0.0.5")}, "nat"), nil
}

func (f *fake) Machine() wsl.Machine { return wsl.Machine{Hostname: "PC-1", Serial: "S123"} }

func (f *fake) KeepAwake(on bool) {
	f.mu.Lock()
	f.awake = on
	f.mu.Unlock()
}

func (f *fake) Logs() ([]string, error) { return []string{"a log line"}, nil }

func (f *fake) Unregister(_ context.Context, line func(string)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.linkUp {
		return errors.New("the link runs")
	}
	f.removed = append(f.removed, f.links)
	line("unregistered")
	return nil
}

func (f *fake) get(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// eventually waits for cond, failing after a while.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func fileHas(path, text string) func() bool {
	return func() bool {
		data, err := os.ReadFile(path) //nolint:gosec // a test's file
		return err == nil && strings.Contains(string(data), text)
	}
}

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func start(t *testing.T, f *fake) (*Service, *logBuffer) {
	t.Helper()
	logs := &logBuffer{}
	s := New(f, log.New(logs, "", 0))
	s.Timing = Timing{Report: 10 * time.Millisecond, Reload: 20 * time.Millisecond, Backoff: time.Millisecond,
		MaxBackoff: 5 * time.Millisecond, Steady: time.Hour, Silent: time.Hour, DistressAt: time.Hour, DistressGap: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return s, logs
}

const baseConf = "FLEETD_URL = https://fleet.example.org\nFLEET_POOL = pool.example.org\n"

// The link gets the machine, htc-zygote's files, the owner and the host.
func TestServiceReports(t *testing.T) {
	f := newFake(t, baseConf)
	_, logs := start(t, f)
	eventually(t, "the machine", fileHas(filepath.Join(f.lp.Run, "machine"), "Serial = S123"))
	eventually(t, "the owner", fileHas(filepath.Join(f.lp.Run, "owner"), "OwnerIdleSeconds = 600"))
	eventually(t, "the host", fileHas(filepath.Join(f.lp.Run, "host"), "HostAddresses = 10.0.0.5"))
	eventually(t, "htc-zygote's settings",
		fileHas(filepath.Join(f.lp.ZygoteDir, "20-windows-00-htc-fleet.conf"), "FLEET_POOL = pool.example.org"))
	eventually(t, "the owner logged", func() bool { return strings.Contains(logs.String(), "the owner is away") })

	// A new file in config.d reaches htc-zygote.
	write(t, filepath.Join(f.places.Dir, "50-site.conf"), "FLEET_EXTRA = 1\n")
	eventually(t, "the new file", fileHas(filepath.Join(f.lp.ZygoteDir, "20-windows-10-50-site.conf"), "FLEET_EXTRA = 1"))
	eventually(t, "htc-zygote reloaded", func() bool {
		found := false
		f.get(func() {
			for _, r := range f.ran {
				if strings.Join(r, " ") == "systemctl reload-or-restart htc-zygote.service" {
					found = true
				}
			}
		})
		return found
	})

	// Its log reaches the distribution.
	eventually(t, "the log in the distribution", fileHas(filepath.Join(f.lp.Run, "log"), "the owner is away"))
	f.get(func() {
		if f.links != 1 {
			t.Errorf("the link started %d times", f.links)
		}
	})
}

// The distribution starts again for a new wsl.conf only once no job runs,
// and the virtual machine for new .wslconfig settings.
func TestServiceRestart(t *testing.T) {
	f := newFake(t, baseConf)
	write(t, f.lp.WSLConf, "# an older wsl.conf\n")
	job := filepath.Join(f.lp.Jobs, "docker-1.scope")
	if err := os.Mkdir(job, 0o755); err != nil {
		t.Fatal(err)
	}
	s, logs := start(t, f)
	eventually(t, "the new wsl.conf written", fileHas(f.lp.WSLConf, "[interop]"))
	// Windows stays awake once a state with the job came: that state did
	// not restart the distribution.
	eventually(t, "Windows kept awake", func() bool {
		awake := false
		f.get(func() { awake = f.awake })
		return awake
	})
	f.get(func() {
		if len(f.restarts) != 0 {
			t.Fatalf("restarted while a job ran: %v", f.restarts)
		}
	})
	if err := os.Remove(job); err != nil {
		t.Fatal(err)
	}
	links := func(n int) func() bool {
		return func() bool {
			got := 0
			f.get(func() { got = f.links })
			return got >= n
		}
	}
	eventually(t, "the second link", links(2))
	f.get(func() {
		f.vmStale = true
		if len(f.restarts) != 1 || f.restarts[0] || f.awake {
			t.Errorf("restarts = %v, awake = %v", f.restarts, f.awake)
		}
	})
	eventually(t, "the third link", links(3))
	f.get(func() {
		if len(f.restarts) != 2 || !f.restarts[1] {
			t.Errorf("restarts = %v, want [false true]", f.restarts)
		}
	})
	if !strings.Contains(logs.String(), "restarting WSL's virtual machine") ||
		!strings.Contains(logs.String(), "restarting the distribution") {
		t.Errorf("log:\n%s", logs)
	}
	// It is no problem of the link's.
	if strings.Contains(logs.String(), "link: ") || strings.Contains(strings.Join(s.status(), "\n"), "Problem: ") {
		t.Errorf("status %q, log:\n%s", s.status(), logs)
	}
}

// client talks to the service as htc-wsl does over the pipe.
type client struct {
	t   *testing.T
	c   net.Conn
	dec *wsl.Decoder
}

func newClient(t *testing.T, s *Service, who Client) *client {
	a, b := net.Pipe()
	go func() { _ = s.Serve(context.Background(), b, who); _ = b.Close() }()
	t.Cleanup(func() { _ = a.Close() })
	return &client{t: t, c: a, dec: wsl.NewDecoder(a)}
}

func (c *client) do(command string) (lines []string, code string) {
	c.t.Helper()
	if err := wsl.NewReport(KindControl).Set("Command", command).Encode(c.c); err != nil {
		c.t.Fatal(err)
	}
	for {
		r, err := c.dec.Decode()
		if err != nil {
			c.t.Fatal(err)
		}
		if l, ok := r.Get("Line"); ok {
			lines = append(lines, l)
		}
		if e, ok := r.Get("Exit"); ok {
			return lines, e
		}
	}
}

func TestServiceControl(t *testing.T) {
	f := newFake(t, baseConf+"ZYGOTE_WSL_USERS_MAY_PAUSE = False\n")
	s, logs := start(t, f)
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	eventually(t, "the settings", func() bool { return s.status() != nil && s.settingsLoaded() })

	user := newClient(t, s, Client{Session: 2, User: `PC\ann`})
	lines, code := user.do("status")
	if code != "0" || !strings.Contains(strings.Join(lines, "\n"), "Distribution: running") ||
		lines[len(lines)-1] != "ran htc-zygote status" {
		t.Errorf("status: %s %q", code, lines)
	}
	if _, code := user.do("pause"); code != "2" {
		t.Errorf("a user paused: %s", code)
	}
	if _, code := user.do("enroll"); code != "2" {
		t.Errorf("a user enrolled: %s", code)
	}
	if _, code := user.do("rm"); code != "2" {
		t.Errorf("rm: %s", code)
	}
	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	if lines, code := admin.do("pause"); code != "0" || lines[0] != "ran htc-zygote pause" {
		t.Errorf("pause: %s %q", code, lines)
	}
	if lines, code := admin.do("enroll"); code != "0" || lines[len(lines)-1] != "To try again: htc-wsl enroll" {
		t.Errorf("enroll: %s %q", code, lines)
	}
	if lines, code := admin.do("logs"); code != "0" || lines[0] != "a log line" {
		t.Errorf("logs: %s %q", code, lines)
	}
	if !strings.Contains(logs.String(), `PC\it asked to pause`) {
		t.Errorf("log:\n%s", logs)
	}

	// A session's helper.
	if err := wsl.NewReport(KindInput).Set("IdleMs", "1500").Encode(user.c); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the input", func() bool {
		d := time.Duration(0)
		f.get(func() { d = f.inputs[2] })
		return d == 1500*time.Millisecond
	})
}

// A command stops in the distribution when its client hangs up, and a client
// gives one command at a time.
func TestServiceControlHangUp(t *testing.T) {
	f := newFake(t, baseConf)
	block := make(chan struct{})
	f.block = block
	s, _ := start(t, f)
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	eventually(t, "the settings", func() bool { return s.status() != nil && s.settingsLoaded() })

	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	ran := func(want string) func() bool {
		return func() bool {
			found := false
			f.get(func() {
				found = slices.ContainsFunc(f.ran, func(a []string) bool { return strings.Join(a, " ") == want })
			})
			return found
		}
	}
	if err := wsl.NewReport(KindControl).Set("Command", "enroll").Encode(admin.c); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the enrollment", ran("htc-zygote enroll"))
	if lines, code := admin.do("status"); code != "2" || len(lines) != 1 || lines[0] != "one command at a time" {
		t.Errorf("a second command: %s %q", code, lines)
	}
	_ = admin.c.Close()
	eventually(t, "the enrollment to stop", func() bool {
		var stopped []string
		f.get(func() { stopped = slices.Clone(f.cancelled) })
		return slices.Equal(stopped, []string{"htc-zygote enroll"})
	})

	close(block)
	other := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	if lines, code := other.do("enroll"); code != "0" || lines[0] != "ran htc-zygote enroll" {
		t.Errorf("enroll again: %s %q", code, lines)
	}
}

func (s *Service) settingsLoaded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings != nil
}

func TestAllowed(t *testing.T) {
	may := &wsl.Settings{UsersMayPause: true}
	user, admin := Client{}, Client{Admin: true}
	for _, c := range []struct {
		cmd  string
		c    Client
		s    *wsl.Settings
		want bool
	}{
		{"status", user, nil, true},
		{"pause", user, may, true},
		{"resume", user, may, true},
		{"pause", user, &wsl.Settings{}, false},
		{"pause", user, nil, false},
		{"pause", admin, nil, true},
		{"enroll", user, may, false},
		{"key", user, may, false},
		{"logs", user, may, false},
		{"enroll", admin, nil, true},
		{"shell", admin, may, false},
		{Uninstall, admin, may, false},
		{Uninstall, Client{System: true}, nil, true},
	} {
		if got := Allowed(c.cmd, c.c, c.s); got != c.want {
			t.Errorf("Allowed(%s, admin=%v) = %v", c.cmd, c.c.Admin, got)
		}
	}
}

// Status says why htc-zygote is not installed.
func TestServiceStatusProblem(t *testing.T) {
	f := newFake(t, baseConf)
	f.noZygote = true
	s, logs := start(t, f)
	c := newClient(t, s, Client{})
	has := func(want string) func() bool {
		return func() bool {
			lines, _ := c.do("status")
			return slices.Contains(lines, want)
		}
	}
	const problem = "installing htc-zygote: exit 1: Docker does not answer"
	eventually(t, "the problem", has("Problem: "+problem))
	if !strings.Contains(logs.String(), problem) {
		t.Errorf("log:\n%s", logs)
	}
}

// When the distribution cannot be readied, status says what the service
// does, the problem and, for a problem that someone must fix, what to do.
func TestServiceStatusAdvice(t *testing.T) {
	f := newFake(t, baseConf)
	f.prepareErr = &wsl.ImportError{Cause: "WSL is not installed for every account on this PC",
		Next: "install WSL for every account", WSL: "Error code: Wsl/E_ACCESSDENIED", Err: errors.New("exit status 0xffffffff")}
	s, _ := start(t, f)
	c := newClient(t, s, Client{})
	var lines []string
	eventually(t, "the advice", func() bool {
		lines, _ = c.do("status")
		return slices.Contains(lines, "What to do: install WSL for every account")
	})
	if !slices.Contains(lines, "Problem: importing the distribution failed: WSL is not installed for every account on this PC. "+
		"WSL said: Error code: Wsl/E_ACCESSDENIED") {
		t.Errorf("status:\n%s", strings.Join(lines, "\n"))
	}
	if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "Step: ") }) {
		t.Errorf("status without the step:\n%s", strings.Join(lines, "\n"))
	}

	// A problem that passes by itself has no advice.
	f.get(func() { f.prepareErr = errors.New("htc-fleet's registry: busy") })
	eventually(t, "the advice gone", func() bool {
		lines, _ = c.do("status")
		return slices.Contains(lines, "Problem: htc-fleet's registry: busy") &&
			!slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "What to do: ") })
	})
	f.get(func() { f.prepareErr = nil })
	eventually(t, "the distribution", func() bool {
		lines, _ = c.do("status")
		return slices.Contains(lines, "Distribution: running") &&
			!slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "Step: ") })
	})
}

// A command in flight when the link ends is answered.
func TestServiceCommandWhenDown(t *testing.T) {
	f := newFake(t, baseConf)
	s := New(f, log.New(io.Discard, "", 0))
	if _, err := s.command(context.Background(), "status", func(string) {}); err == nil ||
		!strings.Contains(err.Error(), "not running") {
		t.Fatalf("a command with no link: %v", err)
	}
	s, _ = start(t, f)
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	unblock := make(chan struct{})
	f.get(func() { f.block = unblock })
	done := make(chan error, 1)
	go func() {
		_, err := s.command(context.Background(), "enroll", func(string) {})
		done <- err
	}()
	eventually(t, "the command running", func() bool {
		n := 0
		f.get(func() { n = len(f.ran) })
		return n > 0
	})
	f.get(func() { _ = f.current.Close() })
	select {
	case err := <-done:
		if err == nil {
			t.Error("a command whose link ended was answered as done")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the command was not answered")
	}
	close(unblock)
}

// When the link does not start, fleetd hears of it, once per gap.
func TestServiceDistress(t *testing.T) {
	f := newFake(t, baseConf)
	f.linkErr = errors.New("WSL is not installed")
	logs := &logBuffer{}
	s := New(f, log.New(logs, "", 0))
	s.Timing = Timing{Report: 10 * time.Millisecond, Reload: time.Hour, Backoff: time.Millisecond,
		MaxBackoff: 2 * time.Millisecond, Steady: time.Hour, Silent: time.Hour, DistressAt: 20 * time.Millisecond, DistressGap: time.Hour}
	var mu sync.Mutex
	var problems []string
	s.Distress = func(_ context.Context, _ *wsl.Settings, problem string) error {
		mu.Lock()
		problems = append(problems, problem)
		mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	eventually(t, "a distress report", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(problems) > 0
	})
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(problems) != 1 || !strings.Contains(problems[0], "WSL is not installed") {
		t.Errorf("problems = %q", problems)
	}
	if lines := s.status(); !strings.Contains(strings.Join(lines, "\n"), "Problem: starting the link: WSL is not installed") {
		t.Errorf("status = %q", lines)
	}
}

// bubble is Windows for the service in a synctest bubble: run says what each
// link does.
type bubble struct {
	*fake
	run func(n int, states *io.PipeWriter, gone <-chan struct{})
	n   int
}

type bubbleConn struct {
	*io.PipeReader
	done chan struct{}
	stop context.CancelFunc
}

func (c *bubbleConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *bubbleConn) Close() error                { c.stop(); return nil }
func (c *bubbleConn) Wait() error                 { <-c.done; return nil }

func (b *bubble) Link(ctx context.Context) (Conn, error) {
	b.n++
	r, w := io.Pipe()
	ctx, stop := context.WithCancel(ctx)
	c := &bubbleConn{PipeReader: r, done: make(chan struct{}), stop: stop}
	go func(n int) {
		defer close(c.done)
		b.run(n, w, ctx.Done())
		_ = w.Close()
	}(b.n)
	return c, nil
}

// talk sends a state every five seconds for d, as a link does.
func talk(w *io.PipeWriter, gone <-chan struct{}, d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
		_ = wsl.NewReport(wsl.KindState).Set("JobsRunning", "0").Set("WslConfCurrent", "true").Encode(w)
		select {
		case <-gone:
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// distresses runs the service for d in the bubble, and returns when fleetd
// heard from it and what.
func distresses(t *testing.T, d time.Duration, run func(n int, w *io.PipeWriter, gone <-chan struct{})) (at []time.Duration, problems []string, links int) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		b := &bubble{fake: newFake(t, baseConf), run: run}
		s := New(b, log.New(io.Discard, "", 0))
		began := time.Now()
		s.Distress = func(_ context.Context, _ *wsl.Settings, problem string) error {
			at, problems = append(at, time.Since(began)), append(problems, problem)
			return nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), d)
		defer cancel()
		s.Run(ctx)
		links = b.n
	})
	return at, problems, links
}

// The time that the distribution has been down for starts again after a link
// that ran well.
func TestServiceDownSince(t *testing.T) {
	at, problems, _ := distresses(t, 4*time.Hour, func(n int, w *io.PipeWriter, gone <-chan struct{}) {
		if n == 2 {
			talk(w, gone, 2*time.Hour)
		}
	})
	if len(at) != 1 || at[0] < 2*time.Hour+15*time.Minute || at[0] > 2*time.Hour+25*time.Minute {
		t.Errorf("fleetd heard at %v: %q", at, problems)
	}
}

// A link that says nothing more is ended, and fleetd hears of it if that goes
// on.
func TestServiceSilentLink(t *testing.T) {
	at, problems, links := distresses(t, time.Hour, func(n int, w *io.PipeWriter, gone <-chan struct{}) {
		if n == 1 {
			talk(w, gone, 10*time.Minute)
		}
		<-gone
	})
	if links < 4 || len(at) != 1 || !strings.Contains(problems[0], "the distribution said nothing for 5m0s") {
		t.Errorf("%d links; fleetd heard at %v: %q", links, at, problems)
	}
}

// A report that did not reach fleetd is sent again soon, and one that did only
// after the gap.
func TestServiceDistressAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &bubble{fake: newFake(t, baseConf), run: func(int, *io.PipeWriter, <-chan struct{}) {}}
		s := New(b, log.New(io.Discard, "", 0))
		began := time.Now()
		var at []time.Duration
		s.Distress = func(context.Context, *wsl.Settings, string) error {
			at = append(at, time.Since(began))
			if len(at) < 3 {
				return errors.New("no network")
			}
			return nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Hour)
		defer cancel()
		s.Run(ctx)
		if len(at) != 4 || at[2] > 90*time.Minute || at[3]-at[2] < s.Timing.DistressGap {
			t.Errorf("tries at %v", at)
		}
	})
}

func TestDistresser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reporting.key")
	key, err := ReportingKey(path)
	if err != nil {
		t.Fatal(err)
	}

	// Sent to fleetd.
	var got []byte
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != api.DistressPath {
			http.NotFound(w, r)
			return
		}
		got, _ = io.ReadAll(r.Body)
	}))
	defer srv.Close()
	d := &Distresser{Key: key, Machine: func() wsl.Machine { return wsl.Machine{Hostname: "PC-1"} }, Client: srv.Client()}
	if err := d.Send(context.Background(), &wsl.Settings{URL: srv.URL + "/"}, "down"); err != nil {
		t.Fatal(err)
	}
	u, err := distress.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := u.Verify(); err != nil || r.Problem != "down" || r.Machine.Hostname != "PC-1" || !r.Key.Equal(key.PublicKey()) {
		t.Fatalf("fleetd got %+v, %v", r, err)
	}

	// The key is kept.
	again, err := ReportingKey(path)
	if err != nil || !again.PublicKey().Equal(key.PublicKey()) {
		t.Fatalf("the key changed: %v", err)
	}
}

// Distress reports trust the certificate authorities of
// AUTH_SSL_CLIENT_CAFILE, besides Windows'.
func TestDistresserCA(t *testing.T) {
	key, err := ReportingKey(filepath.Join(t.TempDir(), "reporting.key"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	d := &Distresser{Key: key, Machine: func() wsl.Machine { return wsl.Machine{} }, Client: &http.Client{Timeout: time.Minute}}
	if err := d.Send(t.Context(), &wsl.Settings{URL: srv.URL}, "down"); err == nil {
		t.Fatal("trusted a certificate authority that nothing names")
	}
	if err := d.Send(t.Context(), &wsl.Settings{URL: srv.URL, CAFile: "ca.pem", CA: ca}, "down"); err != nil {
		t.Fatal(err)
	}
	if d.Client.Transport != nil {
		t.Error("the client given was changed")
	}
}

// The certificate authorities of AUTH_SSL_CLIENT_CAFILE reach the
// distribution, and follow changes to the file.
func TestServiceCA(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "ca.pem")
	first := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: testCert(t)})
	write(t, file, string(first))
	f := newFake(t, baseConf+"AUTH_SSL_CLIENT_CAFILE = "+file+"\n")
	start(t, f)
	eventually(t, "the certificates", fileHas(f.lp.CA, string(first)))
	eventually(t, "the setting that names them",
		fileHas(filepath.Join(f.lp.ZygoteDir, "20-windows-90-ca.conf"), "AUTH_SSL_CLIENT_CAFILE = "+wsl.ZygoteCA))
	second := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: testCert(t)})
	write(t, file, string(second))
	eventually(t, "the new certificates", fileHas(f.lp.CA, string(second)))
}

// testCert is a new certificate authority, in DER.
func testCert(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func TestOnlyFleetd(t *testing.T) {
	const f = "https://fleet.example.org"
	for in, want := range map[string]string{
		"Open https://fleet.example.org/device?code=AB12 and enter AB12": "Open https://fleet.example.org/device?code=AB12 and enter AB12",
		"Open https://fleet.example.org.evil.test/device":                "Open (an address not under FLEETD_URL)",
		"Open http://fleet.example.org/device":                           "Open (an address not under FLEETD_URL)",
		"Code: AB12":                                                     "Code: AB12",
		"see https://fleet.example.org":                                  "see https://fleet.example.org",
	} {
		if got := OnlyFleetd(in, f+"/"); got != want {
			t.Errorf("OnlyFleetd(%q) = %q", in, got)
		}
	}
	if got := OnlyFleetd("https://fleet.example.org/x", ""); got != "(an address not under FLEETD_URL)" {
		t.Errorf("with no FLEETD_URL: %q", got)
	}
}

// Uninstall stops the link for good and removes the distribution, for the
// installer alone.
func TestServiceUninstall(t *testing.T) {
	f := newFake(t, baseConf)
	s, _ := start(t, f)
	eventually(t, "the link", fileHas(filepath.Join(f.lp.Run, "owner"), "Owner"))
	admin := newClient(t, s, Client{Session: 3, User: `PC\it`, Admin: true})
	if lines, code := admin.do(Uninstall); code != "2" || len(lines) != 1 || !strings.Contains(lines[0], `PC\it`) {
		t.Errorf("an administrator uninstalled: %s %q", code, lines)
	}
	installer := newClient(t, s, Client{User: `NT AUTHORITY\SYSTEM`, Admin: true, System: true})
	if lines, code := installer.do(Uninstall); code != "0" || !slices.Contains(lines, "unregistered") {
		t.Fatalf("uninstall: %s %q", code, lines)
	}
	// Again: it answers, and no link started in between.
	if _, code := installer.do(Uninstall); code != "0" {
		t.Errorf("uninstall again: %s", code)
	}
	var removed []int
	f.get(func() { removed = slices.Clone(f.removed) })
	if len(removed) != 2 || removed[0] != removed[1] {
		t.Errorf("links when removed: %v", removed)
	}
	if lines, _ := admin.do("status"); !slices.Contains(lines, "Problem: removed, for the uninstall") {
		t.Errorf("status: %q", lines)
	}
}

// Uninstall while the link does not start.
func TestServiceUninstallWhenDown(t *testing.T) {
	f := newFake(t, baseConf)
	f.linkErr = errors.New("wsl.exe: no")
	s, _ := start(t, f)
	installer := newClient(t, s, Client{System: true})
	if lines, code := installer.do(Uninstall); code != "0" || !slices.Contains(lines, "unregistered") {
		t.Fatalf("uninstall: %s %q", code, lines)
	}
}
