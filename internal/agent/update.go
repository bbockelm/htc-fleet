package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
)

const (
	maxProgramSize = 256 << 20
	downloadLimit  = 15 * time.Minute
	// ProofLimit is how long a new version has to prove itself after it starts.
	// systemd kills it a little later.
	ProofLimit = 90 * time.Second
)

// Program is the running program and how it may be replaced.
//
// An update goes like this. The old version downloads the new one beside
// itself, checks it, keeps a link to its own file as "htc-zygote.previous",
// writes update/trial, renames the new file into place and exits. Before every
// start systemd runs a shell script, the guard, which counts starts while
// update/trial exists. The new version deletes that file once it has reached
// Docker and the service. If the guard still finds it at the third start, it
// puts the previous file back and leaves update/failed.
type Program struct {
	// Path is the file that is replaced. The directory holds nothing else that
	// matters.
	Path string
	// Sum is the SHA-256 of the running program, in hex.
	Sum string
	// Mode says whether it may be replaced now: api.SelfUpdateOn, -Package or
	// -Off. It is asked again before every replacement.
	Mode func(context.Context) string
	// Notice is what is wrong with the installation, for the service.
	Notice string
	// Installer, on a Mac or where htc-zygote is a Linux package, installs
	// packages of updates once the owner lets it. Mode is then
	// api.SelfUpdatePackage, api.SelfUpdatePackageLocal if this machine turns
	// it on, or api.SelfUpdateOff if this machine forbids it.
	Installer *Installer

	mode     string
	trial    *updateTrial // what update/trial says, if that is about this program
	failed   *updateTrial // what came before this program and did not work
	attempts backoff
	next     time.Time
	err      string
	about    string // digest of the update that the last three are about
}

// updateTrial is in update/trial and update/failed.
type updateTrial struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Version string `json:"version"`
	Epoch   int    `json:"epoch"`
}

// progress is in update/progress: how far a new version came.
type progress struct {
	// Ready says that it started and read its state.
	Ready bool   `json:"ready"`
	Error string `json:"error,omitempty"`
}

// SumOf returns the SHA-256 of a file in hex.
func SumOf(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // the running program
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), err
}

// onTrial reports whether an update is on trial, as the guard sees it: until
// it proves itself, the guard takes it back if it fails.
func (p *Program) onTrial() bool {
	if p == nil {
		return false
	}
	_, err := os.Stat(p.file("trial"))
	return err == nil
}

func (p *Program) file(name string) string {
	return filepath.Join(filepath.Dir(p.Path), "update", name)
}

// open finds out what happened before this start.
func (p *Program) open(ctx context.Context) error {
	if p.Mode == nil {
		p.Mode = func(context.Context) string { return api.SelfUpdateOff }
	}
	p.mode = p.Mode(ctx)
	if p.mode != api.SelfUpdateOn {
		return nil
	}
	left, err := filepath.Glob(filepath.Join(filepath.Dir(p.Path), ".download-*"))
	for _, f := range left {
		err = errors.Join(err, os.Remove(f))
	}
	if err != nil {
		return err
	}
	var trial, failed updateTrial
	if err := errors.Join(readJSON(p.file("trial"), &trial), readJSON(p.file("failed"), &failed)); err != nil {
		return err
	}
	switch {
	case trial.To == p.Sum:
		p.trial = &trial
		return nil
	case trial.To != "": // interrupted before the new file was in place
		if err := p.endTrial(); err != nil {
			return err
		}
	}
	if failed.To != "" && failed.To != p.Sum {
		p.failed = &failed
	}
	return nil
}

func (p *Program) endTrial() error {
	var errs []error
	for _, f := range []string{"trial", "starts", "progress", "failed"} {
		if err := os.Remove(p.file(f)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// modeError is the mode that now forbids an update.
type modeError string

func (e modeError) Error() string { return "updates are no longer allowed: " + string(e) }

// errBadProgram is a program that cannot work here.
type errBadProgram struct{ error }

// replace downloads a build and puts it in place of this program.
func (p *Program) replace(ctx context.Context, f *fleet, u *release.Update, sum string) error {
	if now, err := SumOf(p.Path); err != nil || now != p.Sum {
		return errors.Join(err, fmt.Errorf("%s is no longer the program that runs", p.Path))
	}
	dir := filepath.Dir(p.Path)
	file, err := os.CreateTemp(dir, ".download-") // mode 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	h := sha256.New()
	err = f.download(ctx, api.DownloadPath+"htc-zygote-"+runtime.GOOS+"-"+runtime.GOARCH, maxProgramSize, io.MultiWriter(file, h))
	if err != nil {
		return errors.Join(err, file.Close())
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return errors.Join(fmt.Errorf("the download is not what was signed: its SHA-256 is %s, not %s", got, sum), file.Close())
	}
	if err := errors.Join(file.Chmod(0o755), syncFile(file), file.Close()); err != nil {
		return err
	}
	if err := tryProgram(ctx, file.Name()); err != nil {
		return errBadProgram{fmt.Errorf("it does not run on this machine: %w", err)}
	}
	if mode := p.Mode(ctx); mode != api.SelfUpdateOn {
		return modeError(mode)
	}

	if err := makeDir(p.file(""), 0o755); err != nil {
		return err
	}
	if err := p.endTrial(); err != nil {
		return err
	}
	link := filepath.Join(dir, ".download-previous")
	if err := errors.Join(os.Link(p.Path, link), os.Rename(link, p.Path+".previous")); err != nil {
		return err
	}
	if err := writeJSON(p.file("trial"), updateTrial{From: p.Sum, To: sum, Version: u.Version, Epoch: u.Epoch}); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), p.Path); err != nil {
		return errors.Join(err, p.endTrial())
	}
	return syncDir(dir)
}

// tryProgram runs a program just to see that it can run.
func tryProgram(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		out, err := exec.CommandContext(ctx, path, "version").CombinedOutput() //nolint:gosec // its SHA-256 was signed
		// Another process that is just being started may still have it open.
		if errors.Is(err, syscall.ETXTBSY) && sleep(ctx, 50*time.Millisecond) {
			continue
		}
		if err != nil {
			return fmt.Errorf("%w%s", err, lastLine(string(out)))
		}
		return nil
	}
}

// download copies a file at path on the service, of at most limit bytes.
func (f *fleet) download(ctx context.Context, path string, limit int64, w io.Writer) error {
	name := path[strings.LastIndex(path, "/")+1:]
	ctx, cancel := context.WithTimeout(ctx, downloadLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.base+path, nil)
	if err != nil {
		return err
	}
	resp, err := f.http.Do(req)
	if err != nil {
		return fmt.Errorf("could not download %s: %w", name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("could not download %s: %s", name, resp.Status)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("could not download %s: %w", name, err)
	}
	if n > limit {
		return fmt.Errorf("%s is too large", name)
	}
	return nil
}

// keepCurrent replaces this program if the service passed on a signed update
// that names another one. It returns why that has not happened.
func (e *engine) keepCurrent(ctx context.Context, d *decision, s *State, v *view) string {
	p := e.program
	if p.Installer != nil {
		return e.keepPackage(ctx, d, s, v)
	}
	if p.mode != api.SelfUpdateOn || s.Desired == nil || s.Desired.Update == nil || s.Revoked || e.stopping {
		return ""
	}
	digest := s.Desired.Update.Digest()
	if p.about != digest && e.busy["update"] == nil {
		p.about, p.err, p.next, p.attempts = digest, "", time.Time{}, backoff{}
	}
	refuse := func(reason string) string {
		e.trail.updateRefused(digest, reason)
		return reason
	}
	u, err := release.OpenUpdate(s.Desired.Update, e.cfg.keys)
	if err != nil {
		return refuse(err.Error())
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	sum, ok := u.Builds[platform]
	switch {
	case !ok:
		return refuse(fmt.Sprintf("update %s has no build for %s", u.Version, platform))
	case sum == p.Sum:
		if u.Epoch > s.UpdateEpoch {
			e.save(func(s *State) { s.UpdateEpoch = max(s.UpdateEpoch, u.Epoch) })
		}
		return ""
	case u.Epoch < s.UpdateEpoch:
		return refuse(fmt.Sprintf("update %s was withdrawn: its epoch is %d, and this machine has had epoch %d", u.Version, u.Epoch, s.UpdateEpoch))
	case s.BadUpdate != nil && s.BadUpdate.Key == sum:
		return s.BadUpdate.Reason
	case p.failed != nil: // it is not yet clear what to think of the last one
		return "an update did not work; finding out why"
	case e.busy["update"] != nil || !e.quiet(d, v):
		return p.err
	}
	if wait := time.Until(p.next); wait > 0 {
		v.again(wait)
		return p.err
	}
	e.log.Info("updating this program", "version", u.Version)
	e.start(ctx, "update", "update", downloadLimit+time.Minute, func(ctx context.Context) error {
		return p.replace(ctx, e.fleet, u, sum)
	}, func(err error) {
		var bad errBadProgram
		var mode modeError
		switch {
		case errors.As(err, &mode):
			p.mode = string(mode)
		case err == nil:
			e.trail.record(auditUpdateInstalled, audit.AppEvent{Subject: digest, Details: map[string]any{"Version": u.Version, "Epoch": u.Epoch, "SHA256": sum}})
			e.replaced = true
		case errors.As(err, &bad):
			e.condemn(auditUpdateRefused, sum, u.Version, err.Error())
		default:
			p.err = refuse(fmt.Sprintf("update %s: %v", u.Version, err))
			p.attempts.max = time.Hour
			p.next = time.Now().Add(30*time.Second + p.attempts.next())
			e.log.Warn("could not update this program", "error", err)
		}
	})
	return p.err
}

// condemn remembers that a build does not work here, and returns why.
func (e *engine) condemn(event, sum, version, why string) string {
	reason := fmt.Sprintf("update %s did not work: %s", version, why)
	e.log.Error("not updated", "why", reason)
	e.trail.record(event, audit.AppEvent{Subject: sum, Error: reason})
	e.save(func(s *State) { s.BadUpdate = &Failed{Key: sum, Reason: reason} })
	return reason
}

// quiet reports whether no component is being changed. Components that fail
// again and again do not count, since an update may be what they need.
func (e *engine) quiet(d *decision, v *view) bool {
	if d.goal.trial && d.fallback != nil {
		return false
	}
	for about, w := range e.busy {
		if about != "token" && w.what != "examine" && w.what != "report" {
			return false
		}
	}
	for _, b := range v.boxes {
		if !e.keep(b) {
			return false
		}
	}
	for _, t := range e.troubles {
		if t.n >= maxFailures {
			return true
		}
	}
	// A download that failed may be tried again later.
	return !d.goal.trial && (d.goal.plan != nil || !d.active || e.prepare.n > 0)
}

// OnTrial reports whether this program is an update that has yet to prove itself.
func (a *Agent) OnTrial() bool { return a.engine.program.trial != nil }

// SetNotice replaces what is wrong with the installation. It is called before
// Run.
func (a *Agent) SetNotice(notice string) { a.engine.program.Notice = notice }

// Replaced reports whether Run returned because a new version is in place. The
// components go on, for the new version to adopt.
func (a *Agent) Replaced() bool { return a.engine.replaced }

// Prove ends the trial of this program once it has reached Docker and the
// service. It touches nothing else. If it fails, the caller exits. It must
// return before Run starts, which reads the trial.
func (a *Agent) Prove(ctx context.Context) error {
	p := a.engine.program
	a.log.Info("trying out this version", "version", p.trial.Version)
	ctx, cancel := context.WithTimeout(ctx, ProofLimit)
	defer cancel()
	if err := writeJSON(p.file("progress"), progress{Ready: true}); err != nil {
		return err
	}
	if err := a.prove(ctx); err != nil {
		return errors.Join(err, writeJSON(p.file("progress"), progress{Ready: true, Error: err.Error()}))
	}
	err := a.store.update(func(s *State) {
		s.UpdateEpoch, s.BadUpdate = max(s.UpdateEpoch, p.trial.Epoch), nil
	})
	if err := errors.Join(err, p.endTrial()); err != nil {
		return err
	}
	if err := changeRuns(a.cfg, func(r *runs) {
		if r.Running != nil {
			m := *r.Running
			m.Trial = false
			r.Running = &m
		}
	}); err != nil {
		a.log.Error("could not note that this version works", "error", err)
	}
	a.log.Info("this version works")
	a.trail.record(auditUpdateProven, audit.AppEvent{Subject: p.Sum, Details: map[string]any{"Version": p.trial.Version, "Epoch": p.trial.Epoch}})
	p.trial = nil
	return nil
}

// prove waits until both Docker and the service have answered.
func (a *Agent) prove(ctx context.Context) error {
	check := func(f func(context.Context) error) error {
		for {
			try, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := f(try)
			cancel()
			if err == nil || !sleep(ctx, 2*time.Second) {
				return err
			}
		}
	}
	err := check(func(ctx context.Context) error {
		_, err := a.engine.docker.Containers(ctx, labelComponent)
		return err
	})
	if err != nil {
		return err
	}
	return check(func(ctx context.Context) error {
		_, err := a.fleet.desired(ctx, "")
		if isRevoked(err) || errorCode(err) == api.ErrHostAwaiting {
			return nil // it reached the service, which answered
		}
		return err
	})
}

// judgeUpdate decides whether an update that was taken back is to blame. If it
// started but did not reach Docker or the service, and neither does this
// version, then it is not, and may be tried again.
func (a *Agent) judgeUpdate(ctx context.Context) {
	p := a.engine.program
	if p.failed == nil {
		return
	}
	var far progress
	if err := readJSON(p.file("progress"), &far); err != nil {
		a.log.Warn("cannot tell how far the update came", "error", err)
	}
	why := "it did not start"
	if far.Ready {
		why = "it stopped or hung"
		if far.Error != "" {
			why = far.Error
		}
		limited, cancel := context.WithTimeout(ctx, ProofLimit)
		err := a.prove(limited)
		cancel()
		if ctx.Err() != nil {
			return // decided at the next start
		}
		if err != nil && far.Error != "" {
			a.log.Info("the update is not to blame", "update", far.Error, "this version", err)
			why = ""
		}
	}
	a.engine.do(ctx, func() {
		if why != "" {
			a.engine.condemn(auditUpdateBack, p.failed.To, p.failed.Version, why)
		}
		p.failed = nil
		if err := p.endTrial(); err != nil {
			a.log.Error("could not clean up after the update", "error", err)
		}
	})
}
