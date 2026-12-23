// Package link is htc-wsl-link, which runs in the htc-fleet distribution as
// root with htc-wsl's reports on its standard input. It writes them where the
// release's components read them, writes wsl.conf and htc-zygote's files
// from Windows, runs the commands that Windows passes on, and tells Windows
// what runs in the distribution.
package link

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/htc-fleet/windows/wsl"
)

// Paths are where the link writes. Tests have their own.
type Paths struct {
	Run       string // /run/htc-wsl
	WSLConf   string // /etc/wsl.conf
	ZygoteDir string // /etc/htc-zygote/config.d
	CA        string // wsl.ZygoteCA
	Jobs      string // the cgroup that holds the jobs' containers
	Uptime    string // /proc/uptime
}

// DefaultPaths are the distribution's.
var DefaultPaths = Paths{
	Run:       "/run/htc-wsl",
	WSLConf:   "/etc/wsl.conf",
	ZygoteDir: "/etc/htc-zygote/config.d",
	CA:        wsl.ZygoteCA,
	Jobs:      "/sys/fs/cgroup/htc.slice/htc-jobs.slice",
	Uptime:    "/proc/uptime",
}

// Commands are what Windows may have the link run, and how.
var Commands = map[string][]string{
	"pause":  {"htc-zygote", "pause"},
	"resume": {"htc-zygote", "resume"},
	"status": {"htc-zygote", "status"},
	"key":    {"htc-zygote", "key"},
	"enroll": {"htc-zygote", "enroll"},
}

// reloadZygote makes htc-zygote read its settings again.
var reloadZygote = []string{"systemctl", "reload-or-restart", "htc-zygote.service"}

// zygoteInstalled succeeds once htc-zygote is installed.
var zygoteInstalled = []string{"systemctl", "cat", "htc-zygote.service"}

// installZygote installs htc-zygote from the copy in the distribution, as
// "htc-zygote install" does on Linux, with the settings from Windows. After
// that it updates itself.
var installZygote = []string{"/usr/lib/htc-wsl/htc-zygote", "install"}

// MaxLog is the most the log from Windows may grow before it is started
// again, the previous one kept as log.old.
const MaxLog = 1 << 20

// Link is one run of the link.
type Link struct {
	P Paths
	// Run runs a program and sends each line it prints to line. Tests
	// replace it.
	Run func(ctx context.Context, args []string, line func(string)) (int, error)

	// Retry is how long the link first waits to try again to install
	// htc-zygote or to have it read its settings.
	Retry time.Duration

	written chan bool // a files report was written; true if htc-zygote's changed

	mu      sync.Mutex
	out     io.Writer
	wslConf string                        // what the last files report said wsl.conf should be
	problem string                        // why htc-zygote does not run with the settings from Windows
	running map[string]context.CancelFunc // the commands that run, by Id
}

// maxRetry is the longest wait between two tries.
const maxRetry = time.Minute

// maxOutput is how much of what a failed program printed is passed on.
const maxOutput = 1000

// New makes a link that writes reports to out.
func New(p Paths, out io.Writer) *Link {
	return &Link{P: p, out: out, Run: runProgram, Retry: 2 * time.Second, written: make(chan bool, 1)}
}

// Serve reads reports from in until it ends, and sends the state every
// interval. When in ends or fails, the owner's and the host's reports are
// deleted, so that no job runs on what is no longer known.
func (l *Link) Serve(ctx context.Context, in io.Reader, interval time.Duration) error {
	if err := os.MkdirAll(l.P.Run, 0o755); err != nil { //nolint:gosec // the components read it
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	var commands sync.WaitGroup
	commands.Go(func() { l.zygote(ctx) })
	defer func() {
		// First what is stale, then the commands, which may wait for long.
		l.forget()
		cancel()
		commands.Wait()
	}()
	l.sendState()
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				l.sendState()
			}
		}
	}()
	d := wsl.NewDecoder(in)
	for {
		r, err := d.Decode()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := l.handle(ctx, r, &commands); err != nil {
			l.log("link: " + err.Error())
		}
	}
}

// forget deletes what goes stale without Windows.
func (l *Link) forget() {
	for _, name := range []string{"owner", "host"} {
		_ = os.Remove(filepath.Join(l.P.Run, name))
	}
}

func (l *Link) handle(ctx context.Context, r *wsl.Report, commands *sync.WaitGroup) error {
	switch r.Kind {
	case wsl.KindOwner, wsl.KindHost:
		return writeFile(filepath.Join(l.P.Run, r.Kind), r.Text()+"Time = "+l.uptime()+"\n")
	case wsl.KindMachine:
		return writeFile(filepath.Join(l.P.Run, r.Kind), r.Text())
	case wsl.KindFiles:
		return l.files(r)
	case wsl.KindLog:
		line, _ := r.Get("Line")
		return l.appendLog(line)
	case wsl.KindCommand:
		id, _ := r.Get("Id")
		if c, _ := r.Get("Cancel"); c == "true" {
			l.mu.Lock()
			stop := l.running[id]
			l.mu.Unlock()
			if stop != nil {
				stop()
			}
			return nil
		}
		name, _ := r.Get("Command")
		args, ok := Commands[name]
		if !ok {
			l.send(wsl.NewReport(wsl.KindResult).Set("Id", id).Set("Exit", "127").Set("Line", "no such command: "+name))
			return nil
		}
		ctx, stop := context.WithCancel(ctx)
		l.mu.Lock()
		if l.running == nil {
			l.running = map[string]context.CancelFunc{}
		}
		l.running[id] = stop
		l.mu.Unlock()
		commands.Add(1)
		go func() {
			defer commands.Done()
			defer func() {
				l.mu.Lock()
				delete(l.running, id)
				l.mu.Unlock()
				stop()
			}()
			code, err := l.Run(ctx, args, func(line string) {
				l.send(wsl.NewReport(wsl.KindResult).Set("Id", id).Set("Line", line))
			})
			if err != nil {
				l.send(wsl.NewReport(wsl.KindResult).Set("Id", id).Set("Line", err.Error()))
			}
			l.send(wsl.NewReport(wsl.KindResult).Set("Id", id).Set("Exit", strconv.Itoa(code)))
		}()
		return nil
	}
	return fmt.Errorf("a report of kind %q is not read here", r.Kind)
}

// files writes wsl.conf, the certificate authorities and htc-zygote's files
// from Windows, deletes the files of htc-wsl that Windows no longer has, and
// leaves the rest to zygote. The certificate authorities are written before
// the configuration that names them, and deleted after.
func (l *Link) files(r *wsl.Report) error {
	conf, zygote, ca, err := wsl.ParseFiles(r)
	if err != nil {
		return err
	}
	changed := false
	if len(ca) > 0 {
		if l.P.CA == "" {
			return errors.New("certificate authorities came from Windows, and there is no place for them")
		}
		if changed, err = update(l.P.CA, string(ca)); err != nil {
			return err
		}
	}
	if _, err := update(l.P.WSLConf, conf); err != nil {
		return err
	}
	l.mu.Lock()
	l.wslConf = conf
	l.mu.Unlock()
	var keep []string
	for _, f := range zygote {
		c, err := update(filepath.Join(l.P.ZygoteDir, f[0]), f[1])
		if err != nil {
			return err
		}
		changed = changed || c
		keep = append(keep, f[0])
	}
	entries, err := os.ReadDir(l.P.ZygoteDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), wsl.ZygotePrefix) && !slices.Contains(keep, e.Name()) {
			if err := os.Remove(filepath.Join(l.P.ZygoteDir, e.Name())); err != nil {
				return err
			}
			changed = true
		}
	}
	if len(ca) == 0 && l.P.CA != "" {
		switch err := os.Remove(l.P.CA); {
		case err == nil:
			changed = true
		case !errors.Is(err, os.ErrNotExist):
			return err
		}
	}
	// Never wait for zygote, which may be installing: fold this into what waits.
	for {
		select {
		case l.written <- changed:
			return nil
		case c := <-l.written:
			changed = changed || c
		}
	}
}

// zygote installs htc-zygote each time that files were written and it is not
// there, or has it read its settings again if they changed. What fails is
// tried again until it succeeds: Docker may still be starting, for one.
func (l *Link) zygote(ctx context.Context) {
	changed, wait := false, l.Retry
	var again <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case c := <-l.written:
			changed, wait = changed || c, l.Retry
		case <-again:
		}
		again = nil
		problem := ""
		if err := l.useFiles(ctx, changed); err == nil {
			changed = false
		} else {
			if ctx.Err() != nil {
				return
			}
			problem = err.Error()
			again = time.After(wait)
			wait = min(2*wait, maxRetry)
		}
		l.mu.Lock()
		news := problem != l.problem
		l.problem = problem
		l.mu.Unlock()
		if news && problem != "" {
			l.log("link: " + problem)
		}
		l.sendState()
	}
}

// useFiles is one try of zygote.
func (l *Link) useFiles(ctx context.Context, changed bool) error {
	if code, err := l.Run(ctx, zygoteInstalled, func(string) {}); err != nil || code != 0 {
		if err := l.must(ctx, "installing htc-zygote", installZygote); err != nil {
			return err
		}
		l.log("installed htc-zygote")
		return nil
	}
	if !changed {
		return nil
	}
	return l.must(ctx, "having htc-zygote read its settings", reloadZygote)
}

// must runs a program, and returns what it printed if it fails.
func (l *Link) must(ctx context.Context, what string, args []string) error {
	var out []string
	code, err := l.Run(ctx, args, func(s string) { out = append(out, s) })
	if err != nil {
		out = append(out, err.Error())
	} else if code == 0 {
		return nil
	}
	text := strings.ToValidUTF8(strings.Join(out, "; "), "")
	if len(text) > maxOutput {
		text = strings.ToValidUTF8(text[:maxOutput], "") + " ..."
	}
	return fmt.Errorf("%s: exit %d: %s", what, code, text)
}

// sendState tells Windows what runs here.
func (l *Link) sendState() {
	jobs := 0
	if entries, err := os.ReadDir(l.P.Jobs); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				jobs++
			}
		}
	}
	r := wsl.NewReport(wsl.KindState).Set("JobsRunning", strconv.Itoa(jobs)).Set("Uptime", l.uptime())
	l.mu.Lock()
	want, problem := l.wslConf, l.problem
	l.mu.Unlock()
	if problem != "" {
		r.Set("Problem", problem)
	}
	if want != "" {
		have, _ := os.ReadFile(l.P.WSLConf)
		// wsl.conf is read when the distribution starts. Windows starts it
		// again, once no job runs, when the file was changed since.
		r.Set("WslConfCurrent", strconv.FormatBool(string(have) == want && l.bootedWith(want)))
	}
	l.send(r)
}

// bootedWith says whether the distribution started with this wsl.conf: the
// link keeps, in /run, the wsl.conf it found when it first ran since boot.
func (l *Link) bootedWith(conf string) bool {
	path := filepath.Join(l.P.Run, "wsl.conf.boot")
	data, err := os.ReadFile(path) //nolint:gosec // the link's own file
	return err == nil && string(data) == conf
}

// RememberBoot keeps the wsl.conf that the distribution started with, once
// per boot.
func (l *Link) RememberBoot() error {
	path := filepath.Join(l.P.Run, "wsl.conf.boot")
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	data, err := os.ReadFile(l.P.WSLConf)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(l.P.Run, 0o755); err != nil { //nolint:gosec // the components read it
		return err
	}
	return writeFile(path, string(data))
}

func (l *Link) appendLog(line string) error {
	path := filepath.Join(l.P.Run, "log")
	if info, err := os.Stat(path); err == nil && info.Size() > MaxLog {
		if err := os.Rename(path, path+".old"); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644) //nolint:gosec // htc-zygote reads it
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(f, line)
	return errors.Join(err, f.Close())
}

// log tells Windows of a problem here.
func (l *Link) log(line string) {
	l.send(wsl.NewReport(wsl.KindLog).Set("Line", line))
}

func (l *Link) send(r *wsl.Report) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = r.Encode(l.out)
}

func (l *Link) uptime() string {
	data, _ := os.ReadFile(l.P.Uptime)
	if f := strings.Fields(string(data)); len(f) > 0 {
		return f[0]
	}
	return "0"
}

// update writes a file if its text differs, and says whether it did.
func update(path, text string) (bool, error) {
	if old, err := os.ReadFile(path); err == nil && string(old) == text { //nolint:gosec // one of the link's files
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // as /etc's directories are
		return false, err
	}
	return true, writeFile(path, text)
}

// writeFile replaces a file at once, readable by everybody and writable by
// root.
func writeFile(path, text string) error {
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil { //nolint:gosec // the components and htc-zygote read it
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil { //nolint:gosec // against the umask
		return err
	}
	return os.Rename(tmp, path)
}

// path is where the link finds programs.
const path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// lookPath finds a program in path, whatever the link's own PATH is.
func lookPath(name string) (string, error) {
	if filepath.IsAbs(name) {
		if info, err := os.Stat(name); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return name, nil
		}
		return "", fmt.Errorf("%s is not installed", name)
	}
	for _, dir := range filepath.SplitList(path) {
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s is not installed", name)
}

func runProgram(ctx context.Context, args []string, line func(string)) (int, error) {
	program, err := lookPath(args[0])
	if err != nil {
		return 127, err
	}
	cmd := exec.CommandContext(ctx, program, args[1:]...) //nolint:gosec // one of Commands
	cmd.Env = []string{"PATH=" + path, "LANG=C.UTF-8"}
	cmd.Dir = "/"
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		return 127, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s := bufio.NewScanner(pr)
		s.Buffer(make([]byte, 0, 4096), 64<<10)
		for s.Scan() {
			line(s.Text())
		}
		_, _ = io.Copy(io.Discard, pr)
	}()
	err = cmd.Wait()
	_ = pw.Close()
	<-done
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	if err != nil {
		return 127, err
	}
	return 0, nil
}
