package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bbockelm/htc-fleet/internal/docker"
	"github.com/bbockelm/htc-fleet/release"
)

// LaunchdPrefix starts the label of each launchd job that runs a process
// component; the component's name follows.
const LaunchdPrefix = "edu.wisc.chtc.htc-fleet."

const (
	// launchdPoll is how often a stop looks whether the job has gone.
	launchdPoll = 200 * time.Millisecond
	// watchPoll is how often launchd is asked about the jobs, to notice that
	// one has ended.
	watchPoll = 2 * time.Second
	// logPoll is how often the log of a running job is read.
	logPoll = time.Second
	// logLimit is the most that the log of one job keeps. A longer one starts
	// again from nothing.
	logLimit = 10 << 20
)

// launchdJob is what launchd says about a job.
type launchdJob struct {
	Loaded bool
	PID    int // zero if no process runs
	Runs   int // processes that launchd has started for the job
	Exited bool
	Exit   int // of the last process: its status, or 128 and the signal
}

// launchd is what process components need of launchd and of the host.
type launchd interface {
	// Bootstrap loads the job in a property list file, and so starts it.
	Bootstrap(ctx context.Context, plist string) error
	// Bootout unloads a job. It returns before the process has ended.
	Bootout(ctx context.Context, label string) error
	// Kill sends SIGKILL to the process of a job.
	Kill(ctx context.Context, label string) error
	Job(ctx context.Context, label string) (launchdJob, error)
	// Run runs a command of a job on the host, and returns its exit status
	// and output.
	Run(ctx context.Context, label string, cmd, env []string) (int, string, error)
}

// launchctl is launchd itself, in a domain such as "system".
type launchctl struct{ domain string }

func (l launchctl) target(label string) string { return l.domain + "/" + label }

func (l launchctl) launchctl(ctx context.Context, args ...string) (string, int, error) {
	out, err := exec.CommandContext(ctx, "/bin/launchctl", args...).CombinedOutput() //nolint:gosec // our own arguments
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(out), exit.ExitCode(), fmt.Errorf("launchctl %s: %w%s", args[0], err, lastLine(string(out)))
	}
	return string(out), 0, err
}

func (l launchctl) Bootstrap(ctx context.Context, plist string) error {
	_, _, err := l.launchctl(ctx, "bootstrap", l.domain, plist)
	return err
}

func (l launchctl) Bootout(ctx context.Context, label string) error {
	_, _, err := l.launchctl(ctx, "bootout", l.target(label))
	return err
}

func (l launchctl) Kill(ctx context.Context, label string) error {
	_, _, err := l.launchctl(ctx, "kill", "SIGKILL", l.target(label))
	return err
}

// launchctlNoService is the exit status of launchctl print for a job that
// is not loaded.
const launchctlNoService = 113

func (l launchctl) Job(ctx context.Context, label string) (launchdJob, error) {
	out, code, err := l.launchctl(ctx, "print", l.target(label))
	if code == launchctlNoService {
		return launchdJob{}, nil
	}
	if err != nil {
		return launchdJob{}, err
	}
	return parsePrint(out), nil
}

// Run runs a command as Exec does in a container: it keeps the first
// docker.MaxExecOutput bytes of the output, and when ctx ends it kills the
// command and what it started, and stops waiting for what keeps the output
// open.
func (launchctl) Run(ctx context.Context, _ string, cmd, env []string) (int, string, error) {
	c := exec.CommandContext(ctx, cmd[0], cmd[1:]...) //nolint:gosec // a program that the policy allows
	c.Env, c.Dir = env, "/"
	kill := func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	out := &docker.Limited{Left: docker.MaxExecOutput, Cut: docker.CutsOutput(ctx)}
	w := &cutter{Limited: out, kill: kill}
	c.Stdout, c.Stderr = w, w
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var ended atomic.Bool // by ctx
	c.Cancel = func() error {
		ended.Store(true)
		return kill()
	}
	c.WaitDelay = runWaitDelay
	err := c.Run()
	if c.Process != nil {
		_ = kill() // what it left running in the background
	}
	if w.cut {
		return 0, out.String(), docker.ErrLongOutput
	}
	if err != nil && ended.Load() {
		// A shell may see its child killed, and exit with a code of its own,
		// before the signal reaches it.
		return 0, out.String(), ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() >= 0 {
		return exit.ExitCode(), out.String(), nil
	}
	return 0, out.String(), err
}

// cutter kills a command whose output passed what is kept, if that ends it.
type cutter struct {
	*docker.Limited
	kill func() error
	mu   sync.Mutex
	cut  bool
}

func (c *cutter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, err := c.Limited.Write(p)
	if err != nil && !c.cut {
		c.cut = true
		_ = c.kill()
	}
	return n, err
}

// runWaitDelay is how long Run waits for the output to close once the
// command ended or was killed.
var runWaitDelay = 5 * time.Second

// parsePrint reads what launchctl print says about a job: the lines one tab
// in, such as "pid = 123" or "last exit code = 78: EX_CONFIG". A value that it
// cannot read is left out, as if launchctl had not printed it.
func parsePrint(out string) launchdJob {
	j := launchdJob{Loaded: true}
	for line := range strings.Lines(out) {
		key, value, ok := strings.Cut(strings.TrimRight(line, "\n"), " = ")
		if !ok || !strings.HasPrefix(key, "\t") || strings.HasPrefix(key, "\t\t") {
			continue
		}
		switch strings.TrimPrefix(key, "\t") {
		case "pid":
			if n, ok := leadingInt(value); ok {
				j.PID = n
			}
		case "runs":
			if n, ok := leadingInt(value); ok {
				j.Runs = n
			}
		case "last exit code":
			if n, ok := leadingInt(value); ok {
				j.Exited, j.Exit = true, n
			}
		case "last terminating signal":
			_, number, _ := strings.Cut(value, ": ")
			if n, ok := leadingInt(number); ok {
				j.Exited, j.Exit = true, 128+n
			}
		}
	}
	return j
}

// leadingInt reads the number that starts s, before any ":" or space, as in
// "78: EX_CONFIG".
func leadingInt(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, ": "); i >= 0 {
		s = s[:i]
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

// processHost runs process components as launchd jobs, and shows them to the
// engine as Docker would show containers. It has no images, networks or
// volumes.
//
//	DIR/LABEL.json   what the job was made from
//	DIR/LABEL.plist  the job, for launchd
//	DIR/LABEL.pos    how far its log has been read
//	LOGS/LABEL.log   what it writes
type processHost struct {
	dir, logs string
	launchd   launchd

	mu   sync.Mutex
	runs map[string]int // by job: its runs when the engine last looked
}

// processJob is what a job was made from.
type processJob struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Label   string            `json:"label"`
	Program string            `json:"program"`
	Env     []string          `json:"env,omitempty"`
	Labels  map[string]string `json:"labels"`
	Started bool              `json:"started,omitempty"`
}

func newProcessHost(dir, logs string, l launchd) *processHost {
	return &processHost{dir: dir, logs: logs, launchd: l, runs: map[string]int{}}
}

func (p *processHost) file(label, ext string) string { return filepath.Join(p.dir, label+ext) }

func (p *processHost) logFile(label string) string { return filepath.Join(p.logs, label+".log") }

// jobs returns what every job was made from.
func (p *processHost) jobs() ([]*processJob, error) {
	entries, err := os.ReadDir(p.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*processJob
	for _, entry := range entries {
		if label, ok := strings.CutSuffix(entry.Name(), ".json"); ok && strings.HasPrefix(label, LaunchdPrefix) {
			var j processJob
			if err := readJSON(filepath.Join(p.dir, entry.Name()), &j); err != nil {
				return nil, err
			}
			out = append(out, &j)
		}
	}
	return out, nil
}

func (p *processHost) job(id string) (*processJob, error) {
	jobs, err := p.jobs()
	i := slices.IndexFunc(jobs, func(j *processJob) bool { return j.ID == id })
	if i < 0 {
		return nil, errors.Join(err, &docker.Error{Status: http.StatusNotFound, Message: "no such job"})
	}
	return jobs[i], nil
}

func (p *processHost) Info(context.Context) (docker.Info, error) {
	return docker.Info{ServerVersion: "launchd"}, nil
}

func (p *processHost) HasImage(context.Context, string) (bool, error) { return true, nil }

func (p *processHost) Pull(context.Context, string) error { return nil }

func (p *processHost) RemoveImage(context.Context, string) error { return nil }

var errNoDocker = errors.New("this machine runs processes, without Docker")

func (p *processHost) Networks(context.Context, string) ([]docker.Network, error) { return nil, nil }

func (p *processHost) CreateNetwork(context.Context, *docker.NetworkConfig) error { return errNoDocker }

func (p *processHost) RemoveNetwork(context.Context, string) error { return nil }

func (p *processHost) Volumes(context.Context, string) ([]docker.Volume, error) { return nil, nil }

func (p *processHost) CreateVolume(context.Context, string, map[string]string) (docker.Volume, error) {
	return docker.Volume{}, errNoDocker
}

func (p *processHost) RemoveVolume(context.Context, string) error { return nil }

// Containers describes the jobs that have a label, given as "key" or
// "key=value". A job is running while launchd reports a process. One that
// launchd has started again since the last look is reported as exited, once.
func (p *processHost) Containers(ctx context.Context, label string) ([]docker.Container, error) {
	jobs, err := p.jobs()
	if err != nil {
		return nil, err
	}
	key, value, exact := strings.Cut(label, "=")
	var out []docker.Container
	for _, j := range jobs {
		if got, ok := j.Labels[key]; !ok || exact && got != value {
			continue
		}
		c := docker.Container{ID: j.ID, Name: j.Name, Image: j.Program, Labels: j.Labels, State: "created"}
		if j.Started {
			state, err := p.launchd.Job(ctx, j.Label)
			if err != nil {
				return nil, err
			}
			c.State, c.ExitCode = "exited", state.Exit
			p.mu.Lock()
			restarted := p.runs[j.ID] > 0 && state.Runs > p.runs[j.ID]
			p.runs[j.ID] = state.Runs
			p.mu.Unlock()
			if state.PID > 0 && !restarted {
				c.State = "running"
			}
			p.trimLog(j.Label)
		}
		out = append(out, c)
	}
	return out, nil
}

// trimLog empties a log that has grown too long. Launchd appends to it.
func (p *processHost) trimLog(label string) {
	if info, err := os.Stat(p.logFile(label)); err == nil && info.Size() > logLimit {
		_ = os.Truncate(p.logFile(label), 0)
	}
}

// Create writes a job and its log for the process in cfg.Cmd. It does not
// start it.
func (p *processHost) Create(ctx context.Context, name string, cfg *docker.ContainerConfig) (string, error) {
	component := cfg.Labels[labelComponent]
	if component == "" || len(cfg.Cmd) == 0 {
		return "", errors.New("a job needs a component and a program")
	}
	label := LaunchdPrefix + component
	if _, err := os.Stat(p.file(label, ".json")); err == nil {
		return "", &docker.Error{Status: http.StatusConflict, Message: "a job named " + label + " exists"}
	}
	if j, err := p.launchd.Job(ctx, label); err != nil || j.Loaded {
		return "", errors.Join(err, fmt.Errorf("launchd has a job named %s, and htc-zygote did not make it", label))
	}
	var m meta
	if err := json.Unmarshal([]byte(cfg.Labels[labelMeta]), &m); err != nil {
		return "", err
	}
	if err := errors.Join(makeDir(p.dir, 0o700), makeDir(p.logs, 0o755)); err != nil {
		return "", err
	}
	j := &processJob{ID: randomID(), Name: name, Label: label, Program: cfg.Cmd[0], Env: hookEnv(cfg.Env), Labels: cfg.Labels}
	if err := makeLog(p.logFile(label), cfg.User); err != nil {
		return "", err
	}
	plist := launchdPlist(label, cfg, int(m.stopTimeout()/time.Second), p.logFile(label))
	if err := writeFile(p.dir, p.file(label, ".plist"), plist, 0o644); err != nil {
		return "", err
	}
	_ = os.Remove(p.file(label, ".pos"))
	return j.ID, writeJSON(p.file(label, ".json"), j)
}

// hookPath is the PATH of the reload, drain and idle commands.
const hookPath = "PATH=/usr/bin:/bin:/usr/sbin:/sbin"

// hookEnv is the environment of the reload, drain and idle commands: hookPath
// and what of the process's own a process may set.
func hookEnv(env []string) []string {
	out := []string{hookPath}
	for _, e := range env {
		if name, _, _ := strings.Cut(e, "="); !release.RefusedEnv(name) {
			out = append(out, e)
		}
	}
	return out
}

// makeLog makes an empty log that the account can write.
func makeLog(path, account string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // our own directory
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil || account == "" {
		return err
	}
	uid, gid, err := accountIDs(account)
	if err != nil {
		return err
	}
	return lchown(path, uid, gid)
}

// accountIDs are the user and group IDs of an account.
var accountIDs = func(account string) (uid, gid int, err error) {
	u, err := user.Lookup(account)
	if err != nil {
		return 0, 0, err
	}
	uid, err = strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, err
	}
	gid, err = strconv.Atoi(u.Gid)
	return uid, gid, err
}

// launchdPlist is the property list of a job. Launchd keeps it alive, and
// gives it exitTimeout seconds from SIGTERM to SIGKILL.
func launchdPlist(label string, cfg *docker.ContainerConfig, exitTimeout int, log string) []byte {
	var b bytes.Buffer
	esc := func(s string) string {
		var e bytes.Buffer
		_ = xml.EscapeText(&e, []byte(s))
		return e.String()
	}
	key := func(k string) { b.WriteString("\t<key>" + esc(k) + "</key>\n") }
	str := func(s string) { b.WriteString("\t<string>" + esc(s) + "</string>\n") }
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	key("Label")
	str(label)
	key("ProgramArguments")
	b.WriteString("\t<array>\n")
	for _, arg := range cfg.Cmd {
		b.WriteString("\t\t<string>" + esc(arg) + "</string>\n")
	}
	b.WriteString("\t</array>\n")
	if cfg.User != "" {
		key("UserName")
		str(cfg.User)
	}
	key("EnvironmentVariables")
	b.WriteString("\t<dict>\n")
	for _, e := range cfg.Env {
		name, value, _ := strings.Cut(e, "=")
		b.WriteString("\t\t<key>" + esc(name) + "</key>\n\t\t<string>" + esc(value) + "</string>\n")
	}
	b.WriteString("\t</dict>\n")
	key("RunAtLoad")
	b.WriteString("\t<true/>\n")
	key("KeepAlive")
	b.WriteString("\t<true/>\n")
	key("ThrottleInterval")
	b.WriteString("\t<integer>10</integer>\n")
	key("ExitTimeOut")
	b.WriteString("\t<integer>" + strconv.Itoa(exitTimeout) + "</integer>\n")
	for _, k := range []string{"StandardOutPath", "StandardErrorPath"} {
		key(k)
		str(log)
	}
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes()
}

// Start loads the job.
func (p *processHost) Start(ctx context.Context, id string) error {
	j, err := p.job(id)
	if err != nil {
		return err
	}
	j.Started = true
	if err := writeJSON(p.file(j.Label, ".json"), j); err != nil {
		return err
	}
	return p.launchd.Bootstrap(ctx, p.file(j.Label, ".plist"))
}

// Stop unloads the job, and waits until its process has gone. After timeout
// it is killed.
func (p *processHost) Stop(ctx context.Context, id string, timeout time.Duration) error {
	j, err := p.job(id)
	if err != nil {
		return err
	}
	return p.unload(ctx, j.Label, timeout)
}

func (p *processHost) unload(ctx context.Context, label string, timeout time.Duration) error {
	state, err := p.launchd.Job(ctx, label)
	if err != nil || !state.Loaded {
		return err
	}
	if err := p.launchd.Bootout(ctx, label); err != nil {
		return err
	}
	deadline, killed := time.Now().Add(timeout), false
	for {
		state, err := p.launchd.Job(ctx, label)
		switch {
		case err != nil:
			return err
		case !state.Loaded:
			return nil
		case !killed && state.PID > 0 && !time.Now().Before(deadline):
			killed = true
			if err := p.launchd.Kill(ctx, label); err != nil {
				return err
			}
		}
		if !sleep(ctx, launchdPoll) {
			return ctx.Err()
		}
	}
}

// Remove unloads the job if it is loaded, and deletes its files.
func (p *processHost) Remove(ctx context.Context, id string) error {
	j, err := p.job(id)
	if docker.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var m meta
	_ = json.Unmarshal([]byte(j.Labels[labelMeta]), &m)
	if err := p.unload(ctx, j.Label, m.stopTimeout()); err != nil {
		return err
	}
	for _, f := range []string{p.file(j.Label, ".plist"), p.file(j.Label, ".pos"), p.logFile(j.Label)} {
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	p.mu.Lock()
	delete(p.runs, j.ID)
	p.mu.Unlock()
	return os.Remove(p.file(j.Label, ".json"))
}

// killsExecs says that a command that Exec runs ends when its context does.
func (p *processHost) killsExecs() bool { return true }

// Exec runs a command on the host as root, with the environment of hookEnv.
func (p *processHost) Exec(ctx context.Context, id string, cmd []string) (int, string, error) {
	j, err := p.job(id)
	if err != nil {
		return 0, "", err
	}
	return p.launchd.Run(ctx, j.Label, cmd, j.Env)
}

// running reports whether a job is still loaded.
func (p *processHost) running(ctx context.Context, id string) (bool, error) {
	j, err := p.job(id)
	if docker.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	state, err := p.launchd.Job(ctx, j.Label)
	return state.Loaded, err
}

// Logs writes the last lines of a job's log, and with follow what it writes
// after them until it is unloaded.
func (p *processHost) Logs(ctx context.Context, id string, lines int, follow bool, w io.Writer) error {
	j, err := p.job(id)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(p.logFile(j.Label))
	if err != nil {
		return err
	}
	all := strings.SplitAfter(string(data), "\n")
	if all[len(all)-1] == "" {
		all = all[:len(all)-1]
	}
	if _, err := io.WriteString(w, strings.Join(all[max(0, len(all)-lines):], "")); err != nil || !follow {
		return err
	}
	return p.read(ctx, j, int64(len(data)), func(text string) error {
		_, err := io.WriteString(w, text+"\n")
		return err
	})
}

// logPosition is how far a job's log has been read, and the time given to the
// last line.
type logPosition struct {
	Offset int64     `json:"offset"`
	Time   time.Time `json:"time"`
}

// Follow calls f for each line of a job's log from where the last call
// stopped. A line has the time at which it was read, and never one before
// since. It returns once the job has been unloaded and its log read.
func (p *processHost) Follow(ctx context.Context, id string, since time.Time, f func(docker.LogLine)) error {
	j, err := p.job(id)
	if err != nil {
		return err
	}
	var pos logPosition
	if err := readJSON(p.file(j.Label, ".pos"), &pos); err != nil {
		return err
	}
	last := pos.Time
	if since.After(last) {
		last = since.Add(-1)
	}
	return p.read(ctx, j, pos.Offset, func(text string) error {
		at := time.Now()
		if !at.After(last) {
			at = last.Add(1)
		}
		last = at
		f(docker.LogLine{Time: at, Text: text})
		return nil
	}, func(offset int64) error {
		return writeJSON(p.file(j.Label, ".pos"), logPosition{Offset: offset, Time: last})
	})
}

// read calls line for each line of a job's log from offset on, and done, if
// given, after each batch with the offset after it. It returns once the job
// has been unloaded and its log read.
func (p *processHost) read(ctx context.Context, j *processJob, offset int64, line func(string) error, done ...func(int64) error) error {
	for {
		loaded, err := p.running(ctx, j.ID)
		if err != nil {
			return err
		}
		f, err := os.Open(p.logFile(j.Label))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info, err := f.Stat(); err == nil && info.Size() < offset {
			offset = 0 // emptied
		}
		n, err := readLines(f, offset, !loaded, line)
		offset += n
		err = errors.Join(err, f.Close())
		for _, d := range done {
			if n > 0 {
				err = errors.Join(err, d(offset))
			}
		}
		if err != nil || !loaded {
			return err
		}
		if !sleep(ctx, logPoll) {
			return ctx.Err()
		}
	}
}

// readLines calls line for each whole line from offset on, and for the rest
// too if all is set. It returns how much it read.
func readLines(f *os.File, offset int64, all bool, line func(string) error) (int64, error) {
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return 0, err
	}
	r := bufio.NewReaderSize(f, 64<<10)
	var n int64
	for {
		text, err := r.ReadString('\n')
		if errors.Is(err, io.EOF) && (!all || text == "") {
			return n, nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return n, err
		}
		n += int64(len(text))
		if err := line(strings.TrimSuffix(text, "\n")); err != nil {
			return n, err
		}
	}
}

// Watch calls f at first, and then whenever a job's process has ended or
// another has begun.
func (p *processHost) Watch(ctx context.Context, _ string, f func(docker.Event)) error {
	f(docker.Event{})
	last := map[string]launchdJob{}
	for sleep(ctx, watchPoll) {
		jobs, err := p.jobs()
		if err != nil {
			return err
		}
		now := map[string]launchdJob{}
		for _, j := range jobs {
			if now[j.ID], err = p.launchd.Job(ctx, j.Label); err != nil {
				return err
			}
			if was := last[j.ID]; was.PID != now[j.ID].PID || was.Runs != now[j.ID].Runs || was.Loaded != now[j.ID].Loaded {
				f(docker.Event{Action: "die", ID: j.ID})
			}
		}
		last = now
	}
	return ctx.Err()
}
