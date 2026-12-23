package agent

import (
	"context"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/docker"
	"github.com/htcondor/htc-fleet/internal/fleettest"
	"github.com/htcondor/htc-fleet/release"
)

// beforeTests, if set, runs before the tests, as when this program is to be
// another.
var beforeTests func()

func TestMain(m *testing.M) {
	if beforeTests != nil {
		beforeTests()
	}
	trustedUID = uint32(os.Getuid()) //nolint:gosec // never negative here
	syncFile = func(*os.File) error { return nil }
	auditFlush = 5 * time.Minute
	os.Exit(m.Run())
}

func jsonUnmarshal(text string, v any) error { return json.Unmarshal([]byte(text), v) }

// world is a host, its Docker and the service, under a clock that jumps ahead
// whenever everybody waits.
type world struct {
	t       *testing.T
	cfg     *Config
	docker  *fakeDocker
	mac     *fakeLaunchd // runs the components instead of docker, if set
	host    *fakeHost
	fleet   *fleettest.Server
	service http.Handler // in the place of fleet, if set
	signer  *mldsa.PrivateKey
	uptime  func() time.Duration // for the isolation's report, if set
	offline bool                 // the service cannot be reached
	hangs   bool                 // the service never answers to the audit trail and logs
	stalls  bool                 // nor to activity
	stalled int                  // requests that wait for that
	metered bool                 // the network is metered
	cost    error                // why whether it is metered cannot be told
	boot    time.Time
	boots   int      // counts reboots
	starts  int      // counts systemd's invocations: every start but a reload's
	program *Program // nil if it may not update itself
	// prove makes start prove a new version before it runs it, as the
	// program does.
	prove bool

	mu      sync.Mutex
	panics  map[string]int // requests that panic, by path; "plan" counts plans
	logged  strings.Builder
	agent   *Agent
	session *session
	gone    chan struct{} // closed when the agent has ended
	stop    func()
	leave   func() // ends the agent as a reload does
	// jobSockets are the Docker sockets of components, one for each run.
	jobSockets []*fakeJobSockets
}

// RoundTrip makes the world the network between host and service.
func (w *world) RoundTrip(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	offline := w.offline
	hangs := w.hangs && (r.URL.Path == api.AuditPath || r.URL.Path == api.LogPath)
	stalls := w.stalls && r.URL.Path == api.ActivityPath
	panics := w.panics[r.URL.Path] > 0
	if panics {
		w.panics[r.URL.Path]--
	}
	w.mu.Unlock()
	if panics {
		panic("the network panics at " + r.URL.Path)
	}
	if stalls {
		w.stall(1)
		defer w.stall(-1)
	}
	if hangs || stalls {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	if offline {
		return nil, errors.New("no route to host")
	}
	rec := httptest.NewRecorder()
	if w.service != nil {
		w.service.ServeHTTP(rec, r)
	} else {
		w.fleet.ServeHTTP(rec, r)
	}
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	resp := rec.Result()
	resp.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	return resp, nil
}

func (w *world) stall(n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stalled += n
}

func (w *world) setOffline(yes bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.offline = yes
}

// inWorld runs a test in a world whose service knows the host already. The
// agent is not started. Worlds share nothing, so the test runs beside others:
// one that changes what they share, as a variable of the package or the
// environment, uses inWorldAlone.
func inWorld(t *testing.T, f func(*testing.T, *world)) {
	t.Helper()
	t.Parallel()
	inWorldAlone(t, f)
}

// inWorldAlone is inWorld for a test that no other may run beside.
func inWorldAlone(t *testing.T, f func(*testing.T, *world)) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		key, err := release.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		w := &world{t: t, docker: newFakeDocker(), signer: key, boot: time.Now(), fleet: fleettest.New("https://fleet.test"), panics: map[string]int{}}
		w.host = newFakeHost(w.docker)
		w.cfg = &Config{
			Service: "https://fleet.test", ReleaseKeys: []string{release.FormatPublicKey(key.PublicKey())},
			stateDir: filepath.Join(dir, "state"), runDir: filepath.Join(dir, "run"), platform: "linux/amd64",
			Allow: &Policy{Images: []string{"reg.test/"}, DockerSocket: true, HostNetwork: true,
				Binds: []Bind{{Path: filepath.Join(dir, "run", "host")}}},
		}
		if err := w.cfg.complete(); err != nil {
			t.Fatal(err)
		}
		hostKey, err := PublicKey(w.cfg)
		if err != nil {
			t.Fatal(err)
		}
		w.fleet.Register(hostKey)
		f(t, w)
		w.end()
		for _, p := range append(w.docker.problems, w.fleet.Problems()...) {
			t.Error("violation:", p)
		}
	})
}

// start starts the agent, which will crash at the given call that changes
// Docker, or not if that is zero.
func (w *world) start(crashAt int) {
	w.t.Helper()
	w.starts++
	w.startAgain(crashAt)
}

// reload ends the agent and starts it again in the same process, as systemd's
// reload does.
func (w *world) reload() {
	w.t.Helper()
	w.leave()
	<-w.gone
	w.agent.HandOffDocker(time.Second) // as the program does
	w.stop()
	w.startAgain(0)
}

func (w *world) bootID() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strconv.Itoa(w.boots)
}

func (w *world) invocation() string { return "invocation " + strconv.Itoa(w.starts) }

func (w *world) startAgain(crashAt int) {
	w.t.Helper()
	ctx, cancel := context.WithCancel(w.t.Context())
	leave := make(chan struct{})
	var left []byte // the file of runs, as a crash leaves it
	s := &session{fakeDocker: w.docker, dead: make(chan struct{}), crashAt: crashAt, crash: func() {
		left, _ = os.ReadFile(runsFile(w.cfg.stateDir))
		close(leave)
	}}
	var d dockerAPI = s
	if w.mac != nil {
		d = newProcessHost(filepath.Join(w.cfg.stateDir, "launchd"), filepath.Join(w.cfg.runDir, "logs"), w.mac)
	}
	sockets := newFakeJobSockets(filepath.Join(w.cfg.runDir, "docker"))
	w.jobSockets = append(w.jobSockets, sockets)
	a, unlock, err := New(w.cfg, Options{
		jobSockets: sockets,
		Docker:     d, Transport: w, Program: w.program, Clock: func() time.Duration { return time.Since(w.boot) },
		isolationLaunch: w.host.launch,
		boot:            w.bootID, invocation: w.invocation,
		makePlan: func(d *api.Desired, keys *release.Trust, allow *Policy, epochs map[string]int, platform, kind string) (*plan, error) {
			w.mu.Lock()
			n := w.panics["plan"]
			if n > 0 {
				w.panics["plan"]--
			}
			w.mu.Unlock()
			if n > 0 {
				panic("cannot make a plan")
			}
			return makePlan(d, keys, allow, epochs, platform, kind)
		},
		metered: func(context.Context) (bool, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.metered, w.cost
		},
		hasGPU: func() bool {
			w.docker.mu.Lock()
			defer w.docker.mu.Unlock()
			return w.docker.gpu
		},
		Log: slog.New(slog.NewTextHandler(io.MultiWriter(w.t.Output(), (*worldLog)(w)), &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.String("t", time.Since(w.boot).Round(time.Second/10).String())
			}
			return a
		}})),
	})
	if err != nil {
		w.t.Fatal(err)
	}
	if w.uptime != nil {
		a.engine.iso.uptime = w.uptime
	}
	if w.prove {
		if !a.OnTrial() {
			w.t.Fatal("not on trial")
		}
		if err := a.Prove(ctx); err != nil {
			w.t.Fatal(err)
		}
	}
	gone := make(chan struct{})
	go func() {
		a.Run(ctx, leave)
		if s.isDead() && left != nil { // it did not live to change them
			if err := os.WriteFile(runsFile(w.cfg.stateDir), left, 0o600); err != nil {
				w.t.Error(err)
			}
		}
		unlock()
		close(gone)
	}()
	w.agent, w.session, w.gone, w.stop, w.leave = a, s, gone, cancel, func() { close(leave) }
}

// worldLog keeps what the agent logs, as well as showing it.
type worldLog world

func (l *worldLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.logged.Write(p)
}

// log returns what the agent logged, its own lines and those it does not send
// alike.
func (w *world) log() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.logged.String()
}

// end stops the agent as systemd would.
func (w *world) end() {
	if w.stop != nil {
		w.stop()
		<-w.gone
		w.stop = nil
	}
}

// kill ends the agent without any chance to clean up.
func (w *world) kill() {
	w.docker.mu.Lock()
	if !w.session.isDead() {
		close(w.session.dead)
		w.session.crash()
	}
	w.docker.mu.Unlock()
	<-w.gone
	w.stop()
	w.stop = nil
}

// reboot is a kill that takes the containers and /run with it.
func (w *world) reboot() {
	w.kill()
	w.docker.mu.Lock()
	for _, c := range w.docker.containers {
		if c.Running() {
			c.State = "exited"
		}
	}
	if w.mac != nil {
		w.mac.reboot()
	}
	w.docker.mu.Unlock()
	w.mu.Lock()
	w.boots++
	w.mu.Unlock()
	if err := os.RemoveAll(w.cfg.runDir); err != nil {
		w.t.Fatal(err)
	}
}

// until waits for something, looking once a second.
func (w *world) until(what string, limit time.Duration, f func() bool) {
	w.t.Helper()
	for end := time.Now().Add(limit); ; time.Sleep(time.Second) {
		synctest.Wait()
		w.docker.mu.Lock()
		ok := f()
		w.docker.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(end) {
			w.docker.mu.Lock()
			defer w.docker.mu.Unlock()
			w.t.Fatalf("no %s after %s; status %+v\ndocker: %s", what, limit, w.fleet.Status(), strings.Join(w.docker.log, "\n        "))
		}
	}
}

// runs reports whether a component runs a version. w.docker.mu is held.
func (w *world) runs(name, version string) bool {
	c := w.docker.running(name)
	return c != nil && strings.Contains(c.Image, "-"+version+"@")
}

// settled reports whether the service was told that a generation is in effect.
func (w *world) settled(generation string) bool {
	st := w.fleet.Status()
	return st != nil && st.Generation == generation && st.Refused == ""
}

func image(name string) string {
	return "reg.test/" + name + "@sha256:" + hash(name)
}

// sample is a release like the one for CHTC: a network driver, and a component
// that runs jobs on the network.
func sample(version string) *release.Release {
	def := "1"
	return &release.Release{
		Format: release.Format, Name: "sample", Version: version, Epoch: 1, OfflineLimitHours: 24,
		Variables: map[string]release.Variable{"cores": {Type: "int", Default: &def}},
		Networks:  []release.Network{{Name: "jobs", Driver: "htc", After: "vpn"}},
		Components: []release.Component{
			{Name: "vpn", Image: image("vpn-1"), Network: "host"},
			{
				Name: "ep", Image: image("ep-" + version), Network: "bridge", After: []string{"vpn"},
				DockerSocket: true, JobLabel: "job", ConfigDir: "/config", Reload: []string{"reload"},
				Files: []release.File{{Path: "ep.conf", Template: "CORES = {{cores}}\n", Reload: true}},
				Drain: []string{"drain"}, Idle: []string{"idle"}, DrainLimitSeconds: 3600, StopTimeoutSeconds: 60,
			},
		},
	}
}

func (w *world) signed(r *release.Release) *release.Envelope {
	w.t.Helper()
	e, err := release.Sign(r, w.signer)
	if err != nil {
		w.t.Fatal(err)
	}
	return e
}

func (w *world) want(r *release.Release) string {
	w.t.Helper()
	return w.fleet.Want(api.Desired{Release: w.signed(r)})
}

// job starts a job as the execution point would.
func (w *world) job() {
	w.docker.mu.Lock()
	defer w.docker.mu.Unlock()
	if c := w.docker.running("ep"); c == nil || c.drained {
		w.t.Fatal("no execution point to start a job")
	}
	w.docker.add("job", map[string]string{"job": "yes"}, true)
}

func (w *world) finishJobs() {
	w.docker.mu.Lock()
	defer w.docker.mu.Unlock()
	for id, c := range w.docker.containers {
		if c.job {
			delete(w.docker.containers, id)
		}
	}
}

var _ dockerAPI = (*session)(nil)
var _ dockerAPI = (*docker.Client)(nil)
