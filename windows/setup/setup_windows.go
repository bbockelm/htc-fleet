//go:build windows

package setup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/windows"

	"github.com/htcondor/htc-fleet/installer"
	"github.com/htcondor/htc-fleet/windows/winsvc"
	"github.com/htcondor/htc-fleet/windows/wsl"
)

// displayFull is the setup program's WixBundleUILevel when it shows its
// window and a person may answer.
const displayFull = 4

// restartCode is what prepare exits with when Windows must restart first.
const restartCode = 3010

// Prepare is "htc-wsl prepare [-service URL] [-log FILE] [-ui LEVEL]", which
// the setup program runs as an administrator before it installs the MSI. It
// checks the fleet's address, or that the PC already has one, then runs
// install.ps1's checks and steps for Windows and WSL. It returns 0 when WSL is
// ready, 3010 when Windows must restart first, and 1 when it cannot go on;
// with the setup program's window up, a message then says why.
func Prepare(args []string) int {
	fs := flag.NewFlagSet("htc-wsl prepare", flag.ContinueOnError)
	service := fs.String("service", "", "the fleet's address")
	logFile := fs.String("log", "", "where to write what it does")
	ui := fs.Int("ui", 0, "the setup program's display level")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "htc-wsl prepare takes -service URL, -log FILE and -ui LEVEL: %q\n", args)
		return 1
	}
	var out io.Writer = os.Stdout
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			defer func() { _ = f.Close() }()
			out = io.MultiWriter(os.Stdout, f)
		}
	}
	fail := func(why string) int {
		_, _ = fmt.Fprintln(out, "htc-fleet: "+why)
		if *ui == displayFull {
			messageBox("HTC Fleet cannot be installed: " + why)
		}
		return 1
	}
	if *service != "" {
		if _, err := CheckService(*service); err != nil {
			return fail(err.Error())
		}
	} else if !setUp() {
		return fail(ErrNoService.Error())
	}
	code, last, err := powerShell(installer.PrepareScript(), out)
	switch {
	case err != nil:
		return fail(err.Error())
	case code == 0 || code == restartCode:
		return code
	}
	why := strings.TrimPrefix(last, "htc-fleet: ")
	if why == "" {
		why = fmt.Sprintf("the checks of Windows and WSL failed with %d", code)
	}
	if *ui == displayFull {
		messageBox("HTC Fleet cannot be installed: " + why)
	}
	return 1
}

// setUp reports whether the installer has set this PC up for a fleet.
func setUp() bool {
	p, err := winsvc.DefaultPaths()
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(p.ConfDir, winsvc.InstallConf))
	return err == nil
}

// powerShell runs a script, which it reads from its standard input, and
// returns its exit code and the last line that it printed.
func powerShell(script string, out io.Writer) (int, string, error) {
	ps := filepath.Join(os.Getenv("SystemRoot"), `System32\WindowsPowerShell\v1.0\powershell.exe`)
	cmd := exec.CommandContext(context.Background(), ps, "-NoProfile", //nolint:gosec // Windows' own PowerShell "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-Command", "& ([scriptblock]::Create([Console]::In.ReadToEnd()))")
	cmd.Stdin = strings.NewReader(script)
	lines := &lastLine{w: out}
	cmd.Stdout, cmd.Stderr = lines, lines
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), lines.last(), nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("PowerShell: %w", err)
	}
	return 0, lines.last(), nil
}

// lastLine passes on what it is given, and keeps the last line that is not
// empty.
type lastLine struct {
	mu   sync.Mutex
	w    io.Writer
	text string
	line string
}

func (l *lastLine) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text += string(b)
	for {
		i := strings.IndexByte(l.text, '\n')
		if i < 0 {
			break
		}
		if s := strings.TrimSpace(l.text[:i]); s != "" {
			l.line = s
		}
		l.text = l.text[i+1:]
	}
	return l.w.Write(b)
}

func (l *lastLine) last() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if s := strings.TrimSpace(l.text); s != "" {
		return s
	}
	return l.line
}

func messageBox(text string) {
	t, err := windows.UTF16PtrFromString(text)
	if err != nil {
		return
	}
	c, _ := windows.UTF16PtrFromString("HTC Fleet Setup")
	_, _ = windows.MessageBox(0, t, c, windows.MB_OK|windows.MB_ICONERROR|windows.MB_SETFOREGROUND|windows.MB_TOPMOST)
}

// Connect is "htc-wsl connect", which the setup program runs at its end, as
// an administrator, in a window of its own: it waits for the distribution as
// install.ps1 does, and if the PC is not enrolled, starts enrolling it and
// opens the page where the person at the screen enters the code.
func Connect(args []string) int {
	if len(args) != 0 {
		return 2
	}
	defer pause()
	ctx := context.Background()
	say := func(s string) { fmt.Println(s) }
	p, err := winsvc.DefaultPaths()
	if err != nil {
		say("htc-fleet: " + err.Error())
		return 1
	}
	fleetd := ""
	if s, err := wsl.Load(p.Places()); err == nil {
		fleetd = s.URL
	}
	say("Waiting for the distribution to start. The first time takes a few minutes.")
	status := func(ctx context.Context) (string, int) {
		var b bytes.Buffer
		code, err := winsvc.ControlContext(ctx, "status", &b)
		if err != nil {
			return b.String(), 1
		}
		return b.String(), code
	}
	text, err := NewWaiter(status, say, say).Wait(ctx)
	if err != nil {
		say("")
		say("What htc-wsl says:")
		for _, l := range Report(text) {
			say("  " + l)
		}
		say("")
		say("The end of its log, " + p.Log + ":")
		for _, l := range tail(p.Log, 20) {
			say("  " + l)
		}
		say("")
		say("htc-fleet: " + err.Error())
		if fleetd != "" {
			say("For help, send what this window shows to the people who run " + fleetd + ".")
		}
		return 1
	}
	if Enrolled(text) {
		say("This PC is connected to its fleet.")
		return 0
	}
	opened := false
	w := &lineWriter{line: func(l string) {
		say(l)
		if a, ok := Address(l, fleetd); ok && !opened {
			opened = true
			openBrowser(a)
		}
	}}
	code, err := winsvc.ControlContext(ctx, "enroll", w)
	w.flush()
	if err != nil {
		say("htc-fleet: " + err.Error())
		return 1
	}
	return code
}

// openBrowser opens an address in the browser of the person at the screen.
// Explorer hands it to the shell of their session, which is not elevated.
func openBrowser(address string) {
	cmd := exec.CommandContext(context.Background(), filepath.Join(os.Getenv("SystemRoot"), "explorer.exe"), address) //nolint:gosec // an https address under FLEETD_URL
	if cmd.Start() == nil {
		go func() { _ = cmd.Wait() }()
	}
}

// pause keeps the window open until the person has read it.
func pause() {
	var mode uint32
	if windows.GetConsoleMode(windows.Handle(os.Stdin.Fd()), &mode) != nil {
		return
	}
	fmt.Println()
	fmt.Print("Press Enter to close this window.")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}

// tail returns the last n lines of a file.
func tail(path string, n int) []string {
	data, err := os.ReadFile(path) //nolint:gosec // htc-wsl's own log
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimRight(string(data), "\r\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, "\r")
	}
	return lines
}

// lineWriter calls line for each line written to it.
type lineWriter struct {
	line func(string)
	rest string
}

func (w *lineWriter) Write(b []byte) (int, error) {
	w.rest += string(b)
	for {
		i := strings.IndexByte(w.rest, '\n')
		if i < 0 {
			return len(b), nil
		}
		w.line(strings.TrimRight(w.rest[:i], "\r"))
		w.rest = w.rest[i+1:]
	}
}

func (w *lineWriter) flush() {
	if w.rest != "" {
		w.line(w.rest)
		w.rest = ""
	}
}
