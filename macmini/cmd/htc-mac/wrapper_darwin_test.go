package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// sipStatus is what csrutil says about System Integrity Protection.
func sipStatus(t *testing.T) string {
	out, _ := exec.CommandContext(t.Context(), "csrutil", "status").CombinedOutput()
	return strings.TrimSpace(string(out))
}

// A job's environment reaches the wrapper before the wrapper confines itself.
func TestJobCannotLoadCodeIntoTheWrapper(t *testing.T) {
	b := newBench(t, config{})
	trace := filepath.Join(b.dir, "trace")
	src, lib := filepath.Join(b.job, "evil.c"), filepath.Join(b.job, "evil.dylib")
	code := `#include <fcntl.h>
#include <stdlib.h>
__attribute__((constructor)) static void f(void) { open(getenv("TRACE"), O_CREAT | O_WRONLY, 0600); }`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	command(t, "clang", "-dynamiclib", "-o", lib, src)
	env := []string{"DYLD_INSERT_LIBRARIES=" + lib, "TRACE=" + trace}
	program := filepath.Join(b.dir, "bin", "htc-mac")

	if err := checkWrapper(program); err != nil {
		// On this Mac the hardened runtime does not keep DYLD_ variables out,
		// so the Mac must take no jobs.
		t.Logf("%s; %v", sipStatus(t), err)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		g := exec.CommandContext(ctx, program, "guard") //nolint:gosec // the test's own build
		g.Env = bare()
		if out, err := g.CombinedOutput(); err == nil || !strings.Contains(string(out), "DYLD_") {
			t.Errorf("the guard did not refuse to start: %v: %s", err, out)
		}
	} else {
		if out, err := b.run(env, b.probe); err == nil {
			t.Fatal("the probe without arguments should fail:", out)
		}
		if _, err := os.Stat(trace); err == nil {
			t.Error("the job's library ran outside the sandbox")
		}
	}
	// Without the hardened runtime it does, so the checks above mean something.
	command(t, "codesign", "-f", "-s", "-", program)
	if checkWrapper(program) == nil {
		t.Error("the guard's check passes a wrapper without the hardened runtime")
	}
	_, _ = b.run(env, b.probe)
	if _, err := os.Stat(trace); err != nil {
		t.Error("the library never ran, so this test proves nothing")
	}
}

func TestWrapperRefusesOtherDirectories(t *testing.T) {
	b := newBench(t, config{})
	if out, err := b.run(nil, "/usr/bin/true"); err != nil {
		t.Fatal("the job's own directory was refused:", out)
	}
	if err := os.Symlink("/private/tmp", filepath.Join(b.dir, "execute", "dir_2")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"", "/", b.dir, filepath.Join(b.dir, "execute"), filepath.Join(b.job, ".tmp"), filepath.Join(b.dir, "execute", "dir_2")} {
		out, err := b.run([]string{"_CONDOR_SCRATCH_DIR=" + dir}, "/bin/echo", "started")
		if err == nil || strings.Contains(out, "started") {
			t.Errorf("%q was accepted: %s", dir, out)
		}
	}
}

func TestMemoryLimitKillsTheJob(t *testing.T) {
	b := newBench(t, config{MemoryMB: 200})
	src, hog := filepath.Join(b.job, "hog.c"), filepath.Join(b.job, "hog")
	code := `#include <stdlib.h>
#include <string.h>
int main(int c, char **v) { for (int i = atoi(v[1]); i > 0; i -= 10) memset(malloc(10 << 20), 1, 10 << 20); return 0; }`
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	command(t, "clang", "-o", hog, src)
	if out, err := b.run(nil, hog, "100"); err != nil {
		t.Error("a job within its limit failed:", err, out)
	}
	_, err := b.run(nil, hog, "400")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Error("a job over its limit was not killed:", err)
	}
}

// The guard must find what a job leaves running, and end it when the owner is back.
func TestGuardEndsWhatTheJobLeaves(t *testing.T) {
	short, err := os.MkdirTemp("/private/tmp", "htc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	idle := filepath.Join(short, "idle")
	seconds := func(s string) {
		if err := os.WriteFile(idle, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	seconds("1000")
	b := newBench(t, config{GuardSocket: filepath.Join(short, "s"), OwnerFile: filepath.Join(short, "owner"), IdleSeconds: 100, LeaveSeconds: 1, SimulateIdle: idle})
	program := filepath.Join(b.dir, "bin", "htc-mac")
	if err := checkWrapper(program); err != nil {
		// TestJobCannotLoadCodeIntoTheWrapper checks that the guard refuses to start.
		t.Skipf("the guard refuses to start on this Mac (%s): %v", sipStatus(t), err)
	}
	g := exec.Command(program, "guard")
	g.Stderr, g.Env = os.Stderr, bare()
	if err := g.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Process.Signal(syscall.SIGTERM); _ = g.Wait() }()
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("timed out waiting for", what)
			}
		}
	}
	report := func(text string) func() bool {
		return func() bool {
			data, _ := os.ReadFile(filepath.Join(short, "owner"))
			return strings.Contains(string(data), text)
		}
	}
	wait("the first report", report("MacReady = true"))
	seconds("1000 login")
	wait("somebody who is logged in", report("OwnerBack = true"))
	if out, err := b.run(nil, "/bin/echo", "started"); err == nil || strings.Contains(out, "started") {
		t.Error("a job started while somebody was logged in")
	}
	seconds("1000")
	wait("the end of the session", report("MacReady = true"))

	// The job leaves a daemon. It is slow about it, because without an account
	// for jobs the guard goes by descent, and misses what forks twice between two looks.
	name := "htc-left-" + filepath.Base(short)
	left := filepath.Join(b.job, name)
	src := filepath.Join(b.job, "left.c")
	code := "#include <unistd.h>\nint main(void) { if (fork()) { sleep(2); return 0; } setsid(); for (int i = 0; i < 3; i++) close(i); if (fork()) { sleep(1); return 0; } sleep(60); }"
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	command(t, "clang", "-o", left, src)
	if out, err := b.run(nil, left); err != nil {
		t.Fatal(err, out)
	}
	running := func() bool { return exec.Command("pgrep", "-f", name).Run() == nil }
	if !running() {
		t.Fatal("the job left nothing, so this test proves nothing")
	}
	seconds("0")
	wait("the owner's return", report("OwnerBack = true"))
	wait("the end of the job", func() bool { return !running() })
	if out, err := b.run(nil, "/bin/echo", "started"); err == nil || strings.Contains(out, "started") {
		t.Error("a job started while the owner was there")
	}

	// A wrapper put in place after the guard started is checked before each job.
	if err := ask(filepath.Join(short, "s"), "clean "+b.job); err != nil {
		t.Fatal("clean:", err)
	}
	data, err := os.ReadFile(program) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	plain := program + ".new"
	if err := os.WriteFile(plain, data, 0o755); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	command(t, "codesign", "-f", "-s", "-", plain)
	if err := os.Rename(plain, program); err != nil {
		t.Fatal(err)
	}
	if err := ask(filepath.Join(short, "s"), "clean "+b.job); err == nil || !strings.Contains(err.Error(), "DYLD_") {
		t.Error("the guard prepared a job for a wrapper without the hardened runtime:", err)
	}
}

// With a proxy set, its port is all of the network that a job can reach.
func TestOnlyTheProxyCanBeReached(t *testing.T) {
	listen := func() (net.Listener, string) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		_, port, _ := net.SplitHostPort(l.Addr().String())
		return l, port
	}
	proxy, open := listen()
	_, shut := listen()
	own, free := listen()
	own.Close()
	mine, _ := strconv.Atoi(free)
	b := newBench(t, config{Proxy: proxy.Addr().(*net.TCPAddr).Port, Port: mine})
	reach := func(host, port string) bool {
		_, err := b.run(nil, "/usr/bin/nc", "-z", "-w", "2", host, port)
		return err == nil
	}
	if !reach("127.0.0.1", open) {
		t.Error("the proxy cannot be reached")
	}
	if reach("127.0.0.1", shut) {
		t.Error("another port of this machine can be reached")
	}
	if reach("1.1.1.1", "443") {
		t.Error("the internet can be reached without the proxy")
	}
	out, err := b.run(nil, "/bin/sh", "-c", `nc -l 127.0.0.1 $HTC_PORT & sleep 0.5; echo hello | nc -w 1 127.0.0.1 $HTC_PORT; echo $https_proxy; wait`)
	if err != nil || !strings.Contains(out, "hello") || !strings.Contains(out, "http://localhost:"+open) {
		t.Error("the job cannot talk to itself on its own port:", err, out)
	}
}

// settings runs the program as HTCondor does when it reads its configuration.
func (b *bench) settings() (string, error) {
	cmd := exec.Command(filepath.Join(b.dir, "bin", "htc-mac"), "settings")
	cmd.Env = bare()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestAllowedUsers(t *testing.T) {
	b := newBench(t, config{})
	for text, want := range map[string]string{
		`{"execute": "/x"}`:                                         "UserListed = False\nMEMORY = 0\n",
		`{"execute": "/x", "allowed_users": []}`:                    "UserListed = False\nMEMORY = 0\n",
		`{"execute": "/x", "memory_mb": 5, "allowed_users": ["*"]}`: "UserListed = True\nMEMORY = 5\n",
		`{"execute": "/x", "allowed_users": ["a@x.edu", "b@y"]}`:    "UserListed = stringListIMember(TARGET.User, \"a@x.edu, b@y\")\nMEMORY = 0\n",

		// HTCondor does not start when the command fails.
		`{"execute": "/x", "allowed_users": ["alice"]}`:                         "",
		`{"execute": "/x", "allowed_users": ["*", "a@x.edu"]}`:                  "",
		`{"execute": "/x", "allowed_users": ["a@x\") || (True == True"]}`:       "",
		`{"execute": "/x", "allowed_users": ["a@x\nSTART = True"]}`:             "",
		`{"execute": "/x", "allowed_users": ["$(FULL_HOSTNAME)@x"]}`:            "",
		`{"execute": "/x", "allowed_user": ["a@x.edu"]}`:                        "",
		`{"execute": "/x", "allowed_users": ["a@x.edu"], "while_logged_in": 1}`: "",
	} {
		if err := os.WriteFile(filepath.Join(b.dir, "etc", "htc-mac.json"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := b.settings()
		if want == "" && err == nil || want != "" && out != want {
			t.Errorf("%s: %v\n%s", text, err, out)
		}
	}
}
