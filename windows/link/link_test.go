//go:build !windows

// The link runs on Linux; windows/service's tests drive it on Windows.

package link

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/windows/wsl"
)

type world struct {
	t   *testing.T
	l   *Link
	out *syncBuffer
	ran [][]string
	mu  sync.Mutex
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) reports(t *testing.T) []*wsl.Report {
	s.mu.Lock()
	text := s.b.String()
	s.mu.Unlock()
	d := wsl.NewDecoder(strings.NewReader(text))
	var out []*wsl.Report
	for {
		r, err := d.Decode()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
}

func newWorld(t *testing.T) *world {
	dir := t.TempDir()
	p := Paths{
		Run:       filepath.Join(dir, "run"),
		WSLConf:   filepath.Join(dir, "etc", "wsl.conf"),
		ZygoteDir: filepath.Join(dir, "etc", "htc-zygote", "config.d"),
		CA:        filepath.Join(dir, "etc", "htc-zygote", "windows-ca.pem"),
		Jobs:      filepath.Join(dir, "jobs"),
		Uptime:    filepath.Join(dir, "uptime"),
	}
	if err := os.WriteFile(p.Uptime, []byte("81234.56 99.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, out: &syncBuffer{}}
	w.l = New(p, w.out)
	w.l.Run = func(_ context.Context, args []string, line func(string)) (int, error) {
		w.mu.Lock()
		w.ran = append(w.ran, args)
		w.mu.Unlock()
		line("ran " + strings.Join(args, " "))
		return 0, nil
	}
	return w
}

func (w *world) serve(reports ...*wsl.Report) {
	w.t.Helper()
	var b strings.Builder
	for _, r := range reports {
		if err := r.Encode(&b); err != nil {
			w.t.Fatal(err)
		}
	}
	if err := w.l.Serve(context.Background(), strings.NewReader(b.String()), time.Hour); err != nil {
		w.t.Fatal(err)
	}
}

// serveUntil is serve, with the input open until done holds.
func (w *world) serveUntil(what string, done func() bool, reports ...*wsl.Report) {
	w.t.Helper()
	pr, pw := io.Pipe()
	ended := make(chan error, 1)
	go func() { ended <- w.l.Serve(context.Background(), pr, time.Hour) }()
	for _, r := range reports {
		if err := r.Encode(pw); err != nil {
			w.t.Fatal(err)
		}
	}
	for deadline := time.Now().Add(10 * time.Second); !done(); {
		if time.Now().After(deadline) {
			w.t.Fatalf("%s: not in time; ran %q", what, w.commands())
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = pw.Close()
	if err := <-ended; err != nil {
		w.t.Fatal(err)
	}
}

// commands are those that ran, each as one string.
func (w *world) commands() (out []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, args := range w.ran {
		out = append(out, strings.Join(args, " "))
	}
	return out
}

// states counts the states that the link sent.
func (w *world) states() int {
	return len(slices.DeleteFunc(w.out.reports(w.t), func(r *wsl.Report) bool { return r.Kind != wsl.KindState }))
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // a test's file
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Reports become files while the link runs, and the owner and the host go
// when Windows does.
func TestReportsAreFiles(t *testing.T) {
	w := newWorld(t)
	var b strings.Builder
	_ = wsl.Owner{IdleSeconds: 1234, Load: 0.4, Sessions: 1}.Report().Encode(&b)
	_ = wsl.NewReport(wsl.KindMachine).Set("Serial", "ABC").Encode(&b)
	pr, pw := io.Pipe()
	done := make(chan error)
	go func() { done <- w.l.Serve(context.Background(), pr, time.Hour) }()
	if _, err := io.WriteString(pw, b.String()); err != nil {
		t.Fatal(err)
	}
	owner := filepath.Join(w.l.P.Run, "owner")
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(w.l.P.Run, "machine")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no machine file")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := read(t, owner); got != "OwnerIdleSeconds = 1234\nOwnerLoad = 0.40\nOwnerOnBattery = False\nNetworkMetered = False\nSessions = 1\nTime = 81234.56\n" {
		t.Errorf("%q", got)
	}
	if info, _ := os.Stat(owner); info.Mode().Perm() != 0o644 {
		t.Errorf("mode %v", info.Mode())
	}
	if got := read(t, filepath.Join(w.l.P.Run, "machine")); got != "Serial = ABC\n" {
		t.Errorf("%q", got)
	}
	_ = pw.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(owner); !os.IsNotExist(err) {
		t.Error("the owner's report outlived Windows")
	}
	if _, err := os.Stat(filepath.Join(w.l.P.Run, "machine")); err != nil {
		t.Error("the machine's report went")
	}
}

func TestMalformedStops(t *testing.T) {
	w := newWorld(t)
	if err := os.MkdirAll(w.l.P.Run, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.l.P.Run, "host"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.l.Serve(context.Background(), strings.NewReader("Kind = host\nnonsense\n-\n"), time.Hour); err == nil {
		t.Error("read a malformed report")
	}
	if _, err := os.Stat(filepath.Join(w.l.P.Run, "host")); !os.IsNotExist(err) {
		t.Error("the host's report outlived a malformed report")
	}
}

func TestFiles(t *testing.T) {
	w := newWorld(t)
	if err := os.MkdirAll(w.l.P.ZygoteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"20-windows-10-old.conf", "00-install.conf"} {
		if err := os.WriteFile(filepath.Join(w.l.P.ZygoteDir, name), []byte("X = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files := [][2]string{{"20-windows-00-htc-fleet.conf", "FLEETD_URL = https://fleet.example.org\n"}}
	ran := func(n int) func() bool {
		// The link sends its state when it starts, and when it is done with the files.
		return func() bool { return w.states() >= n }
	}
	w.serveUntil("the files", ran(2), wsl.FilesReport(wsl.DistroConf(), files, nil))
	if read(t, w.l.P.WSLConf) != wsl.DistroConf() || read(t, filepath.Join(w.l.P.ZygoteDir, files[0][0])) != files[0][1] {
		t.Error("files not written")
	}
	if _, err := os.Stat(filepath.Join(w.l.P.ZygoteDir, "20-windows-10-old.conf")); !os.IsNotExist(err) {
		t.Error("an old file of Windows stayed")
	}
	if _, err := os.Stat(filepath.Join(w.l.P.ZygoteDir, "00-install.conf")); err != nil {
		t.Error("another file went")
	}
	if len(w.ran) != 2 || strings.Join(w.ran[1], " ") != "systemctl reload-or-restart htc-zygote.service" {
		t.Errorf("%q", w.ran)
	}
	// The same files again change nothing, and wsl.conf is not current until
	// the distribution starts with it.
	w.ran = nil
	w.serveUntil("the same files", ran(4), wsl.FilesReport(wsl.DistroConf(), files, nil))
	if len(w.ran) != 1 || strings.Join(w.ran[0], " ") != "systemctl cat htc-zygote.service" {
		t.Errorf("%q", w.ran)
	}
	state := w.out.reports(t)
	last := state[len(state)-1]
	if v, _ := last.Get("WslConfCurrent"); last.Kind != wsl.KindState || v != "false" {
		t.Errorf("%s %q", last.Kind, last.Text())
	}
	if err := os.Remove(filepath.Join(w.l.P.Run, "wsl.conf.boot")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := w.l.RememberBoot(); err != nil {
		t.Fatal(err)
	}
	w.l.sendState()
	state = w.out.reports(t)
	if v, _ := state[len(state)-1].Get("WslConfCurrent"); v != "true" {
		t.Error(state[len(state)-1].Text())
	}
}

// The certificate authorities of AUTH_SSL_CLIENT_CAFILE on Windows come with
// a file that names them for htc-zygote, and go with it.
func TestFilesCA(t *testing.T) {
	w := newWorld(t)
	ca := testCA(t)
	caConf := filepath.Join(w.l.P.ZygoteDir, "20-windows-90-ca.conf")
	files := [][2]string{{"20-windows-00-htc-fleet.conf", `AUTH_SSL_CLIENT_CAFILE = C:\ProgramData\htc-fleet\ca.pem` + "\n"}}
	ran := func(n int) func() bool { return func() bool { return w.states() >= n } }
	w.serveUntil("the files with certificates", ran(2), wsl.FilesReport(wsl.DistroConf(), files, ca))
	if read(t, w.l.P.CA) != string(ca) {
		t.Error("the certificates are not there")
	}
	if text := read(t, caConf); !strings.HasSuffix(text, "\nAUTH_SSL_CLIENT_CAFILE = "+wsl.ZygoteCA+"\n") {
		t.Errorf("%s: %q", caConf, text)
	}
	before := len(w.commands())
	w.serveUntil("the files without certificates", ran(4), wsl.FilesReport(wsl.DistroConf(), files, nil))
	for _, path := range []string{w.l.P.CA, caConf} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s stayed: %v", path, err)
		}
	}
	if !slices.Contains(w.commands()[before:], "systemctl reload-or-restart htc-zygote.service") {
		t.Errorf("htc-zygote did not read its settings again: %q", w.commands())
	}
	bad := wsl.FilesReport(wsl.DistroConf(), files, nil).Set("CA", "bm90IFBFTQ==") // "not PEM"
	if err := w.l.files(bad); err == nil || !strings.Contains(err.Error(), "no certificate") {
		t.Errorf("took certificates that are not: %v", err)
	}
}

// testCA is a certificate authority in PEM.
func testCA(t *testing.T) []byte {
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
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// Without htc-zygote, the files from Windows install it, and what fails is
// tried again.
func TestInstallsZygote(t *testing.T) {
	const cat, install, reload = "systemctl cat htc-zygote.service", "/usr/lib/htc-wsl/htc-zygote install", "systemctl reload-or-restart htc-zygote.service"
	w := newWorld(t)
	w.l.Retry = time.Millisecond
	installs, installed, reloads := 0, false, 0
	var problems []string
	w.l.Run = func(_ context.Context, args []string, line func(string)) (int, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.ran = append(w.ran, args)
		switch strings.Join(args, " ") {
		case cat:
			if !installed {
				return 1, nil
			}
		case install:
			if installs++; installs < 3 {
				line("Docker does not answer")
				return 1, nil
			}
			installed = true
		case reload:
			if reloads++; reloads == 1 {
				return 127, errors.New("no systemctl")
			}
		}
		return 0, nil
	}
	seen := func(want ...string) func() bool {
		return func() bool {
			problems = nil
			for _, r := range w.out.reports(t) {
				if r.Kind != wsl.KindState {
					continue
				}
				p, _ := r.Get("Problem")
				if len(problems) == 0 || problems[len(problems)-1] != p {
					problems = append(problems, p)
				}
			}
			return slices.Equal(problems, want)
		}
	}
	first := "installing htc-zygote: exit 1: Docker does not answer"
	files := func(text string) *wsl.Report {
		return wsl.FilesReport(wsl.DistroConf(), [][2]string{{"20-windows-00-htc-fleet.conf", text}}, nil)
	}
	w.serveUntil("the installation", seen("", first, ""), files("FLEETD_URL = https://fleet.example.org\n"))
	if got := w.commands(); !slices.Equal(got, []string{cat, install, cat, install, cat, install}) {
		t.Errorf("%q", got)
	}
	logged := 0
	for _, r := range w.out.reports(t) {
		if l, _ := r.Get("Line"); r.Kind == wsl.KindLog && strings.Contains(l, first) {
			logged++
		}
	}
	if logged != 1 {
		t.Errorf("the problem was logged %d times", logged)
	}

	w.ran = nil
	w.serveUntil("the new settings", seen("", first, "", "having htc-zygote read its settings: exit 127: no systemctl", ""),
		files("FLEETD_URL = https://other.example.org\n"))
	if got := w.commands(); !slices.Equal(got, []string{cat, reload, cat, reload}) {
		t.Errorf("%q", got)
	}
}

func TestLookPath(t *testing.T) {
	if p, err := lookPath("/bin/sh"); err != nil || p != "/bin/sh" {
		t.Errorf("%q %v", p, err)
	}
	if _, err := lookPath("/nonexistent/htc-zygote"); err == nil {
		t.Error("found a program that is not there")
	}
}

func TestCommands(t *testing.T) {
	w := newWorld(t)
	w.serve(wsl.NewReport(wsl.KindCommand).Set("Id", "7").Set("Command", "pause"),
		wsl.NewReport(wsl.KindCommand).Set("Id", "8").Set("Command", "rm -rf /"))
	if len(w.ran) != 1 || !slices.Equal(w.ran[0], []string{"htc-zygote", "pause"}) {
		t.Errorf("%q", w.ran)
	}
	var results []string
	for _, r := range w.out.reports(t) {
		if r.Kind == wsl.KindResult {
			results = append(results, strings.ReplaceAll(r.Text(), "\n", "; "))
		}
	}
	slices.Sort(results)
	want := []string{"Id = 7; Exit = 0; ", "Id = 7; Line = ran htc-zygote pause; ", "Id = 8; Exit = 127; Line = no such command: rm -rf /; "}
	if !slices.Equal(results, want) {
		t.Errorf("%q", results)
	}
}

// While htc-zygote installs, new files from Windows and the owner's reports
// are still taken.
func TestReadsWhileInstalling(t *testing.T) {
	w := newWorld(t)
	release := make(chan struct{})
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	var installs atomic.Int32
	w.l.Run = func(ctx context.Context, args []string, _ func(string)) (int, error) {
		switch strings.Join(args, " ") {
		case "systemctl cat htc-zygote.service":
			if installs.Load() == 0 {
				return 1, nil
			}
		case "/usr/lib/htc-wsl/htc-zygote install":
			installs.Add(1)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return 0, nil
	}
	files := func(text string) *wsl.Report {
		return wsl.FilesReport(wsl.DistroConf(), [][2]string{{"20-windows-00-htc-fleet.conf", text}}, nil)
	}
	pr, pw := io.Pipe()
	ended := make(chan error, 1)
	go func() { ended <- w.l.Serve(context.Background(), pr, time.Hour) }()
	t.Cleanup(func() { _ = pw.Close() })
	// Written aside: a link that stops reading would hold up the writer.
	go func() {
		for _, r := range []*wsl.Report{files("FLEETD_URL = https://a.example.org\n"), files("FLEETD_URL = https://b.example.org\n"),
			wsl.Owner{IdleSeconds: 7, Sessions: 1}.Report()} {
			if r.Encode(pw) != nil {
				return
			}
		}
	}()
	owner := filepath.Join(w.l.P.Run, "owner")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(owner); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the owner's report waited for the installation")
		}
	}
	if installs.Load() != 1 {
		t.Errorf("%d installations", installs.Load())
	}
	if got := read(t, filepath.Join(w.l.P.ZygoteDir, "20-windows-00-htc-fleet.conf")); got != "FLEETD_URL = https://b.example.org\n" {
		t.Errorf("%q", got)
	}
	free()
	_ = pw.Close()
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
}

// Windows may stop a command that runs.
func TestCancelCommand(t *testing.T) {
	w := newWorld(t)
	started := make(chan struct{})
	w.l.Run = func(ctx context.Context, _ []string, _ func(string)) (int, error) {
		close(started)
		<-ctx.Done()
		return -1, ctx.Err()
	}
	pr, pw := io.Pipe()
	ended := make(chan error, 1)
	go func() { ended <- w.l.Serve(context.Background(), pr, time.Hour) }()
	if err := wsl.NewReport(wsl.KindCommand).Set("Id", "9").Set("Command", "enroll").Encode(pw); err != nil {
		t.Fatal(err)
	}
	<-started
	for _, id := range []string{"8", "9"} { // one that does not run changes nothing
		if err := wsl.NewReport(wsl.KindCommand).Set("Id", id).Set("Cancel", "true").Encode(pw); err != nil {
			t.Fatal(err)
		}
	}
	exited := func() bool {
		for _, r := range w.out.reports(t) {
			if id, _ := r.Get("Id"); r.Kind == wsl.KindResult && id == "9" {
				if e, ok := r.Get("Exit"); ok {
					return e == "-1"
				}
			}
		}
		return false
	}
	for deadline := time.Now().Add(10 * time.Second); !exited(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the command did not stop")
		}
	}
	_ = pw.Close()
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
}

func TestStateAndLog(t *testing.T) {
	w := newWorld(t)
	for _, d := range []string{"docker-a.scope", "docker-b.scope"} {
		if err := os.MkdirAll(filepath.Join(w.l.P.Jobs, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w.serve(wsl.NewReport(wsl.KindLog).Set("Line", "htc-wsl: started"))
	r := w.out.reports(t)[0]
	if v, _ := r.Get("JobsRunning"); r.Kind != wsl.KindState || v != "2" {
		t.Error(r.Text())
	}
	if got := read(t, filepath.Join(w.l.P.Run, "log")); got != "htc-wsl: started\n" {
		t.Errorf("%q", got)
	}
}
