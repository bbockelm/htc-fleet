package isolatechild

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

// stderrTail is how much of the end of the process's standard error is kept.
const stderrTail = 8 << 10

// Command launches a program: path, with args, the first of which is its
// name. It runs in /, with the environment of this process less what tells a
// service manager's child that it is the service, and with GOMAXPROCS of 2.
// On Linux it is killed if this process ends.
func Command(path string, args ...string) Launch {
	return func(context.Context) (*Child, error) {
		inR, inW, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			return nil, errors.Join(err, inR.Close(), inW.Close())
		}
		// Not CommandContext: the Supervisor ends it, after asking.
		cmd := &exec.Cmd{Path: path, Args: args, Dir: "/", Env: childEnv(os.Environ()), Stdin: inR, Stdout: outW,
			SysProcAttr: sysProcAttr()}
		tail := &tailBuffer{}
		cmd.Stderr = tail
		started := make(chan error)
		done := make(chan struct{})
		var waited error
		go func() {
			// The kernel kills the process when the thread that started it
			// ends, not the process: that thread is kept until it has.
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			err := cmd.Start()
			started <- err
			if cmd.Process == nil {
				return
			}
			waited = cmd.Wait()
			close(done)
		}()
		err = <-started
		// The process has its own copies.
		err = errors.Join(err, inR.Close(), outW.Close())
		if cmd.Process == nil {
			return nil, errors.Join(err, inW.Close(), outR.Close())
		}
		return &Child{
			In: inW, Out: outR, Done: done, Stderr: tail.String, Pid: cmd.Process.Pid,
			Kill: func() { _ = cmd.Process.Kill() },
			Err: func() error {
				<-done
				return waited
			},
		}, nil
	}
}

// childEnv is env less the variables of systemd's notification, socket
// activation and watchdog, with GOMAXPROCS set.
func childEnv(env []string) []string {
	var out []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch {
		case name == "NOTIFY_SOCKET", name == "GOMAXPROCS", strings.HasPrefix(name, "LISTEN_"), strings.HasPrefix(name, "WATCHDOG_"):
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GOMAXPROCS=2")
}

// tailBuffer keeps the last stderrTail bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if extra := len(t.buf) - stderrTail; extra > 0 {
		t.buf = append(t.buf[:0], t.buf[extra:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}
