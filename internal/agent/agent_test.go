package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
)

// running starts the agent and waits until version 1 is in effect.
func running(w *world) {
	w.t.Helper()
	g := w.want(sample("1"))
	w.start(0)
	w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
}

// A component that asks for the GPUs gets them on a host that has some, and
// starts without them on one that has none.
func TestGPUsWhereThereAreSome(t *testing.T) {
	for _, gpu := range []bool{false, true} {
		t.Run(fmt.Sprintf("gpu=%v", gpu), func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				w.docker.gpu = gpu
				w.cfg.Allow.GPUs = true
				r := sample("1")
				r.Components[1].GPUs = true
				g := w.want(r)
				w.start(0)
				w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
				w.docker.mu.Lock()
				defer w.docker.mu.Unlock()
				if got := len(w.docker.running("ep").cfg.HostConfig.DeviceRequests) > 0; got != gpu {
					t.Errorf("the ep has the GPUs: %v", got)
				}
				for _, c := range w.fleet.Status().Components {
					if c.Error != "" {
						t.Errorf("%s: %s", c.Name, c.Error)
					}
				}
			})
		})
	}
}

// A component that started without the GPUs is replaced, drained first, once
// the host has some, and says so meanwhile.
func TestGPUsThatComeLater(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.cfg.Allow.GPUs = true
		r := sample("1")
		r.Components[1].GPUs = true
		g := w.want(r)
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.job()
		w.docker.mu.Lock()
		w.docker.gpu = true // the driver has loaded
		w.docker.mu.Unlock()
		w.until("the problem while ep drains", time.Minute, func() bool {
			c := w.docker.running("ep")
			return c != nil && c.drained && len(c.cfg.HostConfig.DeviceRequests) == 0 &&
				w.component("ep").Error == "ep started without the GPUs"
		})
		w.finishJobs()
		w.until("ep with the GPUs", 10*time.Minute, func() bool {
			c := w.docker.running("ep")
			return c != nil && len(c.cfg.HostConfig.DeviceRequests) > 0 && w.component("ep").Error == ""
		})
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if !slices.Contains(w.docker.log, "stop ep drained=true") {
			t.Errorf("ep was not drained: %s", strings.Join(w.docker.log, ", "))
		}
	})
}

func TestHostHasGPU(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "dev"), 0o750); err != nil {
		t.Fatal(err)
	}
	// Without PrivateDevices, the driver's device; with it, nothing in /dev.
	if err := os.WriteFile(filepath.Join(root, "dev", "nvidiactl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if gpusUnder(root) {
		t.Error("a GPU without one in /proc")
	}
	gpus := filepath.Join(root, "proc", "driver", "nvidia", "gpus")
	if err := os.MkdirAll(gpus, 0o750); err != nil {
		t.Fatal(err)
	}
	if gpusUnder(root) {
		t.Error("a GPU where the driver lists none")
	}
	if err := os.Mkdir(filepath.Join(gpus, "0000:01:00.0"), 0o750); err != nil {
		t.Fatal(err)
	}
	if !gpusUnder(root) {
		t.Error("no GPU where the driver lists one")
	}
}

func TestRunsARelease(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		got := strings.Join(w.docker.log, ", ")
		want := "pull reg.test/vpn-1, pull reg.test/ep-1, start vpn reg.test/vpn-1, network jobs, start ep reg.test/ep-1"
		if got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
		h := w.docker.running("ep").cfg.HostConfig
		if !slices.Equal(h.CapDrop, []string{"ALL"}) || !slices.Contains(h.SecurityOpt, "no-new-privileges") ||
			h.RestartPolicy.Name != "no" || h.CgroupParent != "htc.slice" {
			t.Errorf("host config %+v", h)
		}
		st := w.fleet.Status()
		if st.ReleaseDigest == "" || st.RolledBack || len(st.Components) != 2 || st.Components[1].State != "running" {
			t.Errorf("status %+v", st)
		}
	})
}

// A component's name servers go to Docker; those of the others are Docker's.
func TestNameServers(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		r := sample("1")
		r.Components[1].Network, r.Components[1].DNS = "jobs", []string{"10.77.0.1"}
		g := w.want(r)
		w.start(0)
		w.until("the release", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if h := w.docker.running("ep").cfg.HostConfig; h.NetworkMode != "jobs" || !slices.Equal(h.DNS, []string{"10.77.0.1"}) {
			t.Errorf("ep: network %s, name servers %q", h.NetworkMode, h.DNS)
		}
		if h := w.docker.running("vpn").cfg.HostConfig; h.DNS != nil {
			t.Errorf("vpn: name servers %q", h.DNS)
		}
	})
}

func TestDependencyOutlastsWhatNeedsIt(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		with := func(vpn string) *release.Release {
			r := sample("1")
			r.Networks = nil
			r.Components[0].Image = image(vpn)
			return r
		}
		running(w)
		g := w.want(with("vpn-1"))
		w.until("no network", 5*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.job()
		w.want(with("vpn-2"))
		w.until("draining", 5*time.Minute, func() bool { c := w.docker.running("ep"); return c != nil && c.drained })
		time.Sleep(10 * time.Minute)
		w.docker.mu.Lock()
		if c := w.docker.running("vpn"); c == nil || c.Image != image("vpn-1") {
			t.Error("replaced while something that needs it was running")
		}
		w.docker.mu.Unlock()
		w.finishJobs()
		w.until("the new one", 5*time.Minute, func() bool {
			c := w.docker.running("vpn")
			return c != nil && c.Image == image("vpn-2") && w.runs("ep", "1")
		})
	})
}

func TestUpgradeDrainsFirst(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		w.docker.pullTime = 10 * time.Minute
		g := w.want(sample("2"))
		time.Sleep(9 * time.Minute)
		w.docker.mu.Lock()
		if w.docker.running("ep").drained {
			t.Error("drained while the image was still being downloaded")
		}
		w.docker.mu.Unlock()
		w.until("draining", 5*time.Minute, func() bool { c := w.docker.running("ep"); return c != nil && c.drained })
		time.Sleep(10 * time.Minute)
		w.docker.mu.Lock()
		if !w.runs("ep", "1") {
			t.Error("replaced while a job was running")
		}
		w.docker.mu.Unlock()
		w.finishJobs()
		w.until("version 2", 5*time.Minute, func() bool { return w.runs("ep", "2") && w.settled(g) })
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if n := strings.Count(strings.Join(w.docker.log, "\n"), "start vpn"); n != 1 {
			t.Errorf("vpn did not change, but started %d times", n)
		}
		if w.docker.images[image("ep-1")] {
			t.Error("the old image is still here")
		}
	})
}

func TestDrainLimit(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		w.want(sample("2"))
		began := time.Now()
		w.until("version 2", 2*time.Hour, func() bool { return w.runs("ep", "2") })
		if took := time.Since(began); took < time.Hour || took > time.Hour+time.Minute {
			t.Errorf("replaced after %s, not at the limit", took)
		}
	})
}

// A component is replaced together with what it comes after, and first.
func TestDependencyIsReplaced(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		r := sample("1")
		r.Components[0].Image = image("vpn-2")
		g := w.want(r)
		w.until("the new driver", 5*time.Minute, func() bool { return w.runs("vpn", "2") && w.settled(g) })
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		got := strings.Join(w.docker.log[5:], ", ")
		want := "pull reg.test/vpn-2, stop ep drained=true, remove network jobs, stop vpn drained=false, " +
			"start vpn reg.test/vpn-2, network jobs, start ep reg.test/ep-1"
		if got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	})
}

// A release that renames its network and its job label: the old network goes
// once nothing is on it, and jobs left with the old label are still removed.
func TestRenamedNetworkAndJobLabel(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		named := func(version, network, label string) *release.Release {
			r := sample(version)
			r.Networks[0].Name = network
			r.Components[1].Network = network
			r.Components[1].JobLabel = label
			return r
		}
		networks := func() []string {
			w.docker.mu.Lock()
			defer w.docker.mu.Unlock()
			return slices.Sorted(maps.Keys(w.docker.networks))
		}
		g := w.want(named("1", "old", "job"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.job()
		g = w.want(named("2", "new", "job2"))
		w.until("draining", 5*time.Minute, func() bool { c := w.docker.running("ep"); return c != nil && c.drained })
		if got := networks(); !slices.Contains(got, "old") {
			t.Errorf("removed while the old one drains on it: networks %v", got)
		}
		// The job outlives the drain limit, and is left behind with the old label.
		w.until("version 2", 2*time.Hour, func() bool { return w.runs("ep", "2") && w.settled(g) })
		w.until("the old job removed", time.Minute, func() bool { return w.docker.jobs() == 0 })
		if got := networks(); !slices.Equal(got, []string{"new"}) {
			t.Errorf("networks %v", got)
		}
		w.until("the old label forgotten", time.Minute, func() bool {
			return slices.Equal(w.agent.engine.store.get().JobLabels, []string{"job2"})
		})
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if mode := w.docker.running("ep").cfg.HostConfig.NetworkMode; mode != "new" {
			t.Errorf("ep is on %s", mode)
		}
	})
}

// A dependency that stops while the old component drains is not replaced by
// the new release's while the old component still runs after it.
func TestDependencyStopsDuringDrain(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		r := sample("2")
		r.Components[0].Image = image("vpn-2")
		g := w.want(r)
		w.until("draining", 5*time.Minute, func() bool { c := w.docker.running("ep"); return c != nil && c.drained })
		w.docker.mu.Lock()
		w.docker.exit(w.docker.running("vpn"))
		// Making the new driver's container takes a while, during which the old
		// network must not be removed: there is no driver to remove it.
		w.docker.createTime = time.Minute
		w.docker.mu.Unlock()
		under := false
		w.until("version 2", 2*time.Hour, func() bool {
			under = under || w.runs("vpn", "2") && w.runs("ep", "1")
			return w.runs("vpn", "2") && w.runs("ep", "2") && w.settled(g)
		})
		if under {
			t.Error("the new driver started under the old execution point")
		}
	})
}

// A dependency that the new release keeps as it is starts again at once, even
// while what runs after it drains.
func TestUnchangedDependencyRestartsDuringDrain(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		running(w)
		w.job()
		w.want(sample("2"))
		w.until("draining", 5*time.Minute, func() bool { c := w.docker.running("ep"); return c != nil && c.drained })
		w.docker.mu.Lock()
		w.docker.exit(w.docker.running("vpn"))
		w.docker.mu.Unlock()
		w.until("the driver again", 5*time.Minute, func() bool { return w.runs("vpn", "1") && w.runs("ep", "1") })
	})
}

func TestReloadKeepsTheContainer(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		file := filepath.Join(w.cfg.stateDir, "components/ep/config/ep.conf")
		dir, err := os.Stat(filepath.Dir(file))
		if err != nil {
			t.Fatal(err)
		}
		g := w.fleet.Want(api.Desired{Release: w.signed(sample("1")), Values: map[string]string{"cores": "4"}})
		w.until("the new setting", 5*time.Minute, func() bool { return w.settled(g) })
		if data, err := os.ReadFile(file); err != nil || string(data) != "CORES = 4\n" { //nolint:gosec // below t.TempDir
			t.Errorf("%q, %v", data, err)
		}
		if now, err := os.Stat(filepath.Dir(file)); err != nil || !os.SameFile(dir, now) {
			t.Error("the directory that the container sees was replaced")
		}
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if got := strings.Join(w.docker.execs, ", "); got != "ep: reload" {
			t.Errorf("ran %s", got)
		}
		if w.docker.jobs() != 1 {
			t.Error("the job is gone")
		}
	})
}

func TestRollback(t *testing.T) {
	for name, c := range map[string]struct {
		breakIt, healIt func(*fakeDocker, *release.Release)
	}{
		"exits at once":         {func(f *fakeDocker, _ *release.Release) { f.dies[image("ep-2")] = time.Second }, nil},
		"exits within a minute": {func(f *fakeDocker, _ *release.Release) { f.dies[image("ep-2")] = 50 * time.Second }, nil},
		"cannot reload": {
			func(f *fakeDocker, r *release.Release) {
				f.noReload = true
				*r = *sample("1")
				r.Components[1].Files[0].Template = "CORES = 9\n"
			},
			func(f *fakeDocker, _ *release.Release) { f.noReload = false },
		},
		"no network": {
			func(f *fakeDocker, r *release.Release) { f.noNetwork, r.Networks[0].Driver = "no such driver", "other" },
			func(f *fakeDocker, _ *release.Release) { f.noNetwork = "" },
		},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				running(w)
				r := sample("2")
				r.Epoch = 2
				c.breakIt(w.docker, r)
				w.want(r)
				if c.healIt != nil {
					w.until("a failure", time.Hour, func() bool { return w.agent.store.get().Failed != nil })
					w.docker.mu.Lock()
					c.healIt(w.docker, r)
					w.docker.mu.Unlock()
				}
				back := func() bool {
					st := w.fleet.Status()
					return w.runs("ep", "1") && st.RolledBack && st.Refused != "" && st.Components[1].State == "running"
				}
				w.until("the rollback", time.Hour, back)
				w.docker.mu.Lock()
				before := len(w.docker.log)
				w.docker.mu.Unlock()
				// It must not try again by itself, nor after a restart.
				time.Sleep(6 * time.Hour)
				w.kill()
				w.start(0)
				time.Sleep(6 * time.Hour)
				w.docker.mu.Lock()
				if n := len(w.docker.log); n != before {
					t.Errorf("flapped: %v", w.docker.log[before:])
				}
				w.docker.mu.Unlock()
				w.until("the rollback still", time.Minute, back)
				// The failed release never counted as run, so epoch 1 still may.
				g := w.want(sample("3"))
				w.until("version 3", time.Hour, func() bool { return w.runs("ep", "3") && w.settled(g) })
			})
		})
	}
}

func TestOneExitIsForgiven(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		running(w)
		g := w.want(sample("2"))
		w.until("version 2", 5*time.Minute, func() bool { return w.runs("ep", "2") })
		w.docker.mu.Lock()
		w.docker.exit(w.docker.running("ep"))
		w.docker.mu.Unlock()
		w.until("version 2 in effect", 5*time.Minute, func() bool { return w.runs("ep", "2") && w.settled(g) })
	})
}

func TestFailedDownloadDrainsNothing(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		running(w)
		w.docker.noPull[image("ep-2")] = "no space left"
		g := w.want(sample("2"))
		time.Sleep(3 * time.Hour)
		w.until("a reason", time.Minute, func() bool {
			return w.runs("ep", "1") && !w.docker.running("ep").drained && strings.Contains(w.fleet.Status().Refused, "no space left")
		})
		w.docker.mu.Lock()
		delete(w.docker.noPull, image("ep-2"))
		w.docker.mu.Unlock()
		w.until("version 2", time.Hour, func() bool { return w.runs("ep", "2") && w.settled(g) })
	})
}

// The agent crashes at every point of an upgrade, before and after each change
// it makes. The outcome is the same, and the invariants in fakeDocker hold.
func TestCrashDuringUpgrade(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		setup func(*world, *release.Release)
		ends  string
	}{
		{"good", func(*world, *release.Release) {}, "2"},
		{"bad", func(w *world, _ *release.Release) { w.docker.dies[image("ep-2")] = 5 * time.Second }, "1"},
	} {
		// upgrade makes the upgrade with a crash at a point, or without one if
		// that is zero or after the end. It returns how many points there were,
		// and whether it crashed.
		upgrade := func(t *testing.T, at int) (points int, crashed bool) {
			inWorldAlone(t, func(t *testing.T, w *world) {
				running(w)
				w.job()
				w.kill()
				r := sample("2")
				r.Components[0].Image = image("vpn-2")
				c.setup(w, r)
				g := w.want(r)
				w.start(at)
				done := func() bool {
					if c.ends == "1" {
						return w.runs("ep", "1") && w.runs("vpn", "1") && w.fleet.Status().RolledBack
					}
					return w.runs("ep", "2") && w.runs("vpn", "2") && w.settled(g)
				}
				go func() {
					time.Sleep(10 * time.Minute)
					w.finishJobs()
				}()
				w.until("an end or a crash", 4*time.Hour, func() bool {
					points = w.session.calls
					return w.session.isDead() || done()
				})
				if crashed = w.session.isDead(); crashed {
					<-w.gone
					w.stop()
					w.start(0)
					w.until("an end", 4*time.Hour, done)
				}
				w.docker.mu.Lock()
				defer w.docker.mu.Unlock()
				if len(w.docker.containers) != 2 || w.docker.jobs() != 0 {
					t.Errorf("crash at %d left %d containers", at, len(w.docker.containers))
				}
			})
			return points, crashed
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			points, _ := upgrade(t, 0)
			if t.Failed() {
				return
			}
			var crashes atomic.Int32
			t.Run("at", func(t *testing.T) {
				for at := 1; at <= points; at++ {
					t.Run(strconv.Itoa(at), func(t *testing.T) {
						t.Parallel()
						if _, crashed := upgrade(t, at); crashed {
							crashes.Add(1)
						}
					})
				}
			})
			// The run without a crash may have had fewer points than others.
			for at := points + 1; !t.Failed(); at++ {
				if _, crashed := upgrade(t, at); !crashed {
					break
				}
				crashes.Add(1)
			}
			t.Logf("%d crash points", crashes.Load())
			if crashes.Load() < 20 {
				t.Errorf("only %d crash points", crashes.Load())
			}
		})
	}
}

// A release that brings the machine down is given up on.
func TestReleaseThatKillsTheHost(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		running(w)
		w.want(sample("2"))
		for range maxFailures {
			w.until("version 2", 5*time.Minute, func() bool { return w.runs("ep", "2") })
			w.reboot()
			w.start(0)
			if w.agent.store.get().Failed != nil {
				break
			}
		}
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") && w.fleet.Status().RolledBack })
	})
}

func TestAdoptsAfterARestart(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		w.docker.mu.Lock()
		before := len(w.docker.log)
		w.docker.mu.Unlock()
		w.kill()
		w.setOffline(true)
		w.start(0)
		time.Sleep(time.Hour)
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if len(w.docker.log) != before || w.docker.jobs() != 1 {
			t.Errorf("did %v", w.docker.log[before:])
		}
	})
}

func TestOrphanedJobs(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.docker.mu.Lock()
		w.docker.add("owner", map[string]string{"owner": "yes"}, false)
		w.docker.mu.Unlock()
		gone := func() bool { return w.docker.jobs() == 0 }

		w.job()
		w.docker.mu.Lock()
		w.docker.exit(w.docker.running("ep"))
		w.docker.mu.Unlock()
		w.until("orphans removed after an exit", 2*time.Second, gone)
		w.until("version 1 again", time.Minute, func() bool { return w.runs("ep", "1") })

		// The component dies while nobody watches.
		w.job()
		w.kill()
		w.docker.mu.Lock()
		w.docker.exit(w.docker.running("ep"))
		w.docker.mu.Unlock()
		w.start(0)
		w.until("orphans removed after a crash", 2*time.Second, gone)
		w.until("version 1 again", time.Minute, func() bool { return w.runs("ep", "1") })

		w.job()
		w.end()
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if !gone() || len(w.docker.containers) != 1 {
			t.Errorf("%d containers after a stop", len(w.docker.containers))
		}
	})
}

func TestOrphanThatCannotBeRemoved(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		w.docker.mu.Lock()
		w.docker.noRemove = true
		w.docker.exit(w.docker.running("ep"))
		w.docker.mu.Unlock()
		time.Sleep(10 * time.Minute)
		w.docker.mu.Lock()
		if w.docker.running("ep") != nil {
			t.Error("the component started next to containers left by its jobs")
		}
		w.docker.noRemove = false
		w.docker.mu.Unlock()
		w.until("orphans removed", 10*time.Second, func() bool { return w.docker.jobs() == 0 })
		w.until("version 1 again", time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

// A component may carry the label of its jobs.
func TestRemoveLabelledKeepsComponents(t *testing.T) {
	d := newFakeDocker()
	d.add("job", map[string]string{"job": "yes"}, true)
	d.add("ep", map[string]string{"job": "yes", labelComponent: "ep"}, false)
	n, err := removeLabelled(t.Context(), &session{fakeDocker: d, dead: make(chan struct{})}, "job")
	if n != 1 || err != nil || len(d.containers) != 1 || len(d.problems) > 0 {
		t.Errorf("removed %d, %v, %v", n, err, d.problems)
	}
}

// Components get a copy of the machine's time zone: empty where it has none.
func TestLocaltime(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "host"), 0o755); err != nil {
		t.Fatal(err)
	}
	zone := filepath.Join(dir, "zone")
	r := &shared{run: dir, localtime: zone}
	copied := filepath.Join(dir, "host", "localtime")
	for _, c := range []struct {
		data []byte
		ok   bool
	}{
		{[]byte("TZif2 a zone"), true},
		{nil, true}, // no file
		{bytes.Repeat([]byte("x"), maxLocaltime+1), false},
		{[]byte("link"), false}, // to a zone that is not there
	} {
		if string(c.data) == "link" {
			if err := os.Remove(zone); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(dir, "missing"), zone); err != nil {
				t.Fatal(err)
			}
		} else if c.data != nil {
			if err := os.WriteFile(zone, c.data, 0o600); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Remove(zone); err != nil {
			t.Fatal(err)
		}
		err := r.setLocaltime()
		got, readErr := os.ReadFile(copied) //nolint:gosec // below t.TempDir
		switch {
		case c.ok && (err != nil || readErr != nil || !bytes.Equal(got, c.data)):
			t.Errorf("%d bytes: %v, %v, copied %d bytes", len(c.data), err, readErr, len(got))
		case !c.ok && (err == nil || !errors.Is(readErr, fs.ErrNotExist)):
			t.Errorf("%d bytes: %v, and the copy is %v", len(c.data), err, readErr)
		}
	}
}

func TestPause(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(filepath.Join(w.cfg.runDir, "host/owner")); err != nil || string(data) != "OwnerPaused = True\nNetworkMetered = False\n" {
			t.Errorf("%q, %v", data, err)
		}
		w.until("draining", 2*time.Second, func() bool { return w.docker.running("ep").drained })
		nothing := func() bool { return len(w.docker.containers) == 0 }
		w.until("nothing to run", 62*time.Second, nothing)
		w.until("a report", 5*time.Second, func() bool { return w.fleet.Status().OwnerPaused })
		w.reboot()
		w.start(0)
		time.Sleep(time.Hour)
		w.until("nothing to run still", 0, nothing)
		if err := w.agent.setPaused(false, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("version 1 again", 5*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

// Resuming while a network is being removed waits for the removal: what is
// started then is made with the network as it is made again.
func TestResumeWhileANetworkIsRemoved(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		hang := make(chan struct{})
		release := sync.OnceFunc(func() { close(hang) })
		defer release()
		w.docker.mu.Lock()
		w.docker.netRemoveHangs = hang
		w.docker.mu.Unlock()
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("the removal of the network", 2*time.Minute, func() bool { return w.docker.netRemoving != 0 })
		if err := w.agent.setPaused(false, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("ep waiting for the network", time.Minute, func() bool {
			c := w.component("ep")
			return c.State == "waiting" && strings.Contains(c.Error, "network jobs")
		})
		w.docker.mu.Lock()
		if c := w.docker.running("ep"); c != nil {
			t.Errorf("ep runs while its network is being removed: %s", strings.Join(w.docker.log, ", "))
		}
		w.docker.netRemoveHangs = nil
		w.docker.mu.Unlock()
		release()
		w.until("version 1 again", 5*time.Minute, func() bool { return w.runs("ep", "1") && w.docker.networks["jobs"].ID != "" })
	})
}

// Pausing works at once whatever else is going on.
func TestPauseDuringUpgrade(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		w.want(sample("2"))
		w.until("draining", 5*time.Minute, func() bool { return w.docker.running("ep").drained })
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("nothing to run", 62*time.Second, func() bool { return len(w.docker.containers) == 0 })
	})
}

// A component that was drained takes no more work, so resuming replaces it.
func TestResumeWhileDraining(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.job()
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("draining", 5*time.Second, func() bool { return w.docker.running("ep").drained })
		if err := w.agent.setPaused(false, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Minute)
		w.until("the job still there", 0, func() bool { return w.docker.jobs() == 1 })
		w.finishJobs()
		w.until("a fresh one", time.Minute, func() bool { c := w.docker.running("ep"); return c != nil && !c.drained })
	})
}

func TestSuspendAndUnassign(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		running(w)
		w.job()
		e := w.signed(sample("1"))
		g := w.fleet.Want(api.Desired{Release: e, Suspended: true})
		time.Sleep(30 * time.Minute)
		w.until("the job still there", 0, func() bool { return w.docker.jobs() == 1 && w.docker.running("ep").drained })
		w.finishJobs()
		w.until("a stop", time.Minute, func() bool { return len(w.docker.containers) == 0 && w.settled(g) })
		g = w.fleet.Want(api.Desired{Release: e})
		w.until("version 1 again", 5*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		g = w.fleet.Want(api.Desired{})
		w.until("a stop", 5*time.Minute, func() bool { return len(w.docker.containers) == 0 && w.settled(g) })
	})
}

func TestRevoked(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.fleet.PoolTokens(func() *api.PoolToken { return &api.PoolToken{Token: "secret", Expires: time.Now().Add(24 * time.Hour)} })
		r := sample("1")
		r.Components[1].TokenFile = "/tokens/pool"
		w.want(r)
		w.start(0)
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		w.job()
		w.fleet.Revoke(true)
		stopped := func() bool { return len(w.docker.containers) == 0 }
		w.until("a stop", 5*time.Second, stopped)
		if found := grep(t, filepath.Dir(w.cfg.stateDir), "secret"); found != "" {
			t.Errorf("the pool token is still in %s", found)
		}
		w.kill()
		w.setOffline(true)
		w.start(0)
		time.Sleep(time.Hour)
		w.until("nothing to run still", 0, stopped)
		w.setOffline(false)
		w.fleet.Revoke(false)
		w.until("version 1 again", 15*time.Minute, func() bool { return w.runs("ep", "1") })

		// Somebody removes the containers while nobody watches.
		w.kill()
		w.docker.mu.Lock()
		clear(w.docker.containers)
		clear(w.docker.networks)
		w.docker.mu.Unlock()
		w.fleet.Revoke(true)
		w.start(0)
		time.Sleep(time.Minute)
		if found := grep(t, filepath.Dir(w.cfg.stateDir), "secret"); found != "" {
			t.Errorf("the pool token is still in %s", found)
		}
	})
}

func TestRevokedWhileStarting(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		w.docker.createTime = 10 * time.Second
		w.want(sample("1"))
		w.start(0)
		w.until("a network", time.Minute, func() bool { return len(w.docker.networks) == 1 })
		time.Sleep(5 * time.Second) // the container of ep is being made
		w.fleet.Revoke(true)
		w.until("a stop", time.Minute, func() bool { return len(w.docker.containers) == 0 && len(w.docker.networks) == 0 })
	})
}

// A revocation while the network of jobs is being made stops vpn, which
// provides its driver, only after the network is made and removed again:
// Docker needs the driver for both.
func TestRevokedWhileMakingTheNetwork(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		hang := make(chan struct{})
		w.docker.netCreateHangs = hang
		w.want(sample("1"))
		w.start(0)
		w.until("a network being made", time.Minute, func() bool { return w.docker.netCreating == 1 })
		w.fleet.Revoke(true)
		time.Sleep(time.Minute)
		synctest.Wait()
		if !strings.Contains(w.log(), "the service has removed this machine") {
			t.Fatal("the revocation was not noticed")
		}
		w.docker.mu.Lock()
		if w.docker.running("vpn") == nil {
			t.Error("vpn was stopped while its network was being made")
		}
		w.docker.mu.Unlock()
		close(hang)
		w.until("a stop", time.Minute, func() bool { return len(w.docker.containers) == 0 && len(w.docker.networks) == 0 })
	})
}

// A pause while ep's container is being made removes its network only once
// the container is gone.
func TestPausedWhileStarting(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.docker.createTime = 10 * time.Second
		w.want(sample("1"))
		w.start(0)
		w.until("a network", time.Minute, func() bool { return len(w.docker.networks) == 1 })
		time.Sleep(5 * time.Second) // the container of ep is being made
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("a stop", time.Minute, func() bool { return len(w.docker.containers) == 0 && len(w.docker.networks) == 0 })
	})
}

// A resume while vpn is being stopped makes nothing that needs vpn, neither
// the network whose driver it provides nor ep, until vpn runs again.
func TestResumedWhileStopping(t *testing.T) {
	for _, network := range []bool{true, false} {
		t.Run(fmt.Sprintf("network=%t", network), func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				r := sample("1")
				if !network {
					r.Networks = nil
				}
				w.want(r)
				w.start(0)
				w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
				stop, create := make(chan struct{}), make(chan struct{})
				w.docker.mu.Lock()
				w.docker.stopHangs = map[string]chan struct{}{"vpn": stop}
				w.docker.netCreateHangs = create
				w.docker.mu.Unlock()
				if err := w.agent.setPaused(true, "uid:1000"); err != nil {
					t.Fatal(err)
				}
				w.until("vpn being stopped", time.Minute, func() bool { return w.docker.stopsHeld == 1 })
				w.docker.mu.Lock()
				before := len(w.docker.log)
				w.docker.mu.Unlock()
				if err := w.agent.setPaused(false, "uid:1000"); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				w.docker.mu.Lock()
				if w.docker.netCreating > 0 {
					t.Error("the network of jobs was made while vpn was being stopped")
				}
				for _, l := range w.docker.log[before:] {
					if strings.HasPrefix(l, "start ep") {
						t.Error("ep started while vpn was being stopped")
					}
				}
				w.docker.mu.Unlock()
				close(stop)
				close(create)
				w.until("version 1 again", 5*time.Minute, func() bool { return w.runs("ep", "1") })
			})
		})
	}
}

func grep(t *testing.T, dir, text string) (found string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // below t.TempDir
		if strings.Contains(string(data), text) {
			found = path
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestOfflineLimit(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.setOffline(true)
		began := time.Now()
		time.Sleep(10 * time.Hour)
		// A reboot without network changes nothing but the time it took.
		w.reboot()
		time.Sleep(2 * time.Hour)
		w.start(0)
		w.until("version 1 without the service", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		// Restarting often does not stretch the limit.
		for range 20 {
			time.Sleep(10 * time.Minute)
			w.kill()
			w.start(0)
		}
		w.until("a stop", 24*time.Hour, func() bool { return len(w.docker.containers) == 0 })
		if took := time.Since(began); took < 24*time.Hour-time.Minute || took > 24*time.Hour+30*time.Minute {
			t.Errorf("stopped after %s", took)
		}
		w.kill()
		w.start(0)
		time.Sleep(time.Hour)
		w.until("nothing to run still", 0, func() bool { return len(w.docker.containers) == 0 })
		w.setOffline(false)
		w.until("version 1 again", 15*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

func TestOfflineClock(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		// The wall clock was set back a year while the machine was off.
		path := filepath.Join(w.cfg.stateDir, "offline.json")
		if err := writeJSON(path, offlineFile{UsedSeconds: 3600, SavedAt: time.Now().AddDate(1, 0, 0)}); err != nil {
			t.Fatal(err)
		}
		o, err := openOffline(w.cfg.stateDir, func() time.Duration { return time.Since(w.boot) })
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		if away, err := o.time(); err != nil || away != 2*time.Hour {
			t.Errorf("%s, %v", away, err)
		}
	})
}

func TestEpochReplay(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		running(w)
		r := sample("2")
		r.Epoch = 2
		g := w.want(r)
		w.until("version 2", 5*time.Minute, func() bool { return w.runs("ep", "2") && w.settled(g) })
		w.want(sample("1"))
		refused := func() bool {
			return w.runs("ep", "2") && strings.Contains(w.fleet.Status().Refused, "withdrawn") && w.fleet.Status().Generation == g
		}
		w.until("a refusal", 5*time.Minute, refused)
		w.reboot()
		w.start(0)
		w.until("a refusal after a reboot", 5*time.Minute, refused)
	})
}

func TestRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*world, *release.Release)
		reason string
	}{
		"image":    {func(_ *world, r *release.Release) { r.Components[1].Image = "evil.test/ep@sha256:" + hash("x") }, "image evil.test/ep is not allowed"},
		"host pid": {func(_ *world, r *release.Release) { r.Components[1].HostPID = true }, "processes is not allowed"},
		"bind": {func(_ *world, r *release.Release) {
			r.Components[1].Mounts = []release.Mount{{Type: "bind", Source: "/etc", Target: "/e", ReadOnly: true}}
		}, "reading /etc is not allowed"},
		"signature": {func(w *world, _ *release.Release) { w.signer, _ = release.GenerateKey() }, "not signed by a trusted key"},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				running(w)
				g := w.fleet.Status().Generation
				r := sample("2")
				c.change(w, r)
				w.want(r)
				refused := func() bool {
					st := w.fleet.Status()
					return w.runs("ep", "1") && strings.Contains(st.Refused, c.reason) && st.Generation == g
				}
				w.until("a refusal", 5*time.Minute, refused)
				w.kill()
				w.start(0)
				time.Sleep(time.Hour)
				w.until("a refusal still", 0, refused)
				w.docker.mu.Lock()
				defer w.docker.mu.Unlock()
				if n := len(w.docker.log); n != 5 {
					t.Errorf("did %v", w.docker.log[5:])
				}
			})
		})
	}
}

// What is on disk is trusted no more than what comes from the service.
func TestStoredStateIsVerified(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.setOffline(true)
		w.kill()
		path := filepath.Join(w.cfg.stateDir, "state.json")
		var s State
		if err := readJSON(path, &s); err != nil {
			t.Fatal(err)
		}
		forged := *s.Good.Release
		forged.Payload = []byte(strings.Replace(string(forged.Payload), "ep-1@", "ep-9@", 1))
		s.Good.Release, s.Desired.Release = &forged, &forged
		if err := writeJSON(path, s); err != nil {
			t.Fatal(err)
		}
		w.start(0)
		w.until("a stop", 2*time.Hour, func() bool { return len(w.docker.containers) == 0 })
	})
}

func TestNotOurs(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		w.docker.add("htc-ep", nil, false)
		w.want(sample("1"))
		w.start(0)
		w.until("a problem", 5*time.Minute, func() bool {
			st := w.fleet.Status()
			return st != nil && len(st.Components) == 2 && strings.Contains(st.Components[1].Error, "not made by htc-zygote")
		})
	})
}

func TestPoolToken(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		n := 0
		w.fleet.PoolTokens(func() *api.PoolToken {
			n++
			return &api.PoolToken{Token: strings.Repeat("x", n), Expires: time.Now().Add(10 * time.Hour)}
		})
		r := sample("1")
		r.Components[1].TokenFile = "/tokens/pool"
		w.want(r)
		w.start(0)
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		file := filepath.Join(w.cfg.stateDir, "components/ep/token/pool")
		check := func(want string) {
			t.Helper()
			data, err := os.ReadFile(file) //nolint:gosec // below t.TempDir
			if err != nil || string(data) != want+"\n" {
				t.Errorf("%q, %v", data, err)
			}
			if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("%v, %v", info.Mode(), err)
			}
		}
		check("x")
		time.Sleep(4 * time.Hour)
		check("x")
		time.Sleep(time.Hour + time.Minute)
		check("xx")
		w.docker.mu.Lock()
		if got := strings.Join(w.docker.execs, ", "); got != "ep: reload" {
			t.Errorf("ran %s", got)
		}
		w.docker.mu.Unlock()
		// After a reboot without the service, the saved one serves.
		w.setOffline(true)
		w.reboot()
		w.start(0)
		w.until("version 1 again", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		check("xx")
	})
}

func TestNoPoolToken(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		r := sample("1")
		r.Components[1].TokenFile = "/tokens/pool"
		w.want(r)
		w.start(0)
		w.until("version 1 without a token", 5*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

// A pool token that is due while the service restarts comes soon after; the
// proxy's 404 does not mean that the service issues none.
func TestPoolTokenThroughARestart(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		n := 0
		w.fleet.PoolTokens(func() *api.PoolToken {
			n++
			return &api.PoolToken{Token: strings.Repeat("x", n), Expires: time.Now().Add(10 * time.Hour)}
		})
		r := sample("1")
		r.Components[1].TokenFile = "/tokens/pool"
		w.want(r)
		w.start(0)
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		file := filepath.Join(w.cfg.stateDir, "components/ep/token/pool")
		w.until("the first token", time.Minute, func() bool {
			data, _ := os.ReadFile(file) //nolint:gosec // below t.TempDir
			return string(data) == "x\n"
		})
		time.Sleep(5*time.Hour - 2*time.Minute)
		w.fleet.Proxy("404 page not found")
		time.Sleep(4 * time.Minute)
		w.fleet.Proxy("")
		w.until("the next token", 10*time.Minute, func() bool {
			data, _ := os.ReadFile(file) //nolint:gosec // below t.TempDir
			return string(data) == "xx\n"
		})
	})
}

func TestDockerRestarts(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		running(w)
		w.docker.mu.Lock()
		w.docker.down = true
		for _, c := range w.docker.containers {
			c.State = "exited"
		}
		w.docker.mu.Unlock()
		time.Sleep(10 * time.Minute)
		w.docker.mu.Lock()
		w.docker.down = false
		w.docker.mu.Unlock()
		w.until("version 1 again", time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

// The service is told where the settings come from, and what the machine
// allows.
func TestReportsSettings(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.cfg.file, w.cfg.origins = ConfigFile, map[string]string{knobImages: "/etc/htc-zygote/config.d/50-site.conf:3", knobURL: FromState}
		running(w)
		st := w.fleet.Status()
		if st.Settings == nil || st.Settings.File != ConfigFile || st.Settings.Origins[knobImages] != "/etc/htc-zygote/config.d/50-site.conf:3" ||
			st.Settings.Origins[knobURL] != api.FromInstall || !reflect.DeepEqual(st.Settings.Allow, w.cfg.Allow) {
			t.Errorf("settings = %+v", st.Settings)
		}
	})
}

// A policy too large for a report is left out, and the rest goes.
func TestFitStatus(t *testing.T) {
	small := &api.Settings{File: "/etc/x", Allow: &Policy{Images: []string{"reg.test/"}}}
	if got := fitStatus(api.Status{Settings: small}); got.Settings != small {
		t.Errorf("small: %+v", got.Settings)
	}
	big := &Policy{}
	for i := range 20000 {
		big.Images = append(big.Images, fmt.Sprintf("reg.test/image-%d", i))
	}
	settings := &api.Settings{File: "/etc/x", Allow: big, Origins: map[string]string{knobImages: "/etc/x:1"}}
	got := fitStatus(api.Status{Generation: "g", Settings: settings})
	b, err := json.Marshal(got)
	if err != nil || len(b) > api.MaxStatusBytes/2 || got.Generation != "g" || got.Settings.Allow != nil || !got.Settings.AllowLeftOut ||
		got.Settings.File != "/etc/x" || got.Settings.Origins[knobImages] != "/etc/x:1" {
		t.Errorf("big: %d bytes, %+v", len(b), got.Settings)
	}
	if settings.Allow == nil || settings.AllowLeftOut {
		t.Error("changed the agent's own settings")
	}
}
