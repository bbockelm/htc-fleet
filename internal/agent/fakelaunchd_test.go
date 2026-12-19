package agent

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/release"
)

// fakeLaunchd is launchd's system domain in memory, and the host's programs.
// Its state is guarded by the fake Docker's lock, and its changes and
// violations go into the fake Docker's log and problems, so that the test
// world reads them in one place.
type fakeLaunchd struct {
	d    *fakeDocker
	jobs map[string]*fakeJob // loaded, by label
	pids int
	// dies is how long a program runs before it exits with status 1.
	dies map[string]time.Duration
	// ignoresTerm lists programs that only SIGKILL ends.
	ignoresTerm map[string]bool
	termTime    time.Duration // how long a program takes to exit after SIGTERM
	busy        bool          // a job runs, so idle answers no
	noReload    bool
	noBootstrap string // why bootstrap fails
	hooks       []string
}

type fakeJob struct {
	label, plist string
	args, env    []string
	user, log    string
	exitTimeout  time.Duration
	pid, runs    int
	exit         int
	exited       bool
	stopping     bool
	drained      bool
	began        time.Time
	gen          int // of the process; a timer for an earlier one does nothing
}

func newFakeLaunchd(d *fakeDocker) *fakeLaunchd {
	return &fakeLaunchd{d: d, jobs: map[string]*fakeJob{}, dies: map[string]time.Duration{}, ignoresTerm: map[string]bool{}, termTime: time.Second}
}

func componentOf(label string) string { return strings.TrimPrefix(label, LaunchdPrefix) }

// running returns the job of a component whose process runs, or nil.
// f.d.mu is held.
func (f *fakeLaunchd) running(name string) *fakeJob {
	if j := f.jobs[LaunchdPrefix+name]; j != nil && j.pid > 0 {
		return j
	}
	return nil
}

// plist reads the property lists that processHost writes: a dict of strings,
// integers, booleans, arrays of strings and dicts of strings.
func readPlist(data []byte) (map[string]any, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	var stack []any
	var keys []string
	var key, text string
	var top map[string]any
	put := func(v any) {
		switch parent := stack[len(stack)-1].(type) {
		case map[string]any:
			parent[key] = v
		case *[]string:
			*parent = append(*parent, v.(string))
		}
	}
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return top, nil
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			text = ""
			switch t.Name.Local {
			case "dict":
				m := map[string]any{}
				if len(stack) > 0 {
					put(m)
					keys = append(keys, key)
				} else {
					top = m
				}
				stack = append(stack, m)
			case "array":
				a := &[]string{}
				put(a)
				keys = append(keys, key)
				stack = append(stack, a)
			case "true", "false":
				put(t.Name.Local == "true")
			}
		case xml.CharData:
			text += string(t)
		case xml.EndElement:
			switch t.Name.Local {
			case "key":
				key = text
			case "string":
				put(text)
			case "integer":
				n, err := strconv.Atoi(text)
				if err != nil {
					return nil, err
				}
				put(n)
			case "dict", "array":
				stack = stack[:len(stack)-1]
				if len(keys) > 0 && len(stack) > 0 {
					key, keys = keys[len(keys)-1], keys[:len(keys)-1]
				}
			}
		}
	}
}

func (f *fakeLaunchd) Bootstrap(_ context.Context, plist string) error {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	if f.noBootstrap != "" {
		return errors.New(f.noBootstrap)
	}
	data, err := os.ReadFile(plist) //nolint:gosec // the test's own
	if err != nil {
		return err
	}
	p, err := readPlist(data)
	if err != nil {
		f.d.bad("%s is not a property list: %v", plist, err)
		return err
	}
	label, _ := p["Label"].(string)
	if f.jobs[label] != nil {
		return errors.New("Bootstrap failed: 5: Input/output error") //nolint:staticcheck // as launchctl says it
	}
	j := &fakeJob{label: label, plist: plist}
	if args, ok := p["ProgramArguments"].(*[]string); ok {
		j.args = *args
	}
	env, _ := p["EnvironmentVariables"].(map[string]any)
	for name, value := range env {
		j.env = append(j.env, name+"="+value.(string))
	}
	slices.Sort(j.env)
	j.user, _ = p["UserName"].(string)
	j.log, _ = p["StandardOutPath"].(string)
	timeout, _ := p["ExitTimeOut"].(int)
	j.exitTimeout = time.Duration(timeout) * time.Second
	if p["KeepAlive"] != true || p["RunAtLoad"] != true || p["StandardErrorPath"] != j.log || j.log == "" || len(j.args) == 0 {
		f.d.bad("%s is not kept alive, or has no program or log: %v", label, p)
	}
	var rec processJob
	if err := readJSON(strings.TrimSuffix(plist, ".plist")+".json", &rec); err != nil || rec.Label != label {
		f.d.bad("%s has no record beside it: %v", label, err)
	}
	var m meta
	if err := jsonUnmarshal(rec.Labels[labelMeta], &m); err != nil {
		f.d.bad("meta: %v", err)
	}
	for _, a := range m.After {
		if f.running(a) == nil {
			f.d.bad("%s started without %s", componentOf(label), a)
		}
	}
	f.jobs[label] = j
	f.spawn(j)
	return nil
}

// spawn starts a process of a job. f.d.mu is held.
func (f *fakeLaunchd) spawn(j *fakeJob) {
	f.pids++
	j.pid, j.runs, j.began, j.drained = 100+f.pids, j.runs+1, time.Now(), false
	j.gen++
	gen := j.gen
	f.d.did("start %s %s", componentOf(j.label), strings.Join(j.args, " "))
	f.write(j, "started")
	if d, ok := f.dies[j.args[0]]; ok {
		time.AfterFunc(d, func() {
			f.d.mu.Lock()
			defer f.d.mu.Unlock()
			f.end(j, gen, 1)
		})
	}
}

// write appends a line to a job's log, as its process does.
func (f *fakeLaunchd) write(j *fakeJob, text string) {
	file, err := os.OpenFile(j.log, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // the test's own
	if err != nil {
		f.d.bad("%s cannot write its log: %v", j.label, err)
		return
	}
	_, err = fmt.Fprintln(file, text)
	if err = errors.Join(err, file.Close()); err != nil {
		f.d.bad("%s: %v", j.label, err)
	}
}

// end ends a process of a job with a status. Launchd starts another unless
// the job is being unloaded, after ten seconds from the start of the last.
// f.d.mu is held.
func (f *fakeLaunchd) end(j *fakeJob, gen, status int) {
	if j.gen != gen || j.pid == 0 {
		return
	}
	j.pid, j.exit, j.exited = 0, status, true
	j.gen++
	f.d.did("exit %s %d", componentOf(j.label), status)
	if j.stopping {
		delete(f.jobs, j.label)
		return
	}
	gen = j.gen
	time.AfterFunc(max(0, 10*time.Second-time.Since(j.began)), func() {
		f.d.mu.Lock()
		defer f.d.mu.Unlock()
		if f.jobs[j.label] == j && !j.stopping && j.gen == gen {
			f.spawn(j)
		}
	})
}

// crash makes the process of a component exit.
func (f *fakeLaunchd) crash(name string) {
	j := f.running(name)
	f.end(j, j.gen, 1)
}

// reboot forgets every job.
func (f *fakeLaunchd) reboot() {
	for _, j := range f.jobs {
		j.gen++
	}
	clear(f.jobs)
}

func (f *fakeLaunchd) Bootout(_ context.Context, label string) error {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	j := f.jobs[label]
	if j == nil || j.stopping {
		return errors.New("Boot-out failed: 3: No such process") //nolint:staticcheck // as launchctl says it
	}
	j.stopping = true
	if j.pid == 0 {
		j.gen++
		delete(f.jobs, label)
		return nil
	}
	f.d.did("stop %s drained=%t", componentOf(label), j.drained)
	gen, wait, status := j.gen, f.termTime, 0
	if f.ignoresTerm[j.args[0]] {
		wait, status = j.exitTimeout, 128+9
	}
	time.AfterFunc(wait, func() {
		f.d.mu.Lock()
		defer f.d.mu.Unlock()
		f.end(j, gen, status)
	})
	return nil
}

func (f *fakeLaunchd) Kill(_ context.Context, label string) error {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	j := f.jobs[label]
	if j == nil || j.pid == 0 {
		return errors.New("No process to signal.") //nolint:revive,staticcheck // as launchctl says it
	}
	f.d.did("kill %s", componentOf(label))
	f.end(j, j.gen, 128+9)
	return nil
}

func (f *fakeLaunchd) Job(_ context.Context, label string) (launchdJob, error) {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	j := f.jobs[label]
	if j == nil {
		return launchdJob{}, nil
	}
	return launchdJob{Loaded: true, PID: j.pid, Runs: j.runs, Exited: j.exited, Exit: j.exit}, nil
}

func (f *fakeLaunchd) Run(_ context.Context, label string, cmd, env []string) (code int, out string, err error) {
	f.d.mu.Lock()
	defer f.d.mu.Unlock()
	j := f.jobs[label]
	name := componentOf(label)
	f.hooks = append(f.hooks, name+": "+strings.Join(cmd, " "))
	if !slices.Contains(env, "PATH=/usr/bin:/bin:/usr/sbin:/sbin") ||
		len(slices.DeleteFunc(slices.Clone(env), func(e string) bool { return !strings.HasPrefix(e, "PATH=") })) != 1 {
		f.d.bad("%s ran without launchd's PATH alone: %v", cmd[0], env)
	}
	if info, err := os.Stat(cmd[0]); err != nil || info.Mode()&0o111 == 0 {
		return 0, "", fmt.Errorf("fork/exec %s: no such file or directory", cmd[0])
	}
	switch path.Base(cmd[0]) {
	case "drain":
		if j != nil {
			j.drained = true
		}
	case "idle":
		if j == nil || !j.drained {
			f.d.bad("%s was asked whether it is idle before it was drained", name)
		}
		if f.busy {
			code = 1
		}
	case "reload":
		if f.noReload {
			code, out = 1, "it did not work\n"
		}
	}
	return code, out, nil
}

var _ launchd = (*fakeLaunchd)(nil)
var _ launchd = launchctl{}
var _ dockerAPI = (*processHost)(nil)

// macWorld is a world whose host is a Mac: the components are processes of
// launchd, and their programs and directories are below root.
type macWorld struct {
	*world
	root string
}

// inMacWorld runs a test in a world whose host is a Mac.
func inMacWorld(t *testing.T, f func(*testing.T, *macWorld)) {
	t.Helper()
	t.Parallel()
	inMacWorldAlone(t, f)
}

// inMacWorldAlone is to inMacWorld as inWorldAlone to inWorld.
func inMacWorldAlone(t *testing.T, f func(*testing.T, *macWorld)) {
	t.Helper()
	root := trustedDir(t)
	inWorldAlone(t, func(t *testing.T, w *world) {
		m := &macWorld{world: w, root: root}
		w.mac = newFakeLaunchd(w.docker)
		w.cfg.platform = "darwin/arm64"
		w.cfg.Allow = &Policy{ConfigDirs: []string{m.path("var/pool.d"), m.path("var/tokens.d"), m.path("var/guard.d"), m.path("var/pool2.d")},
			Environment: []string{"GUARD"}, Users: []string{"_htcondor"}, CondorSettings: []string{"COLLECTOR_HOST"},
			CondorExpressions: []string{"AllowedJobs"}}
		for _, p := range []string{"bin/guard", "bin/condor", "bin/condor-2", "libexec/reload", "libexec/drain", "libexec/idle"} {
			w.cfg.Allow.Programs = append(w.cfg.Allow.Programs, m.path(p))
			if err := os.MkdirAll(filepath.Dir(m.path(p)), 0o755); err != nil { //nolint:gosec // as /usr/bin is
				t.Fatal(err)
			}
			if err := os.WriteFile(m.path(p), []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // a program
				t.Fatal(err)
			}
		}
		if err := errors.Join(os.MkdirAll(m.path("var"), 0o755), w.cfg.Allow.Validate()); err != nil { //nolint:gosec // as /var is
			t.Fatal(err)
		}
		f(t, m)
	})
}

func (m *macWorld) path(p string) string { return filepath.Join(m.root, p) }

// release is a release for the Mac: a guard, and HTCondor after it.
func (m *macWorld) release(version string) *release.Release {
	def := "cm.test"
	return &release.Release{
		Format: release.Format, Name: "lab-mac", Version: version, Epoch: 1, Platform: "darwin/arm64",
		Variables: map[string]release.Variable{"collector": {Type: "string", Default: &def}},
		Components: []release.Component{
			{Name: "guard", Kind: release.KindProcess, Program: m.path("bin/guard"), Command: []string{"guard", "-v"},
				Env: map[string]string{"GUARD": "a & b <c>"}},
			{
				Name: "condor", Kind: release.KindProcess, Program: m.path("bin/condor"), Command: []string{version},
				After: []string{"guard"}, ConfigDir: m.path("var/pool.d"), TokenFile: m.path("var/tokens.d/pool"),
				Files:  []release.File{{Path: "pool.conf", Template: "COLLECTOR_HOST = {{collector}}\n", Reload: true}},
				Reload: []string{m.path("libexec/reload")}, Drain: []string{m.path("libexec/drain")},
				Idle: []string{m.path("libexec/idle")}, DrainLimitSeconds: 3600, StopTimeoutSeconds: 30,
			},
		},
	}
}

// runs reports whether a component runs a version. w.docker.mu is held.
func (m *macWorld) runs(name, version string) bool {
	j := m.mac.running(name)
	return j != nil && (name == "guard" || slices.Contains(j.args, version))
}
