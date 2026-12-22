package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
)

const goodProgram = "#!/bin/sh\nexit 0 # "

func sum(data string) string {
	s := sha256.Sum256([]byte(data))
	return hex.EncodeToString(s[:])
}

// installed puts version 1 in place, as the installer does, and lets the agent
// update it.
func (w *world) installed() {
	w.t.Helper()
	dir := filepath.Join(filepath.Dir(w.cfg.stateDir), "lib")
	path := filepath.Join(dir, "htc-zygote")
	guard, err := os.ReadFile("../setup/guard")
	if err != nil {
		w.t.Fatal(err)
	}
	for file, data := range map[string]string{path: goodProgram + "v1", filepath.Join(dir, "guard"): string(guard)} {
		if err := makeDir(dir, 0o755); err != nil {
			w.t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0o755); err != nil { //nolint:gosec // a program
			w.t.Fatal(err)
		}
	}
	w.load(api.SelfUpdateOn)
}

// load is the moment the program on disk becomes the running one.
func (w *world) load(mode string) {
	w.t.Helper()
	path := filepath.Join(filepath.Dir(w.cfg.stateDir), "lib", "htc-zygote")
	s, err := SumOf(path)
	if err != nil {
		w.t.Fatal(err)
	}
	w.program = &Program{Path: path, Sum: s, Mode: func(context.Context) string { return mode }}
}

// startService starts the program as systemd does: the guard first.
func (w *world) startService() {
	w.t.Helper()
	guard := filepath.Join(filepath.Dir(w.program.Path), "guard")
	if out, err := exec.CommandContext(w.t.Context(), "/bin/sh", guard).CombinedOutput(); err != nil { //nolint:gosec // our own script
		w.t.Fatalf("%v: %s", err, out)
	}
	w.load(api.SelfUpdateOn)
}

// replaced waits for the program to end itself for a new version.
func (w *world) replaced(limit time.Duration) {
	w.t.Helper()
	w.until("a new version in place", limit, func() bool {
		select {
		case <-w.gone:
			return w.agent.Replaced()
		default:
			return false
		}
	})
	w.stop()
	w.stop = nil
}

func (w *world) update(version, data string, epoch int) *release.Envelope {
	w.t.Helper()
	e, err := release.SignUpdate(&release.Update{Format: release.Format, Version: version, Epoch: epoch,
		Builds: map[string]string{runtime.GOOS + "/" + runtime.GOARCH: sum(data)}}, w.signer)
	if err != nil {
		w.t.Fatal(err)
	}
	return e
}

const buildName = "htc-zygote-" + runtime.GOOS + "-" + runtime.GOARCH

func TestUpdate(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.installed()
		running(w)
		w.job()
		w.docker.mu.Lock()
		before := len(w.docker.log)
		w.docker.mu.Unlock()
		w.fleet.Offer(buildName, []byte(goodProgram+"v2"))
		w.fleet.Want(api.Desired{Release: w.signed(sample("1")), Update: w.update("v2", goodProgram+"v2", 5)})
		w.replaced(5 * time.Minute)
		w.startService()
		if w.program.Sum != sum(goodProgram+"v2") {
			t.Fatal("the new version is not in place")
		}
		// What is wrong with the installation is not about the update.
		const stale = "a unit file is from another version"
		w.program.Notice = stale
		w.prove = true
		w.start(0)
		w.prove = false
		if w.agent.OnTrial() {
			t.Fatal("still on trial")
		}
		w.until("a report", time.Minute, func() bool {
			st := w.fleet.Status()
			return st.SelfUpdate == api.SelfUpdateOn && st.UpdateError == "" && st.InstallProblem == stale && !st.PackageUpdates
		})
		time.Sleep(time.Hour)
		w.docker.mu.Lock()
		if len(w.docker.log) != before || w.docker.jobs() != 1 {
			t.Errorf("did %v", w.docker.log[before:])
		}
		w.docker.mu.Unlock()

		// An older update is refused now.
		w.fleet.Want(api.Desired{Release: w.signed(sample("1")), Update: w.update("v1", goodProgram+"v1", 4)})
		w.until("a refusal", time.Minute, func() bool { return strings.Contains(w.fleet.Status().UpdateError, "withdrawn") })
	})
}

// A new version gets two starts, and is then taken back and not tried again.
func TestUpdateThatFails(t *testing.T) {
	for name, c := range map[string]struct {
		ready   bool   // it got as far as reading its state
		problem string // what it then reported
		outage  bool   // the service is out of reach all the while
		blamed  string
	}{
		"exits at once":         {blamed: "it did not start"},
		"hangs":                 {ready: true, blamed: "it stopped or hung"},
		"cannot reach":          {ready: true, problem: "no way to the service", blamed: "no way to the service"},
		"cannot reach, outage":  {ready: true, problem: "no way to the service", outage: true},
		"exits at once, outage": {outage: true, blamed: "it did not start"},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.installed()
				running(w)
				w.fleet.Offer(buildName, []byte(goodProgram+"v2"))
				want := api.Desired{Release: w.signed(sample("1")), Update: w.update("v2", goodProgram+"v2", 1)}
				w.fleet.Want(want)
				w.replaced(5 * time.Minute)
				w.setOffline(c.outage)
				for range 2 {
					w.startService()
					if w.program.Sum != sum(goodProgram+"v2") {
						t.Fatal("taken back too early")
					}
					if c.ready {
						if err := writeJSON(w.program.file("progress"), progress{Ready: true, Error: c.problem}); err != nil {
							t.Fatal(err)
						}
					}
				}
				w.startService()
				if w.program.Sum != sum(goodProgram+"v1") {
					t.Fatal("the previous version is not back")
				}
				w.start(0)
				time.Sleep(10 * time.Minute)
				w.setOffline(false)
				if c.blamed == "" {
					w.replaced(time.Hour) // it gets another chance
					return
				}
				told := func() bool { return strings.Contains(w.fleet.Status().UpdateError, c.blamed) }
				w.until("the reason", 10*time.Minute, told)
				w.kill()
				w.startService()
				w.start(0)
				w.fleet.Want(want)
				time.Sleep(24 * time.Hour)
				w.until("the reason still", 0, told)
				w.fleet.Offer(buildName, []byte(goodProgram+"v3"))
				want.Update = w.update("v3", goodProgram+"v3", 1)
				w.fleet.Want(want)
				w.replaced(time.Hour)
			})
		})
	}
}

func TestUpdateRefusals(t *testing.T) {
	signed := func(w *world) *release.Envelope { return w.update("v2", goodProgram+"v2", 1) }
	for name, c := range map[string]struct {
		offer  string
		update func(*world) *release.Envelope
		mode   string
		reason string
	}{
		"unknown key": {goodProgram + "v2", func(w *world) *release.Envelope {
			key, err := release.GenerateKey()
			if err != nil {
				w.t.Fatal(err)
			}
			mine := w.signer
			defer func() { w.signer = mine }()
			w.signer = key
			return signed(w)
		}, api.SelfUpdateOn, "not signed by a trusted key"},
		"signed as a release": {goodProgram + "v2", func(w *world) *release.Envelope { return w.signed(sample("1")) },
			api.SelfUpdateOn, "not signed by a trusted key"},
		"wrong sum":  {goodProgram + "other", signed, api.SelfUpdateOn, "the download is not what was signed"},
		"no program": {"\x7fELF nonsense", func(w *world) *release.Envelope { return w.update("v2", "\x7fELF nonsense", 1) }, api.SelfUpdateOn, "does not run on this machine"},
		"fails":      {"#!/bin/sh\nexit 3", func(w *world) *release.Envelope { return w.update("v2", "#!/bin/sh\nexit 3", 1) }, api.SelfUpdateOn, "does not run on this machine"},
		"no build": {goodProgram + "v2", func(w *world) *release.Envelope {
			e, err := release.SignUpdate(&release.Update{Format: release.Format, Version: "v2", Builds: map[string]string{"plan9/mips": sum("")}}, w.signer)
			if err != nil {
				w.t.Fatal(err)
			}
			return e
		}, api.SelfUpdateOn, "has no build for"},
		"package": {goodProgram + "v2", signed, api.SelfUpdatePackage, ""},
		"off":     {goodProgram + "v2", signed, api.SelfUpdateOff, ""},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.installed()
				w.load(c.mode)
				running(w)
				w.fleet.Offer(buildName, []byte(c.offer))
				g := w.fleet.Want(api.Desired{Release: w.signed(sample("1")), Update: c.update(w)})
				time.Sleep(3 * time.Hour)
				w.until("a report", 0, func() bool {
					st := w.fleet.Status()
					return st.Generation == g && st.SelfUpdate == c.mode && strings.Contains(st.UpdateError, c.reason) && (st.UpdateError == "") == (c.reason == "")
				})
				if now, err := SumOf(w.program.Path); err != nil || now != sum(goodProgram+"v1") {
					t.Errorf("the program changed: %v", err)
				}
				files, err := os.ReadDir(filepath.Dir(w.program.Path))
				if err != nil || len(files) != 2 {
					t.Errorf("left files: %v, %v", files, err)
				}
			})
		})
	}
}

func TestUpdateWaitsForAnUpgrade(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.installed()
		running(w)
		w.job()
		w.want(sample("2"))
		w.until("draining", 5*time.Minute, func() bool { return w.docker.running("ep").drained })
		w.fleet.Offer(buildName, []byte(goodProgram+"v2"))
		w.fleet.Want(api.Desired{Release: w.signed(sample("2")), Update: w.update("v2", goodProgram+"v2", 1)})
		time.Sleep(30 * time.Minute)
		if w.agent.Replaced() {
			t.Fatal("updated during an upgrade")
		}
		w.finishJobs()
		w.replaced(10 * time.Minute)
		if s := w.agent.store.get(); s.Trial != nil || s.Good != s.Desired && planKey(s.Good) != planKey(s.Desired) {
			t.Error("the upgrade was not finished")
		}
	})
}

// The program stays current whatever keeps the components from running.
func TestUpdateWhileNothingRuns(t *testing.T) {
	for name, prepare := range map[string]func(*world, *api.Desired){
		"paused": func(w *world, _ *api.Desired) {
			if err := w.agent.setPaused(true, "uid:1000"); err != nil {
				w.t.Fatal(err)
			}
		},
		"suspended":   func(_ *world, d *api.Desired) { d.Suspended = true },
		"unassigned":  func(_ *world, d *api.Desired) { d.Release = nil },
		"refused":     func(_ *world, d *api.Desired) { d.Release = &release.Envelope{} },
		"crash loops": func(w *world, _ *api.Desired) { w.docker.dies[image("ep-1")] = time.Second },
		"no download": func(w *world, _ *api.Desired) { w.docker.noPull[image("ep-1")] = "gone" },
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(_ *testing.T, w *world) {
				w.installed()
				w.start(0)
				d := api.Desired{Release: w.signed(sample("1")), Update: w.update("v2", goodProgram+"v2", 1)}
				prepare(w, &d)
				w.fleet.Offer(buildName, []byte(goodProgram+"v2"))
				w.fleet.Want(d)
				w.replaced(time.Hour)
			})
		})
	}
}

// A power cut between the steps of an update leaves a program that runs.
func TestInterruptedUpdate(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.installed()
		dir := filepath.Dir(w.program.Path)
		if err := makeDir(filepath.Join(dir, "update"), 0o755); err != nil {
			t.Fatal(err)
		}
		// The record is there, the new file is not.
		if err := writeJSON(w.program.file("trial"), updateTrial{From: w.program.Sum, To: sum(goodProgram + "v2")}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".download-1"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		w.startService()
		w.fleet.Offer(buildName, []byte(goodProgram+"v2"))
		w.fleet.Want(api.Desired{Update: w.update("v2", goodProgram+"v2", 1)})
		w.start(0)
		if w.agent.OnTrial() {
			t.Error("the old version is on trial")
		}
		w.replaced(time.Hour)
	})
}

// An older version reads what a newer one wrote.
func TestStateFromTheFuture(t *testing.T) {
	dir := t.TempDir()
	data := `{"host_id": "h", "paused": true, "max_epoch": 3, "invented_later": {"x": [1]}}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s := st.get(); s.HostID != "h" || !s.Paused || s.MaxEpoch != 3 {
		t.Errorf("%+v", s)
	}
}

// A report that hangs does not hold the update of this program back.
func TestUpdateWhileAReportHangs(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		w.installed()
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.activity(StateReady)
		hang := make(chan struct{})
		defer close(hang)
		w.docker.mu.Lock()
		w.docker.reportHangs = hang
		w.docker.mu.Unlock()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		w.fleet.Offer(buildName, []byte(goodProgram+"v2"))
		w.fleet.Want(api.Desired{Release: w.signed(reporting()), Update: w.update("v2", goodProgram+"v2", 5)})
		w.replaced(5 * time.Minute)
	})
}
