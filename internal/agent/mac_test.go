package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
)

// macRunning starts the agent on a Mac and waits until version 1 is in
// effect.
func macRunning(m *macWorld) {
	m.t.Helper()
	g := m.want(m.release("1"))
	m.start(0)
	m.until("version 1", 10*time.Minute, func() bool { return m.runs("condor", "1") && m.settled(g) })
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // below the test's directory
	if err != nil {
		t.Error(err)
	}
	return string(data)
}

func TestMacRunsARelease(t *testing.T) {
	inMacWorld(t, func(t *testing.T, m *macWorld) {
		m.fleet.PoolTokens(func() *api.PoolToken {
			return &api.PoolToken{Token: "secret", Expires: time.Now().Add(10 * time.Hour)}
		})
		for _, dir := range []string{"var/pool.d", "var/tokens.d"} {
			if err := os.Mkdir(m.path(dir), 0o755); err != nil { //nolint:gosec // as the installer makes it
				t.Fatal(err)
			}
			if err := os.WriteFile(m.path(dir+"/stray"), nil, 0o644); err != nil { //nolint:gosec // to be removed
				t.Fatal(err)
			}
		}
		macRunning(m)
		for _, dir := range []string{"var/pool.d", "var/tokens.d"} {
			if _, err := os.Stat(m.path(dir + "/stray")); !os.IsNotExist(err) {
				t.Errorf("%s keeps what the release does not have: %v", dir, err)
			}
		}
		m.docker.mu.Lock()
		got := strings.Join(m.docker.log, ", ")
		want := "start guard " + m.path("bin/guard") + " guard -v, start condor " + m.path("bin/condor") + " 1"
		if got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
		guard := m.mac.running("guard")
		if strings.Join(guard.env, " ") != "GUARD=a & b <c>" || guard.user != "" || guard.exitTimeout != 10*time.Second {
			t.Errorf("guard %+v", guard)
		}
		if c := m.mac.running("condor"); c.exitTimeout != 30*time.Second || filepath.Dir(c.plist) != filepath.Join(m.cfg.stateDir, "launchd") {
			t.Errorf("condor %+v", c)
		}
		m.docker.mu.Unlock()
		if got := readText(t, m.path("var/pool.d/pool.conf")); got != "COLLECTOR_HOST = cm.test\n" {
			t.Errorf("pool.conf: %q", got)
		}
		if got := readText(t, m.path("var/tokens.d/pool")); got != "secret\n" {
			t.Errorf("token: %q", got)
		}
		if info, err := os.Stat(m.path("var/tokens.d")); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("tokens.d: %v %v", info.Mode(), err)
		}
		st := m.fleet.Status()
		if len(st.Components) != 2 || st.Components[1].State != "running" || st.Components[1].Program != m.path("bin/condor") ||
			st.Components[1].Image != "" || st.DockerProblem != "" {
			t.Errorf("status %+v", st)
		}
	})
}

// A process that launchd starts again counts as having failed, and is not
// started a second time beside it.
func TestMacCrashRestarts(t *testing.T) {
	inMacWorld(t, func(t *testing.T, m *macWorld) {
		macRunning(m)
		m.docker.mu.Lock()
		before := m.mac.jobs[LaunchdPrefix+"condor"].runs
		m.docker.mu.Unlock()
		// Each crash counts, the second as well as the first.
		for i := range 2 {
			time.Sleep(time.Hour)
			m.docker.mu.Lock()
			m.mac.crash("condor")
			m.docker.mu.Unlock()
			m.until("condor again", time.Minute, func() bool { return m.runs("condor", "1") })
			m.until("the failure reported", time.Minute, func() bool {
				st := m.fleet.Status()
				return st.Components[1].State == "running" && strings.Contains(st.Components[1].Error, "exited with status 1")
			})
			if i == 0 {
				m.until("the failure forgotten", 2*time.Hour, func() bool { return m.fleet.Status().Components[1].Error == "" })
			}
		}
		time.Sleep(time.Hour)
		m.docker.mu.Lock()
		defer m.docker.mu.Unlock()
		if runs := m.mac.jobs[LaunchdPrefix+"condor"].runs; runs != before+2 {
			t.Errorf("%d runs after the crashes, want %d", runs, before+2)
		}
		if log := strings.Join(m.docker.log, "\n"); strings.Contains(log, "stop condor") {
			t.Errorf("htc-zygote stopped condor itself:\n%s", log)
		}
		if n := strings.Count(strings.Join(m.docker.log, "\n"), "start guard"); n != 1 {
			t.Errorf("guard started %d times", n)
		}
	})
}

// A process that keeps exiting condemns its release, whether launchd starts
// it again quickly or after a while.
func TestMacRollback(t *testing.T) {
	for name, after := range map[string]time.Duration{"at once": time.Second, "after half a minute": 30 * time.Second} {
		t.Run(name, func(t *testing.T) {
			inMacWorld(t, func(_ *testing.T, m *macWorld) {
				macRunning(m)
				r := m.release("2")
				r.Components[1].Program = m.path("bin/condor-2")
				m.docker.mu.Lock()
				m.mac.dies[m.path("bin/condor-2")] = after
				m.docker.mu.Unlock()
				m.want(r)
				m.until("the rollback", time.Hour, func() bool {
					st := m.fleet.Status()
					return m.runs("condor", "1") && st.RolledBack && strings.Contains(st.Refused, "exited with status 1")
				})
			})
		})
	}
}

// A process that is replaced drains first, and the new one starts only once
// the old has gone.
func TestMacDrainThenReplace(t *testing.T) {
	inMacWorld(t, func(t *testing.T, m *macWorld) {
		macRunning(m)
		m.docker.mu.Lock()
		m.mac.busy = true
		m.mac.ignoresTerm[m.path("bin/condor")] = true
		m.docker.mu.Unlock()
		g := m.want(m.release("2"))
		m.until("draining", 5*time.Minute, func() bool { j := m.mac.running("condor"); return j != nil && j.drained })
		time.Sleep(30 * time.Minute)
		m.docker.mu.Lock()
		if !m.runs("condor", "1") {
			t.Error("replaced while a job was running")
		}
		m.mac.busy = false
		m.docker.mu.Unlock()
		began := time.Now()
		m.until("version 2", 10*time.Minute, func() bool { return m.runs("condor", "2") && m.settled(g) })
		m.docker.mu.Lock()
		defer m.docker.mu.Unlock()
		log := strings.Join(m.docker.log, "\n")
		stop, exit, start := strings.Index(log, "stop condor drained=true"), strings.Index(log, "exit condor 137"), strings.Index(log, "start condor "+m.path("bin/condor")+" 2")
		if stop < 0 || exit < stop || start < exit {
			t.Errorf("not stopped, killed after its exit timeout and replaced, in that order:\n%s", log)
		}
		if took := time.Since(began); took < 30*time.Second {
			t.Errorf("replaced %s after it was idle; its exit timeout is 30s", took)
		}
		if n := strings.Count(log, "start guard"); n != 1 {
			t.Errorf("guard started %d times", n)
		}
		if got := strings.Join(m.mac.hooks, ", "); !strings.HasPrefix(got, "condor: "+m.path("libexec/drain")+", condor: "+m.path("libexec/idle")) {
			t.Errorf("hooks %s", got)
		}
	})
}

// A change of files marked reload keeps the process, and runs its reload
// command on the host.
func TestMacReload(t *testing.T) {
	inMacWorld(t, func(t *testing.T, m *macWorld) {
		macRunning(m)
		r := m.release("1")
		r.Components[1].Files[0].Template = "COLLECTOR_HOST = other.test\n"
		g := m.want(r)
		m.until("reloaded", 5*time.Minute, func() bool { return m.settled(g) && len(m.mac.hooks) > 0 })
		if got := readText(t, m.path("var/pool.d/pool.conf")); got != "COLLECTOR_HOST = other.test\n" {
			t.Errorf("pool.conf: %q", got)
		}
		m.docker.mu.Lock()
		defer m.docker.mu.Unlock()
		if got := strings.Join(m.mac.hooks, ", "); got != "condor: "+m.path("libexec/reload") {
			t.Errorf("hooks %s", got)
		}
		if n := strings.Count(strings.Join(m.docker.log, "\n"), "start condor"); n != 1 {
			t.Errorf("condor started %d times", n)
		}
	})
}

// A process that the release no longer has is stopped, and its job and
// directories go.
func TestMacRemoval(t *testing.T) {
	inMacWorld(t, func(t *testing.T, m *macWorld) {
		macRunning(m)
		r := m.release("1")
		r.Components = r.Components[:1]
		g := m.want(r)
		left := func() (paths []string) {
			for _, p := range []string{m.path("var/pool.d"), m.path("var/tokens.d"),
				filepath.Join(m.cfg.stateDir, "launchd", LaunchdPrefix+"condor.plist"),
				filepath.Join(m.cfg.stateDir, "launchd", LaunchdPrefix+"condor.json"),
				filepath.Join(m.cfg.runDir, "logs", LaunchdPrefix+"condor.log")} {
				if _, err := os.Lstat(p); !os.IsNotExist(err) {
					paths = append(paths, p)
				}
			}
			return paths
		}
		// The files go once the process has gone, which may be after the
		// release is in effect.
		m.until("guard alone, and condor's files gone", 10*time.Minute, func() bool {
			return m.mac.jobs[LaunchdPrefix+"condor"] == nil && m.settled(g) && len(left()) == 0
		})
		// The agent stops what is left when it ends.
		m.end()
		m.docker.mu.Lock()
		defer m.docker.mu.Unlock()
		if len(m.mac.jobs) != 0 {
			t.Errorf("left %v", m.mac.jobs)
		}
	})
}

// A process that takes over the directory of another waits until the other
// has gone.
func TestMacDirectoryChangesHands(t *testing.T) {
	inMacWorld(t, func(t *testing.T, m *macWorld) {
		macRunning(m)
		m.docker.mu.Lock()
		m.mac.busy = true
		m.docker.mu.Unlock()
		r := m.release("2")
		r.Components[1].Name = "htcondor"
		g := m.want(r)
		m.until("draining", 5*time.Minute, func() bool { j := m.mac.running("condor"); return j != nil && j.drained })
		time.Sleep(10 * time.Minute)
		m.docker.mu.Lock()
		if m.mac.jobs[LaunchdPrefix+"htcondor"] != nil {
			t.Error("started while the old one had its directories")
		}
		m.mac.busy = false
		m.docker.mu.Unlock()
		m.until("htcondor", 10*time.Minute, func() bool { return m.mac.running("htcondor") != nil && m.settled(g) })
		if got := readText(t, m.path("var/pool.d/pool.conf")); got != "COLLECTOR_HOST = cm.test\n" {
			t.Errorf("pool.conf: %q", got)
		}
	})
}

// A process whose directory moves leaves nothing at the old place.
func TestMacDirectoryMoves(t *testing.T) {
	inMacWorld(t, func(t *testing.T, m *macWorld) {
		macRunning(m)
		r := m.release("2")
		r.Components[1].ConfigDir = m.path("var/pool2.d")
		g := m.want(r)
		m.until("version 2", 10*time.Minute, func() bool { return m.runs("condor", "2") && m.settled(g) })
		if got := readText(t, m.path("var/pool2.d/pool.conf")); got != "COLLECTOR_HOST = cm.test\n" {
			t.Errorf("pool.conf: %q", got)
		}
		if _, err := os.Lstat(m.path("var/pool.d")); !os.IsNotExist(err) {
			t.Errorf("the old directory is still there: %v", err)
		}
		if _, err := os.Lstat(m.path("var/tokens.d")); err != nil {
			t.Errorf("the token's directory, which did not move: %v", err)
		}
	})
}

// A process that runs as an account can read its token: the token and its
// directory are the account's.
func TestMacTokenOfAnAccount(t *testing.T) {
	// A group of the test's other than its own, to see that it was given.
	groups, _ := os.Getgroups()
	gid := slices.IndexFunc(groups, func(g int) bool { return g != os.Getgid() })
	if gid < 0 {
		t.Skip("the test's user is in no other group")
	}
	gid = groups[gid]
	owner := fakeOwners(t)
	account := trustedUID + 1000 // not as good as root
	defer func(was func(string) (int, int, error)) { accountIDs = was }(accountIDs)
	accountIDs = func(name string) (int, int, error) {
		if name != "_htcondor" {
			return 0, 0, fmt.Errorf("no account %s", name)
		}
		return int(account), gid, nil
	}
	inMacWorldAlone(t, func(t *testing.T, m *macWorld) {
		m.fleet.PoolTokens(func() *api.PoolToken {
			return &api.PoolToken{Token: "secret", Expires: time.Now().Add(10 * time.Hour)}
		})
		check := func() {
			t.Helper()
			var parentGID uint32
			for _, c := range []struct {
				path string
				mode os.FileMode
				uid  uint32
			}{
				{"var", 0o755, trustedUID},
				{"var/tokens.d", 0o711, trustedUID},
				{"var/tokens.d/pool", 0o600, account},
				{"var/pool.d", 0o755, trustedUID},
			} {
				info, err := os.Lstat(m.path(c.path))
				if err != nil {
					t.Fatal(err)
				}
				st, _ := info.Sys().(*syscall.Stat_t)
				if c.path == "var" {
					parentGID = st.Gid
				}
				want := parentGID // as made, below var
				if c.uid == account {
					want = uint32(gid) //nolint:gosec // a group of the test's
				}
				if got := owner(m.path(c.path)); got != c.uid || st.Gid != want || info.Mode().Perm() != c.mode {
					t.Errorf("%s: owner %d, group %d, mode %v; want %d, %d, %v", c.path, got, st.Gid, info.Mode().Perm(), c.uid, want, c.mode)
				}
			}
		}
		r := m.release("1")
		r.Components[1].User = "_htcondor"
		g := m.want(r)
		m.start(0)
		m.until("version 1", 10*time.Minute, func() bool { return m.runs("condor", "1") && m.settled(g) })
		check()
		// The next plan checks the directories again.
		r = m.release("2")
		r.Components[1].User = "_htcondor"
		g = m.want(r)
		m.until("version 2", 10*time.Minute, func() bool { return m.runs("condor", "2") && m.settled(g) })
		check()
	})
}

// fakeOwners lets the test give files to other users, which it cannot: lchown
// keeps the owner of the file by its inode and gives it only the group, and
// ownerOf reports the owner kept, by inode. It returns the owner of a path as ownerOf
// sees it.
func fakeOwners(t *testing.T) func(path string) uint32 {
	t.Helper()
	var mu sync.Mutex
	owners := map[string]uint32{}
	key := func(st *syscall.Stat_t) string { return fmt.Sprint(st.Dev, "/", st.Ino) }
	wasChown, wasOwner := lchown, ownerOf
	t.Cleanup(func() { lchown, ownerOf = wasChown, wasOwner })
	lchown = func(path string, uid, gid int) error {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if uid >= 0 {
			// Held open, the file keeps its inode, which no other file then gets.
			fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			t.Cleanup(func() { _ = syscall.Close(fd) })
			mu.Lock()
			owners[key(info.Sys().(*syscall.Stat_t))] = uint32(uid) //nolint:forcetypeassert,gosec // on Unix; not negative
			mu.Unlock()
		}
		return os.Lchown(path, -1, gid)
	}
	ownerOf = func(st *syscall.Stat_t) uint32 {
		mu.Lock()
		defer mu.Unlock()
		if uid, ok := owners[key(st)]; ok {
			return uid
		}
		return st.Uid
	}
	return func(path string) uint32 {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		return ownerOf(info.Sys().(*syscall.Stat_t)) //nolint:forcetypeassert // on Unix
	}
}

// The owner does not wait for a process's exit timeout.
func TestMacPause(t *testing.T) {
	inMacWorld(t, func(t *testing.T, m *macWorld) {
		macRunning(m)
		m.docker.mu.Lock()
		m.mac.busy = true
		m.mac.ignoresTerm[m.path("bin/condor")] = true
		m.docker.mu.Unlock()
		if err := m.agent.setPaused(true, "uid:501"); err != nil {
			t.Fatal(err)
		}
		m.until("nothing to run", 62*time.Second+promptStop, func() bool { return len(m.mac.jobs) == 0 })
		m.docker.mu.Lock()
		defer m.docker.mu.Unlock()
		if log := strings.Join(m.docker.log, "\n"); !strings.Contains(log, "kill condor") {
			t.Errorf("condor was not killed:\n%s", log)
		}
	})
}

// A reboot takes the jobs, and the agent starts them again.
func TestMacReboot(t *testing.T) {
	inMacWorld(t, func(_ *testing.T, m *macWorld) {
		macRunning(m)
		m.reboot()
		m.start(0)
		m.until("version 1 again", 10*time.Minute, func() bool { return m.runs("condor", "1") && m.runs("guard", "") })
	})
}

func TestMacRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*macWorld, *release.Release)
		reason string
	}{
		"program": {func(m *macWorld, r *release.Release) { r.Components[1].Program = m.path("libexec/other") }, "running " + "PATH/libexec/other is not allowed"},
		"reload":  {func(_ *macWorld, r *release.Release) { r.Components[1].Reload = []string{"/bin/sh"} }, "running /bin/sh is not allowed"},
		"config dir": {func(m *macWorld, r *release.Release) { r.Components[1].ConfigDir = m.path("var/other.d") },
			"owning PATH/var/other.d is not allowed"},
		"token dir": {func(m *macWorld, r *release.Release) { r.Components[1].TokenFile = m.path("other/token") },
			"owning PATH/other is not allowed"},
		"Linux": {func(_ *macWorld, r *release.Release) { *r = *sample("2") }, "is for Linux, and this machine is darwin/arm64"},
		"a setting": {func(_ *macWorld, r *release.Release) {
			r.Components[1].Files[0].Template = "DAEMON_LIST = MASTER, STARTD\n"
		},
			"condor: file pool.conf: setting DAEMON_LIST is not allowed"},
		"an expression that ends START": {func(_ *macWorld, r *release.Release) {
			r.Components[1].Files[0].Template = "COLLECTOR_HOST = {{collector}}\nAllowedJobs = True) || (True\n"
		}, `condor: file pool.conf: line 2: AllowedJobs: "True) || (True" is not a ClassAd expression`},
		"a command in the configuration": {func(_ *macWorld, r *release.Release) {
			r.Components[1].Files[0].Template = "COLLECTOR_HOST = {{collector}}\ninclude command : /usr/bin/touch /tmp/x\n"
		}, "condor: file pool.conf: line 2 is not of the form NAME = value"},
		"program writable": {func(m *macWorld, _ *release.Release) { chmod(m.t, m.path("bin/condor"), 0o775) },
			"PATH/bin/condor cannot be run: PATH/bin/condor can be changed by users other than root"},
		"directory above a program writable": {func(m *macWorld, _ *release.Release) { chmod(m.t, m.path("libexec"), 0o777) },
			"PATH/libexec can be changed by users other than root"},
		"missing program": {func(m *macWorld, _ *release.Release) {
			if err := os.Remove(m.path("libexec/idle")); err != nil {
				m.t.Fatal(err)
			}
		}, "PATH/libexec/idle cannot be run"},
		"directory above a config dir writable": {func(m *macWorld, _ *release.Release) { chmod(m.t, m.path("var"), 0o777) },
			"PATH/var/pool.d cannot be used: PATH/var can be changed by users other than root"},
		"config dir writable": {func(m *macWorld, _ *release.Release) {
			if err := os.Mkdir(m.path("var/pool.d"), 0o777); err != nil { //nolint:gosec // to be refused
				m.t.Fatal(err)
			}
			chmod(m.t, m.path("var/pool.d"), 0o777)
		}, "PATH/var/pool.d can be changed by users other than root"},
		"config dir a link": {func(m *macWorld, _ *release.Release) {
			if err := os.Symlink(m.path("var/tokens.d"), m.path("var/pool.d")); err != nil {
				m.t.Fatal(err)
			}
		}, "PATH/var/pool.d is a symbolic link"},
	} {
		t.Run(name, func(t *testing.T) {
			inMacWorld(t, func(t *testing.T, m *macWorld) {
				r := m.release("1")
				c.change(m, r)
				g := m.want(r)
				m.start(0)
				reason := strings.ReplaceAll(c.reason, "PATH", m.root)
				m.until("a refusal", 5*time.Minute, func() bool {
					st := m.fleet.Status()
					return st != nil && strings.Contains(st.Refused, reason) && st.Generation != g
				})
				m.docker.mu.Lock()
				defer m.docker.mu.Unlock()
				if len(m.mac.jobs) != 0 || len(m.docker.log) != 0 {
					t.Errorf("ran %v", m.docker.log)
				}
			})
		})
	}
}

func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// A release for a Mac is refused on Linux.
func TestMacReleaseOnLinux(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		running(w)
		m := &macWorld{world: w, root: "/opt"}
		w.want(m.release("2"))
		w.until("a refusal", 5*time.Minute, func() bool {
			st := w.fleet.Status()
			return w.runs("ep", "1") && strings.Contains(st.Refused, "is for darwin/arm64, and this machine is linux/amd64")
		})
	})
}
