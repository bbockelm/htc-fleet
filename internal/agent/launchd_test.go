package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/internal/docker"
)

// What launchctl print said on macOS 27, cut short.
const (
	printRunning = `gui/502/com.apple.Finder = {
	active count = 5
	path = /System/Library/LaunchAgents/com.apple.Finder.plist
	state = running

	environment = {
		XPC_SERVICE_NAME => com.apple.Finder
	}

	exit timeout = 5
	runs = 1
	pid = 5007
	last exit code = (never exited)

	dynamic endpoints = {
		"com.apple.finder.ServiceProvider" = {
			port = 0xd7903
		}
	}
}
`
	printExited = `gui/502/test.htczygote.probe = {
	state = spawn scheduled
	exit timeout = 5
	runs = 2
	last exit code = 3
}
`
	printKilled = `gui/502/test.htczygote.probe = {
	state = spawn scheduled
	runs = 1
	last terminating signal = Killed: 9
		pid = 4
}
`
)

func TestParsePrint(t *testing.T) {
	for out, want := range map[string]launchdJob{
		printRunning: {Loaded: true, PID: 5007, Runs: 1},
		printExited:  {Loaded: true, Runs: 2, Exited: true, Exit: 3},
		printKilled:  {Loaded: true, Runs: 1, Exited: true, Exit: 137},
	} {
		if got := parsePrint(out); got != want {
			t.Errorf("got %+v; want %+v", got, want)
		}
	}
	// launchctl names the exit codes of sysexits.h.
	for code, name := range map[int]string{64: "EX_USAGE", 69: "EX_UNAVAILABLE", 75: "EX_TEMPFAIL", 78: "EX_CONFIG"} {
		out := fmt.Sprintf("x = {\n\truns = 4\n\tlast exit code = %d: %s\n}\n", code, name)
		if got, want := parsePrint(out), (launchdJob{Loaded: true, Runs: 4, Exited: true, Exit: code}); got != want {
			t.Errorf("%d: %s: got %+v; want %+v", code, name, got, want)
		}
	}
	// What it cannot read it leaves out, and reads the rest.
	out := "x = {\n\tpid = many\n\truns = 3\n\tlast exit code = soon\n\tlast terminating signal = Odd\n}\n"
	if got, want := parsePrint(out), (launchdJob{Loaded: true, Runs: 3}); got != want {
		t.Errorf("got %+v; want %+v", got, want)
	}
}

func TestLaunchdPlist(t *testing.T) {
	cfg := &docker.ContainerConfig{User: "_htcondor", Cmd: []string{"/opt/x", "<a>", "b & c"}, Env: []string{"A=1", "B=x&<y>"}}
	p, err := readPlist(launchdPlist(LaunchdPrefix+"x", cfg, 25, "/l/x.log"))
	if err != nil {
		t.Fatal(err)
	}
	args, _ := p["ProgramArguments"].(*[]string)
	env, _ := p["EnvironmentVariables"].(map[string]any)
	if p["Label"] != LaunchdPrefix+"x" || args == nil || strings.Join(*args, "|") != "/opt/x|<a>|b & c" ||
		p["UserName"] != "_htcondor" || len(env) != 2 || env["A"] != "1" || env["B"] != "x&<y>" ||
		p["ExitTimeOut"] != 25 || p["KeepAlive"] != true || p["RunAtLoad"] != true ||
		p["StandardOutPath"] != "/l/x.log" || p["StandardErrorPath"] != "/l/x.log" {
		t.Errorf("%+v", p)
	}
	if out, err := exec.LookPath("plutil"); err == nil {
		file := filepath.Join(t.TempDir(), "x.plist")
		if err := os.WriteFile(file, launchdPlist("x", cfg, 25, "/l"), 0o600); err != nil {
			t.Fatal(err)
		}
		if msg, err := exec.CommandContext(t.Context(), out, "-lint", file).CombinedOutput(); err != nil { //nolint:gosec // the test's own file
			t.Errorf("plutil: %s", msg)
		}
	}
}

// stubLaunchd is a launchd with one job that does nothing but write its log.
type stubLaunchd struct {
	mu     sync.Mutex
	loaded bool
}

func (s *stubLaunchd) Bootstrap(context.Context, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loaded = true
	return nil
}

func (s *stubLaunchd) Bootout(context.Context, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loaded = false
	return nil
}

func (s *stubLaunchd) Kill(context.Context, string) error { return nil }

func (s *stubLaunchd) Job(context.Context, string) (launchdJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		return launchdJob{}, nil
	}
	return launchdJob{Loaded: true, PID: 1, Runs: 1}, nil
}

func (s *stubLaunchd) Run(context.Context, string, []string, []string) (int, string, error) {
	return 0, "", nil
}

func newStubJob(t *testing.T) (*processHost, *stubLaunchd, string, string) {
	t.Helper()
	dir := t.TempDir()
	l := &stubLaunchd{}
	p := newProcessHost(filepath.Join(dir, "jobs"), filepath.Join(dir, "logs"), l)
	meta, _ := json.Marshal(meta{})
	id, err := p.Create(t.Context(), "htc-x", &docker.ContainerConfig{Cmd: []string{"/x"},
		Labels: map[string]string{labelComponent: "x", labelMeta: string(meta)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	return p, l, id, p.logFile(LaunchdPrefix + "x")
}

func appendLog(t *testing.T, file, text string) {
	t.Helper()
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // the test's own
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// The log is read where the last reader stopped, with times that only rise,
// until the job is unloaded; a partial line waits for the rest until then.
func TestFollowProcessLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, l, id, file := newStubJob(t)
		appendLog(t, file, "one\ntwo\nthr")
		var mu sync.Mutex
		var got []docker.LogLine
		take := func(line docker.LogLine) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, line)
		}
		lines := func() string {
			mu.Lock()
			defer mu.Unlock()
			var texts []string
			for i, line := range got {
				if i > 0 && !line.Time.After(got[i-1].Time) {
					texts = append(texts, "(time went back)")
				}
				texts = append(texts, line.Text)
			}
			return strings.Join(texts, ",")
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() { done <- p.Follow(ctx, id, time.Time{}, take) }()
		time.Sleep(3 * time.Second)
		if s := lines(); s != "one,two" {
			t.Errorf("first: %s", s)
		}
		cancel()
		if err := <-done; err != nil && ctx.Err() == nil {
			t.Error(err)
		}
		// Another reader, as after a restart of the agent, goes on.
		appendLog(t, file, "ee\nfour\n")
		since := time.Now().Add(time.Hour) // the clock was set back since
		go func() { done <- p.Follow(t.Context(), id, since, take) }()
		time.Sleep(3 * time.Second)
		if s := lines(); s != "one,two,three,four" {
			t.Errorf("after a restart: %s", s)
		}
		mu.Lock()
		if last := got[len(got)-1].Time; last.Before(since) {
			t.Errorf("a line at %s, before %s", last, since)
		}
		mu.Unlock()
		// Emptied because it was too long.
		if err := os.Truncate(file, 0); err != nil {
			t.Fatal(err)
		}
		appendLog(t, file, "five\nsix")
		if err := l.Bootout(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
		if s := lines(); s != "one,two,three,four,five,six" {
			t.Errorf("at the end: %s", s)
		}
		var out strings.Builder
		if err := p.Logs(t.Context(), id, 2, false, &out); err != nil || out.String() != "five\nsix" {
			t.Errorf("Logs: %q, %v", out.String(), err)
		}
	})
}

// A log that has grown too long starts again from nothing.
func TestProcessLogLimit(t *testing.T) {
	p, _, _, file := newStubJob(t)
	appendLog(t, file, strings.Repeat("x", logLimit)+"\n")
	if _, err := p.Containers(t.Context(), labelComponent); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(file); err != nil || info.Size() != 0 {
		t.Errorf("%v %v", info.Size(), err)
	}
}

func TestIoregSerial(t *testing.T) {
	out := `+-o J414sAP  <class IOPlatformExpertDevice, id 0x100000255, registered, matched, active, busy 0 (39722 ms), retain 39>
    {
      "IOPolledInterface" = "AppleARMWatchdogTimerHibernateHandler is not serializable"
      "IOPlatformUUID" = "00000000-0000-0000-0000-000000000000"
      "IOPlatformSerialNumber" = "X1Y2Z3W4V5"
      "manufacturer" = <"Apple Inc.">
    }
`
	if got := ioregSerial(out); got != "X1Y2Z3W4V5" {
		t.Errorf("got %q", got)
	}
}

// The real launchd, in the domain of the person who runs the test: a job
// starts, writes its log, runs a command, and is stopped and killed.
func TestLaunchctl(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("launchd is on Macs only")
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	if err := exec.CommandContext(t.Context(), "/bin/launchctl", "print", domain).Run(); err != nil { //nolint:gosec // our own arguments
		t.Skipf("no %s domain: %v", domain, err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l := launchctl{domain: domain}
	p := newProcessHost(filepath.Join(dir, "jobs"), filepath.Join(dir, "logs"), l)
	name := "test-" + strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(randomID()))
	label := LaunchdPrefix + name
	meta, _ := json.Marshal(meta{StopTimeout: 30})
	id, err := p.Create(t.Context(), "htc-"+name, &docker.ContainerConfig{
		Cmd:    []string{"/bin/sh", "-c", `echo "started $GREETING"; trap '' TERM; while :; do sleep 1; done`},
		Env:    []string{"GREETING=a & b"},
		Labels: map[string]string{labelComponent: name, labelMeta: string(meta)},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Remove(context.Background(), id) })
	if err := p.Start(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	waitFor := func(what string, f func() bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !f(); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("no %s", what)
			}
		}
	}
	waitFor("process", func() bool {
		list, err := p.Containers(t.Context(), labelComponent+"="+name)
		return err == nil && len(list) == 1 && list[0].Running()
	})
	var out strings.Builder
	waitFor("output", func() bool {
		out.Reset()
		return p.Logs(t.Context(), id, 10, false, &out) == nil && out.String() == "started a & b\n"
	})
	if code, text, err := p.Exec(t.Context(), id, []string{"/bin/sh", "-c", `echo "$GREETING"; exit 3`}); code != 3 || text != "a & b\n" || err != nil {
		t.Errorf("exec: %d %q %v", code, text, err)
	}
	began := time.Now()
	if err := p.Stop(t.Context(), id, time.Second); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("stopping took %s; it should have been killed after a second", took)
	}
	if j, err := l.Job(t.Context(), label); err != nil || j.Loaded {
		t.Errorf("still loaded: %+v %v", j, err)
	}
	if err := p.Remove(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if list, err := p.Containers(t.Context(), labelComponent); err != nil || len(list) != 0 {
		t.Errorf("left %v %v", list, err)
	}
}

// The hooks run as root with launchd's PATH and the variables that a process
// may set, whatever the job was given.
func TestHookEnv(t *testing.T) {
	got := hookEnv([]string{"HTC_MAC_DEBUG=1", "PATH=/tmp", "DYLD_INSERT_LIBRARIES=/x.dylib", "BASH_ENV=/x", "CONDOR_CONFIG=/x"})
	if want := []string{hookPath, "HTC_MAC_DEBUG=1"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Only a process of launchd gives up directories, and only those that the
// policy lets a process own, whatever the job's labels say.
func TestReleaseDirsOnlyWhatAProcessMayOwn(t *testing.T) {
	root := trustedDir(t)
	mine, below, other := filepath.Join(root, "pool.d"), filepath.Join(root, "tokens.d", "pool"), filepath.Join(root, "etc")
	for _, dir := range []string{mine, below, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // as /etc is
			t.Fatal(err)
		}
	}
	allow := &Policy{ConfigDirs: []string{mine, filepath.Join(root, "tokens.d")}}
	b := &box{Container: docker.Container{ID: "gone"}, meta: meta{Dirs: []string{mine, below, other}}}
	exist := func(want ...bool) {
		t.Helper()
		for i, dir := range []string{mine, below, other} {
			if _, err := os.Stat(dir); (err == nil) != want[i] {
				t.Errorf("%s: %v", dir, err)
			}
		}
	}
	if ignored, err := releaseDirs(t.Context(), &session{fakeDocker: newFakeDocker(), dead: make(chan struct{})}, b, allow); err != nil || ignored != nil {
		t.Errorf("Docker: %v %v", ignored, err)
	}
	exist(true, true, true)
	p := newProcessHost(t.TempDir(), t.TempDir(), &stubLaunchd{})
	if ignored, err := releaseDirs(t.Context(), p, b, nil); err != nil || !slices.Equal(ignored, b.meta.Dirs) {
		t.Errorf("no policy: %v %v", ignored, err)
	}
	exist(true, true, true)
	if ignored, err := releaseDirs(t.Context(), p, b, allow); err != nil || !slices.Equal(ignored, []string{other}) {
		t.Errorf("launchd: %v %v", ignored, err)
	}
	exist(false, false, true)
}

// writeOwned gives the file to the account before anybody can open it.
func TestWriteOwned(t *testing.T) {
	dir := t.TempDir()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	dirGID := int(info.Sys().(*syscall.Stat_t).Gid) //nolint:forcetypeassert // on Unix
	groups, _ := os.Getgroups()
	i := slices.IndexFunc(groups, func(g int) bool { return g != dirGID })
	if i < 0 {
		t.Skip("the test's user is in no other group")
	}
	path := filepath.Join(dir, "token")
	if err := writeOwned(dir, path, []byte("x"), 0o600, os.Getuid(), groups[i]); err != nil {
		t.Fatal(err)
	}
	if info, err = os.Stat(path); err != nil || int(info.Sys().(*syscall.Stat_t).Gid) != groups[i] || info.Mode().Perm() != 0o600 { //nolint:forcetypeassert // on Unix
		t.Errorf("%v %v", info, err)
	}
}

// Directories overlap as a Mac sees them: through /var and in any case.
func TestOverlaps(t *testing.T) {
	for _, c := range []struct {
		a, b []string
		want bool
	}{
		{[]string{"/private/var/x/pool.d"}, []string{"/private/var/x/pool.d"}, true},
		{[]string{"/var/x/pool.d"}, []string{"/private/var/x/pool.d/sub"}, true},
		{[]string{"/private/var/x/Pool.d"}, []string{"/private/var/x/pool.d"}, true},
		{[]string{"/private/var/x"}, []string{"/private/var/x/pool.d"}, true},
		{[]string{"/private/var/x/pool.d"}, []string{"/private/var/x/pool.dx"}, false},
		{[]string{"/private/var/x/pool.d"}, []string{"/private/var/x/tokens.d"}, false},
	} {
		if got := overlaps(c.a, c.b); got != c.want {
			t.Errorf("overlaps(%v, %v) = %v", c.a, c.b, got)
		}
	}
}

// Run keeps the beginning of the output, and neither a command that runs on
// nor one that leaves a child holding its output keeps it waiting.
func TestLaunchctlRun(t *testing.T) {
	defer func(d time.Duration) { runWaitDelay = d }(runWaitDelay)
	runWaitDelay = 100 * time.Millisecond
	var l launchctl
	code, out, err := l.Run(t.Context(), "", []string{"sh", "-c", "head -c 10000 /dev/zero | tr '\\0' x; exit 3"}, nil)
	if err != nil || code != 3 || len(out) != docker.MaxExecOutput {
		t.Errorf("%d, %d bytes, %v", code, len(out), err)
	}
	start := time.Now()
	code, out, err = l.Run(t.Context(), "", []string{"sh", "-c", "sleep 60 & echo $!"}, nil)
	if code != 0 || time.Since(start) > 10*time.Second {
		t.Errorf("a child holding the output: %d, %q, %v after %v", code, out, err, time.Since(start))
	}
	// What it left running is gone.
	child, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		t.Fatalf("%q: %v", out, err)
	}
	for end := time.Now().Add(5 * time.Second); syscall.Kill(child, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Errorf("process %d still runs", child)
			break
		}
	}
	// With CutOutput, output past the most that is kept ends the command.
	start = time.Now()
	_, out, err = l.Run(docker.CutOutput(t.Context()), "", []string{"sh", "-c", "trap '' PIPE; yes"}, nil)
	if !errors.Is(err, docker.ErrLongOutput) || len(out) != docker.MaxExecOutput || time.Since(start) > 10*time.Second {
		t.Errorf("endless output: %d bytes, %v after %v", len(out), err, time.Since(start))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start = time.Now()
	if _, _, err := l.Run(ctx, "", []string{"sh", "-c", "sleep 60 & sleep 60"}, nil); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 10*time.Second {
		t.Errorf("one that runs on: %v after %v", err, time.Since(start))
	}
	// So is one that exits with a code of its own when ctx ends: this one
	// leaves the group that is killed, and then waits for a child in it.
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("no perl")
	}
	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	code, _, err = l.Run(ctx, "", []string{"perl", "-e", `
		my $in = fork; if (!$in) { sleep 60; exit }
		my $out = fork; if (!$out) { setpgrp(0, 0); sleep 60; exit }
		setpgrp($out, $out); setpgrp(0, $out);
		waitpid($in, 0); kill 9, $out; exit 7`}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("one with a code of its own: %d, %v", code, err)
	}
}
