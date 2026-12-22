package agent

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleettest"
)

// fakeConsoleAgent records what the console socket asks of the agent.
type fakeConsoleAgent struct {
	mu       sync.Mutex
	switched []string
	glanced  []int
	stopped  []int
}

func (f *fakeConsoleAgent) glanceFor(uid int) Glance {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.glanced = append(f.glanced, uid)
	return Glance{State: GlanceLending, Reason: "Ready for jobs.", Connected: true}
}

func (f *fakeConsoleAgent) pauseFromScreen(paused bool, uid int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.switched = append(f.switched, strconv.FormatBool(paused)+" uid:"+strconv.Itoa(uid))
	return nil
}

func (f *fakeConsoleAgent) stopConnectingFor(uid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, uid)
}

func (f *fakeConsoleAgent) calls() ([]string, []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.switched), slices.Clone(f.glanced)
}

// consoleClient asks over the socket at path, as the Mac app does.
func consoleClient(path string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}
}

func askConsole(t *testing.T, c *http.Client, method, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "http://agent"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// The console socket answers the user at the screen, whom it tells by the
// socket's peer credentials, with status, pause and resume, and nothing else.
func TestConsoleSocket(t *testing.T) {
	// Short, for the socket's path.
	dir, err := os.MkdirTemp("", "console")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg := &Config{runDir: dir}
	ln, err := ListenConsole(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(cfg.ConsoleSocket()); err != nil || info.Mode().Perm() != 0o666 {
		t.Fatalf("socket %v %v", info, err)
	}
	me := os.Getuid()
	var mu sync.Mutex
	console, consoleErr := me, error(nil)
	fake := &fakeConsoleAgent{}
	// Everybody gets through to the handler, which answers only the user at
	// the screen.
	server := serveConsole(ln, consoleHandler(fake, func() (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return console, consoleErr
	}), consoleConns, 10*time.Second, func(int) bool { return true })
	t.Cleanup(func() { _ = server.Close() })
	c := consoleClient(cfg.ConsoleSocket())
	at := func(uid int, err error) {
		mu.Lock()
		defer mu.Unlock()
		console, consoleErr = uid, err
	}

	t.Run("the user at the screen", func(t *testing.T) {
		at(me, nil)
		code, body := askConsole(t, c, http.MethodGet, "/status")
		var g Glance
		if code != http.StatusOK || json.Unmarshal([]byte(body), &g) != nil || g.State != GlanceLending {
			t.Fatalf("status: %d %s", code, body)
		}
		// Who paused is who is at the other end, whatever the request says.
		for _, path := range []string{"/pause", "/resume?by=uid:0", "/pause?by=root"} {
			if code, body := askConsole(t, c, http.MethodPost, path); code != http.StatusNoContent {
				t.Errorf("%s: %d %s", path, code, body)
			}
		}
		switched, glanced := fake.calls()
		who := "uid:" + strconv.Itoa(me)
		if want := []string{"true " + who, "false " + who, "true " + who}; !slices.Equal(switched, want) {
			t.Errorf("switched %q, want %q", switched, want)
		}
		if !slices.Equal(glanced, []int{me}) {
			t.Errorf("status for %v", glanced)
		}
		if code, body := askConsole(t, c, http.MethodPost, "/stop-connecting?for=1"); code != http.StatusNoContent {
			t.Errorf("stop-connecting: %d %s", code, body)
		}
		fake.mu.Lock()
		defer fake.mu.Unlock()
		if !slices.Equal(fake.stopped, []int{me}) {
			t.Errorf("stopped for %v", fake.stopped)
		}
	})

	t.Run("nothing else", func(t *testing.T) {
		at(me, nil)
		before, _ := fake.calls()
		for _, r := range [][2]string{
			{http.MethodPost, "/stop"}, {http.MethodPost, "/enroll"}, {http.MethodPost, "/connect?for=" + strconv.Itoa(me)},
			{http.MethodGet, "/policy"}, {http.MethodGet, "/pause"}, {http.MethodGet, "/resume"}, {http.MethodPost, "/status"},
			{http.MethodPut, "/pause"}, {http.MethodDelete, "/status"}, {http.MethodPost, "/pause/now"}, {http.MethodGet, "/"},
		} {
			if code, _ := askConsole(t, c, r[0], r[1]); code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s: %d", r[0], r[1], code)
			}
		}
		if after, _ := fake.calls(); !slices.Equal(after, before) {
			t.Errorf("switched by another request: %q", after[len(before):])
		}
	})

	t.Run("anybody else", func(t *testing.T) {
		for _, c2 := range []struct {
			name string
			uid  int
			err  error
		}{
			{"another user at the screen", me + 1, nil},
			{"the login window", 0, nil},
			{"cannot be told", -1, errors.New("no console")},
		} {
			t.Run(c2.name, func(t *testing.T) {
				at(c2.uid, c2.err)
				before, glancedBefore := fake.calls()
				fake.mu.Lock()
				stoppedBefore := len(fake.stopped)
				fake.mu.Unlock()
				for _, r := range [][2]string{{http.MethodGet, "/status"}, {http.MethodPost, "/pause"}, {http.MethodPost, "/resume"},
					{http.MethodPost, "/stop-connecting"}} {
					if code, body := askConsole(t, c, r[0], r[1]); code != http.StatusForbidden || strings.Contains(body, "state") {
						t.Errorf("%s %s: %d %s", r[0], r[1], code, body)
					}
				}
				if after, glanced := fake.calls(); !slices.Equal(after, before) || !slices.Equal(glanced, glancedBefore) {
					t.Errorf("answered anyway: %q %v", after, glanced)
				}
				fake.mu.Lock()
				defer fake.mu.Unlock()
				if len(fake.stopped) != stoppedBefore {
					t.Errorf("stopped for %v", fake.stopped)
				}
			})
		}
	})
}

// A connection whose peer cannot be told is refused.
func TestConsoleUnknownPeer(t *testing.T) {
	fake := &fakeConsoleAgent{}
	h := consoleHandler(fake, func() (int, error) { return os.Getuid(), nil })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/pause", nil))
	if switched, _ := fake.calls(); rec.Code != http.StatusForbidden || len(switched) != 0 {
		t.Errorf("%d %q", rec.Code, switched)
	}
}

// A pause from the console is recorded as "sudo htc-zygote pause" by the same
// user records it, and stops the work.
func TestConsolePauseAudit(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(sample("1"))
		w.start(0)
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		h := consoleHandler(w.agent, func() (int, error) { return 501, nil })
		send := func(h http.Handler, uid int, path string) {
			ctx := context.WithValue(t.Context(), peerKey{}, uid)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, path, nil))
			if rec.Code != http.StatusNoContent {
				t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
			}
		}
		send(h, 501, "/pause?by=uid:0")
		w.until("paused", 5*time.Minute, func() bool { return w.docker.running("ep") == nil })
		if g := w.agent.glanceFor(501); g.State != GlancePaused || g.Reason != "Paused by you." {
			t.Errorf("%+v", g)
		}
		send(h, 501, "/resume")
		w.until("resumed", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		// What "sudo htc-zygote pause" sends, with SUDO_UID=501.
		send(w.agent.Control(func() {}), 0, "/pause?by=uid:501")
		paused, resumed := w.raw(auditPaused), w.raw(auditResumed)
		if len(paused) != 2 || len(resumed) != 1 {
			t.Fatalf("paused %q, resumed %q", paused, resumed)
		}
		actor := func(raw string) string {
			_, rest, _ := strings.Cut(raw, "Actor = ")
			field, _, _ := strings.Cut(rest, ";")
			return strings.TrimSuffix(strings.TrimSpace(field), "]")
		}
		if actor(paused[0]) != `"uid:501"` || actor(paused[0]) != actor(paused[1]) || actor(resumed[0]) != `"uid:501"` {
			t.Errorf("actors %s, %s, %s", actor(paused[0]), actor(paused[1]), actor(resumed[0]))
		}
	})
}

func TestGlance(t *testing.T) {
	act := func(state, why string) *Activity { return &Activity{State: state, Why: why} }
	enrolled := Overview{Service: "https://fleet.test", Enrolled: true, HostID: "h-abc"}
	with := func(f func(o *Overview)) Overview {
		o := enrolled
		f(&o)
		return o
	}
	for _, c := range []struct {
		name          string
		o             Overview
		state, reason string
		connected     bool
	}{
		{"new", Overview{Service: "https://fleet.test"}, GlanceNotConnected, "This machine is not connected to a fleet.", false},
		{"waits for staff", Overview{Awaiting: &Awaiting{Owner: "o"}}, GlanceWaiting, "Waiting for staff to approve this machine.", false},
		{"turned down", Overview{Awaiting: &Awaiting{Ended: api.HostRefused}}, GlanceNotConnected, "Staff turned this machine down.", false},
		{"lapsed", Overview{Awaiting: &Awaiting{Ended: api.HostLapsed}}, GlanceNotConnected, "Staff did not approve this machine in time.", false},
		{"removed", with(func(o *Overview) { o.Revoked = true }), GlanceNotWorking, "The fleet has removed this machine.", false},
		{"paused", with(func(o *Overview) {
			o.Status.OwnerPaused = true
			o.ScreenPause = 501
			o.Activity = act(StateWorking, "")
		}),
			GlancePaused, "Paused by you.", true},
		{"paused by another user", with(func(o *Overview) { o.Status.OwnerPaused = true; o.ScreenPause = 502 }), GlancePaused,
			"Paused by another user of this machine.", true},
		{"paused by root", with(func(o *Overview) { o.Status.OwnerPaused = true }), GlancePaused, "Paused by an administrator.", true},
		{"nothing assigned", with(func(o *Overview) { o.Idle = "nothing has been assigned to this machine" }), GlanceNotWorking,
			"Nothing has been assigned to this machine.", true},
		{"cannot start", with(func(o *Overview) { o.DockerProblem = "launchctl failed" }), GlanceNotWorking,
			"The programs that run jobs cannot be started.", true},
		{"starting", enrolled, GlanceLending, "Starting.", true},
		{"working", with(func(o *Overview) { o.Activity = act(StateWorking, "2 jobs") }), GlanceLending, "Running jobs for others.", true},
		{"ready", with(func(o *Overview) { o.Activity = act(StateReady, "") }), GlanceLending, "Ready for jobs.", true},
		{"in use", with(func(o *Overview) { o.Activity = act(StateOwner, "the owner is using the machine") }), GlanceLending,
			"You are using the machine.", true},
		{"problem", with(func(o *Overview) { o.Activity = act(StateProblem, "the machine has not passed its self-test") }), GlanceNotWorking,
			"The machine has not passed its self-test.", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := glance(&c.o, 501)
			if g.State != c.state || g.Reason != c.reason || g.Connected != c.connected {
				t.Errorf("%+v", g)
			}
			wantBy := map[string]string{"paused": PausedByYou, "paused by another user": PausedByOther, "paused by root": PausedByAdministrator}[c.name]
			if g.PausedBy != wantBy {
				t.Errorf("paused by %q, want %q", g.PausedBy, wantBy)
			}
			if (g.MachinePage == "https://fleet.test/machines/h-abc") != c.connected {
				t.Errorf("machine page %q", g.MachinePage)
			}
		})
	}
	o := with(func(o *Overview) { o.ServiceProblem = "connection refused" })
	if g := glance(&o, 501); g.Note != "The fleet cannot be reached at the moment." || g.State != GlanceLending {
		t.Errorf("%+v", g)
	}
}

// Root starts an enrollment that goes on alone; the user it names, and nobody
// else, sees its code on the console socket.
func TestConnectFor(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		w.want(sample("1"))
		w.start(0)
		var shown []EnrollEvent
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		w.agent.connectFor(ctx, 501, func(ev EnrollEvent) { shown = append(shown, ev) })
		cancel()
		if len(shown) != 1 || shown[0].Code == nil {
			t.Fatalf("shown %+v", shown)
		}
		g := w.agent.glanceFor(501)
		if g.State != GlanceNotConnected || g.Connecting == nil || g.Connecting.Code != shown[0].Code.UserCode ||
			!strings.HasPrefix(g.Connecting.Link, "https://fleet.test/") || g.Connecting.Expires.IsZero() {
			t.Fatalf("%+v %+v", g, g.Connecting)
		}
		if g := w.agent.glanceFor(502); g.Connecting != nil {
			t.Errorf("another user sees %+v", g.Connecting)
		}
		time.Sleep(time.Minute) // it goes on without whoever started it
		if err := w.fleet.Decide(shown[0].Code.UserCode, true); err != nil {
			t.Fatal(err)
		}
		w.until("connected", 5*time.Minute, func() bool {
			g := w.agent.glanceFor(501)
			return g.Connected && g.Connecting != nil && g.Connecting.Done
		})
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

// "htc-zygote enroll" at a terminal takes over from one that goes on alone.
func TestEnrollStopsConnecting(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		w.start(0)
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		w.agent.connectFor(ctx, 501, func(EnrollEvent) {})
		cancel()
		rec := &lockedRecorder{header: http.Header{}}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/enroll", nil)
		done := make(chan struct{})
		go func() {
			defer close(done)
			w.agent.Control(func() {}).ServeHTTP(rec, req)
		}()
		w.until("a code at the terminal", time.Minute, func() bool { return strings.Contains(rec.String(), "user_code") })
		if c := w.agent.glanceFor(501).Connecting; c == nil || c.Failed != "Stopped." {
			t.Errorf("the one alone: %+v", c)
		}
		var ev EnrollEvent
		if err := json.NewDecoder(strings.NewReader(rec.String())).Decode(&ev); err != nil || ev.Code == nil {
			t.Fatalf("%v %+v", err, ev)
		}
		_ = w.fleet.Decide(ev.Code.UserCode, true)
		<-done
		if !strings.Contains(rec.String(), `"done":true`) {
			t.Errorf("%s", rec.String())
		}
	})
}

// lockedRecorder is a ResponseWriter that a test may read while the handler
// writes.
type lockedRecorder struct {
	mu     sync.Mutex
	header http.Header
	body   strings.Builder
}

func (r *lockedRecorder) Header() http.Header { return r.header }
func (r *lockedRecorder) WriteHeader(int)     {}
func (r *lockedRecorder) Flush()              {}

func (r *lockedRecorder) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.body.Write(b)
}

func (r *lockedRecorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.body.String()
}

// A resume from the screen lifts only a pause made there, by whichever user,
// and leaves a release that was given up on as it is. Root's switch works as
// it did.
func TestScreenPause(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(sample("1"))
		w.start(0)
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		h := consoleHandler(w.agent, func() (int, error) { return 501, nil })
		ask := func(uid int, path string) int {
			ctx := context.WithValue(t.Context(), peerKey{}, uid)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, path, nil))
			return rec.Code
		}
		root := func(path string) {
			rec := httptest.NewRecorder()
			w.agent.Control(func() {}).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path+"?by=uid:501", nil))
			if rec.Code != http.StatusNoContent {
				t.Fatalf("root %s: %d", path, rec.Code)
			}
		}
		paused := func() State { return w.agent.store.get() }
		glanceAs := func(uid int) Glance {
			w.until("the engine has the switch", 5*time.Minute, func() bool {
				o := w.agent.overview()
				return o.Status.OwnerPaused == paused().Paused
			})
			return w.agent.glanceFor(uid)
		}

		root("/pause")
		if code := ask(501, "/resume"); code != http.StatusForbidden || !paused().Paused {
			t.Errorf("resumed root's pause from the screen: %d", code)
		}
		if g := glanceAs(501); g.Reason != "Paused by an administrator." || g.PausedBy != PausedByAdministrator {
			t.Errorf("%+v", g)
		}
		// A pause at the screen does not make root's its own.
		if code := ask(501, "/pause"); code != http.StatusNoContent {
			t.Errorf("pause: %d", code)
		}
		if code := ask(501, "/resume"); code != http.StatusForbidden || !paused().Paused {
			t.Errorf("resumed root's pause after a pause at the screen: %d", code)
		}
		root("/resume")

		if code := ask(501, "/pause"); code != http.StatusNoContent || paused().ScreenPause != 501 {
			t.Fatalf("pause: %d %+v", code, paused())
		}
		if g := glanceAs(501); g.Reason != "Paused by you." || g.PausedBy != PausedByYou {
			t.Errorf("%+v", g)
		}
		if g := glanceAs(502); g.Reason != "Paused by another user of this machine." || g.PausedBy != PausedByOther {
			t.Errorf("%+v", g)
		}
		// Another user who logged in at the screen since.
		if err := w.agent.pauseFromScreen(false, 502); err != nil || paused().Paused {
			t.Errorf("another user at the screen did not resume: %v", err)
		}

		// Root takes over a pause made at the screen.
		ask(501, "/pause")
		root("/pause")
		if code := ask(501, "/resume"); code != http.StatusForbidden || !paused().Paused || paused().ScreenPause != 0 {
			t.Errorf("resumed root's pause: %d %+v", code, paused())
		}
		root("/resume")

		failed := &Failed{Key: "k", Reason: "it did not work"}
		_ = w.agent.store.update(func(s *State) { s.Failed = failed })
		ask(501, "/pause")
		ask(501, "/resume")
		if s := paused(); s.Paused || s.Failed == nil {
			t.Errorf("after a resume at the screen: %+v", s)
		}
		root("/pause")
		root("/resume")
		if s := paused(); s.Failed != nil {
			t.Errorf("root's resume kept %+v", s.Failed)
		}
	})
}

// A switch at the screen that the components cannot be told of does not
// change, and the user at the screen hears why.
func TestScreenPauseUntold(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(sample("1"))
		w.start(0)
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		h := consoleHandler(w.agent, func() (int, error) { return 501, nil })
		ask := func(uid int, path string) int {
			ctx := context.WithValue(t.Context(), peerKey{}, uid)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodPost, path, nil))
			return rec.Code
		}
		paused := func() State { return w.agent.store.get() }
		owner := filepath.Join(w.agent.files.run, "host", "owner")
		untold := func() {
			t.Helper()
			if err := errors.Join(os.Remove(owner), os.Mkdir(owner, 0o755)); err != nil {
				t.Fatal(err)
			}
		}
		told := func() {
			t.Helper()
			if err := os.Remove(owner); err != nil {
				t.Fatal(err)
			}
		}
		untold()
		if code := ask(501, "/pause"); code != http.StatusInternalServerError || paused().Paused {
			t.Errorf("pause that the components were not told of: %d %+v", code, paused())
		}
		told()
		if code := ask(501, "/pause"); code != http.StatusNoContent || !paused().Paused {
			t.Fatalf("pause: %d %+v", code, paused())
		}
		untold()
		if code := ask(501, "/resume"); code != http.StatusInternalServerError || !paused().Paused || paused().ScreenPause != 501 {
			t.Errorf("resume that the components were not told of: %d %+v", code, paused())
		}
		told()
		if code := ask(501, "/resume"); code != http.StatusNoContent || paused().Paused {
			t.Fatalf("resume: %d %+v", code, paused())
		}
	})
}

// moved runs w until version 1 runs, ends the agent, and makes its state
// that of another service, as a change of the service in the settings would
// leave it. It returns the state before.
func moved(t *testing.T, w *world, was string) State {
	t.Helper()
	running(w)
	w.kill()
	path := filepath.Join(w.cfg.stateDir, "state.json")
	var s State
	if err := readJSON(path, &s); err != nil {
		t.Fatal(err)
	}
	if s.Service != "https://fleet.test" || s.HostID == "" || s.Good == nil {
		t.Fatalf("%+v", s)
	}
	moved := s
	moved.Service = was
	if err := writeJSON(path, moved); err != nil {
		t.Fatal(err)
	}
	return s
}

// The service in the settings moved to another address: until it answers,
// the machine is enrolled elsewhere and runs what it ran; once it knows the
// machine, the state is its, with all that it held.
func TestDomainMove(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		before := moved(t, w, "https://old.test")
		enrolled := len(w.raw(auditEnrolled))
		if service, enrolled, err := EnrolledWith(w.cfg); err != nil || !enrolled || service != "https://old.test" {
			t.Errorf("enrolled with %q %t %v", service, enrolled, err)
		}
		w.setOffline(true)
		w.start(0)
		time.Sleep(10 * time.Minute)
		o := w.agent.overview()
		if o.Enrolled || o.EnrolledElsewhere != "https://old.test" || o.HostID != before.HostID {
			t.Errorf("unanswered: %+v", o)
		}
		if g := w.agent.glanceFor(501); g.Connected || g.Reason != "Checking that the fleet knows this machine." || g.EnrolledElsewhere != "https://old.test" {
			t.Errorf("%+v", g)
		}
		if !w.runs("ep", "1") {
			t.Errorf("stopped what it ran")
		}
		w.setOffline(false)
		notify(w.agent.kick)
		w.until("the new address's state", 10*time.Minute, func() bool { return w.agent.store.get().Service == w.cfg.Service })
		s := w.agent.store.get()
		if s.HostID != before.HostID || s.Good == nil || s.Desired == nil || s.Applied != before.Applied {
			t.Errorf("after: %+v", s)
		}
		if o := w.agent.overview(); !o.Enrolled || o.EnrolledElsewhere != "" {
			t.Errorf("%+v", o)
		}
		if !w.runs("ep", "1") {
			t.Errorf("stopped what it ran")
		}
		if n := len(w.raw(auditEnrolled)); n != enrolled {
			t.Errorf("enrolled %d times, before %d", n, enrolled)
		}
	})
}

// A service in the settings that does not know the machine drops the
// state of the other, and the machine enrolls there as a new one.
func TestMoveToAnotherFleet(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		moved(t, w, "https://old.test")
		w.fleet = fleettest.New("https://fleet.test")
		w.start(0)
		w.until("dropped", 10*time.Minute, func() bool { return w.agent.store.get().HostID == "" })
		// It asked to be let in, and did not register itself there.
		if n := w.fleet.Requests("register"); n != 0 {
			t.Errorf("registered %d times", n)
		}
		s := w.agent.store.get()
		if s.Service != w.cfg.Service || s.Desired != nil || s.Good != nil || s.Applied != "" {
			t.Errorf("%+v", s)
		}
		if o := w.agent.overview(); o.Enrolled || o.EnrolledElsewhere != "" {
			t.Errorf("%+v", o)
		}
		if g := w.agent.glanceFor(501); g.Connected || g.State != GlanceNotConnected || g.Reason != "This machine is not connected to a fleet." {
			t.Errorf("%+v", g)
		}
		if _, enrolled, err := EnrolledWith(w.cfg); err != nil || enrolled {
			t.Errorf("enrolled %t %v", enrolled, err)
		}
		w.want(sample("1"))
		var done bool
		w.enroll(func(ev EnrollEvent) {
			if ev.Code != nil {
				time.AfterFunc(time.Minute, func() { _ = w.fleet.Decide(ev.Code.UserCode, true) })
			}
			done = done || ev.Done
		})
		if s := w.agent.store.get(); !done || s.HostID == "" || s.Service != w.cfg.Service {
			t.Fatalf("%t %+v", done, s)
		}
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

// A machine that waited for staff of another service, which the service in
// the settings does not know, is a new machine there.
func TestAwaitingAnotherFleet(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.fleet = fleettest.New("https://fleet.test")
		if err := writeJSON(filepath.Join(w.cfg.stateDir, "state.json"),
			State{Service: "https://old.test", Awaiting: &Awaiting{HostID: "h-old", Owner: "olive"}}); err != nil {
			t.Fatal(err)
		}
		w.setOffline(true)
		w.start(0)
		time.Sleep(10 * time.Minute)
		if s := w.agent.store.get(); s.Awaiting == nil || s.Service != "https://old.test" {
			t.Errorf("before an answer: %+v", s)
		}
		if g := w.agent.glanceFor(501); g.State != GlanceWaiting || g.WaitsAt != "https://old.test" {
			t.Errorf("before an answer: %+v", g)
		}
		w.setOffline(false)
		notify(w.agent.kick)
		w.until("dropped", 2*time.Hour, func() bool { s := w.agent.store.get(); return s.Awaiting == nil && s.Service == w.cfg.Service })
		if g := w.agent.glanceFor(501); g.State != GlanceNotConnected || g.Reason != "This machine is not connected to a fleet." {
			t.Errorf("%+v", g)
		}
	})
}

// A state from before states named their service is of the service in the
// settings.
func TestStateWithoutService(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		before := moved(t, w, "")
		if service, enrolled, err := EnrolledWith(w.cfg); err != nil || !enrolled || service != w.cfg.Service {
			t.Errorf("enrolled with %q %t %v", service, enrolled, err)
		}
		w.start(0)
		if s := w.agent.store.get(); s.Service != w.cfg.Service || s.HostID != before.HostID {
			t.Errorf("%+v", s)
		}
		if o := w.agent.overview(); !o.Enrolled {
			t.Errorf("%+v", o)
		}
	})
}

func TestWaitingAt(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{Service: "https://fleet.test", stateDir: dir}
	for _, c := range []struct {
		name string
		s    State
		at   string
	}{
		{"none", State{}, ""},
		{"here", State{Service: "https://fleet.test", Awaiting: &Awaiting{HostID: "h"}}, "https://fleet.test"},
		{"elsewhere", State{Service: "https://old.test", Awaiting: &Awaiting{HostID: "h"}}, "https://old.test"},
		{"unnamed", State{Awaiting: &Awaiting{HostID: "h"}}, "https://fleet.test"},
		{"turned down", State{Awaiting: &Awaiting{HostID: "h", Ended: api.HostRefused}}, ""},
		{"out of time", State{Awaiting: &Awaiting{HostID: "h", Until: time.Now().Add(-time.Minute)}}, ""},
		{"approved", State{Service: "https://fleet.test", HostID: "h"}, ""},
		{"removed", State{Revoked: true, Awaiting: &Awaiting{HostID: "h"}}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := writeJSON(filepath.Join(dir, "state.json"), c.s); err != nil {
				t.Fatal(err)
			}
			if at, err := WaitingAt(cfg); err != nil || at != c.at {
				t.Errorf("%q %v", at, err)
			}
		})
	}
}

func TestEnrolledWith(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{Service: "https://fleet.test", stateDir: dir}
	for _, c := range []struct {
		name     string
		s        State
		service  string
		enrolled bool
	}{
		{"none", State{}, "", false},
		{"waiting", State{Awaiting: &Awaiting{HostID: "h"}}, "", false},
		{"removed", State{Service: "https://old.test", Revoked: true}, "", false},
		{"here", State{Service: "https://fleet.test", HostID: "h"}, "https://fleet.test", true},
		{"elsewhere", State{Service: "https://old.test", HostID: "h"}, "https://old.test", true},
		{"unnamed", State{HostID: "h"}, "https://fleet.test", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if err := writeJSON(filepath.Join(dir, "state.json"), c.s); err != nil {
				t.Fatal(err)
			}
			if service, enrolled, err := EnrolledWith(cfg); err != nil || service != c.service || enrolled != c.enrolled {
				t.Errorf("%q %t %v", service, enrolled, err)
			}
		})
	}
	s := State{Service: "https://old.test", HostID: "h", Paused: true, MaxEpoch: 3, Failed: &Failed{Key: "k"}}
	if was := s.of("https://fleet.test"); was != "https://old.test" || s.HostID != "" || s.Failed != nil || !s.Paused || s.MaxEpoch != 3 {
		t.Errorf("%q %+v", was, s)
	}
	s = State{HostID: "h"}
	if was := s.of("https://fleet.test"); was != "" || s.HostID != "h" || s.Service != "https://fleet.test" {
		t.Errorf("%q %+v", was, s)
	}
	s = State{Service: "https://old.test", HostID: "h"}
	if s.enrolledWith("https://fleet.test") || !s.enrolledWith("https://old.test") || s.elsewhere("https://fleet.test") != "https://old.test" ||
		s.elsewhere("https://old.test") != "" {
		t.Errorf("%+v", s)
	}
}

// An enrollment that runs on its own says how it ended.
func TestConnectingEnds(t *testing.T) {
	for _, c := range []struct {
		name   string
		events []EnrollEvent
		err    error
		want   string
	}{
		{"stopped", nil, context.Canceled, "Stopped."},
		{"no code", nil, context.DeadlineExceeded, "The fleet gave no code in 30 minutes."},
		{"no code, trouble", []EnrollEvent{{Note: "cannot reach https://fleet.test: no such host. Trying again."}}, context.DeadlineExceeded,
			"The fleet gave no code in 30 minutes; it last answered: cannot reach https://fleet.test: no such host."},
		{"code", []EnrollEvent{{Code: &DeviceCode{UserCode: "BCDF"}}, {Note: "x. Trying again."}}, context.DeadlineExceeded,
			"The code was not approved in time."},
		{"waits for staff", []EnrollEvent{{Awaiting: &Approval{Owner: "o"}}}, context.DeadlineExceeded, ""},
		{"refused", []EnrollEvent{{Fail: "the request was turned down"}}, context.DeadlineExceeded, "The request was turned down."},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := &connecting{changed: make(chan struct{})}
			for _, ev := range c.events {
				k.add(ev)
			}
			k.end(c.err)
			if v := k.view(); v.Failed != c.want {
				t.Errorf("%q, want %q", v.Failed, c.want)
			}
		})
	}
}

// Only the user who follows an enrollment ends it from the screen.
func TestStopConnectingFor(t *testing.T) {
	newcomer(t, func(t *testing.T, w *world) {
		w.start(0)
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		w.agent.connectFor(ctx, 501, func(EnrollEvent) {})
		cancel()
		w.agent.stopConnectingFor(502)
		if c := w.agent.glanceFor(501).Connecting; c == nil || c.Code == "" || c.Failed != "" {
			t.Fatalf("another user stopped it: %+v", c)
		}
		w.agent.stopConnectingFor(501)
		if c := w.agent.glanceFor(501).Connecting; c == nil || c.Failed != "Stopped." {
			t.Errorf("%+v", c)
		}
	})
}

// The console socket takes a few connections at once, and closes those that
// say nothing.
func TestConsoleLimits(t *testing.T) {
	dir, err := os.MkdirTemp("", "console")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg := &Config{runDir: dir}
	ln, err := ListenConsole(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := consoleHandler(&fakeConsoleAgent{}, func() (int, error) { return os.Getuid(), nil })
	var admitted atomic.Bool
	server := serveConsole(ln, h, 2, 2*time.Second, func(uid int) bool { return admitted.Load() && uid == os.Getuid() })
	t.Cleanup(func() { _ = server.Close() })
	var d net.Dialer
	// Anybody but the user at the screen is closed at once, and takes no
	// place.
	for range 3 {
		c, err := d.DialContext(t.Context(), "unix", cfg.ConsoleSocket())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Errorf("not closed: %v", err)
		}
	}
	admitted.Store(true)
	quiet := make([]net.Conn, 2)
	for i := range quiet {
		if quiet[i], err = d.DialContext(t.Context(), "unix", cfg.ConsoleSocket()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = quiet[i].Close() })
	}
	status := func(timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://agent/status", nil)
		resp, err := consoleClient(cfg.ConsoleSocket()).Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}
	if err := status(300 * time.Millisecond); err == nil {
		t.Errorf("answered a third connection at once")
	}
	// Once the quiet ones are closed, it answers.
	if err := status(10 * time.Second); err != nil {
		t.Errorf("%v", err)
	}
	for _, c := range quiet {
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Errorf("a quiet connection is open")
		}
	}
}

// Probe tells a fleet that takes machines from an address that is not one.
func TestProbe(t *testing.T) {
	var meta atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m, _ := meta.Load().(map[string]string)
		if r.URL.Path != api.MetadataPath || m == nil {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(m)
	}))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	cfg := &Config{roots: roots}
	base := server.URL
	ok := map[string]string{"issuer": base, "token_endpoint": base + "/token", "device_authorization_endpoint": base + "/device"}
	meta.Store(ok)
	if err := Probe(t.Context(), cfg, base); err != nil {
		t.Errorf("%v", err)
	}
	for _, c := range []struct {
		name string
		meta map[string]string
		base string
		cfg  *Config
		want string
	}{
		{"not a fleet", nil, base, cfg, "Not Found"},
		{"no device codes", map[string]string{"issuer": base, "token_endpoint": base + "/token"}, base, cfg, "takes no new machines"},
		{"another issuer", map[string]string{"issuer": "https://elsewhere.test", "token_endpoint": base + "/token"}, base, cfg, "says that it is"},
		{"unknown certificate", ok, base, nil, "certificate"},
		{"nobody there", ok, "https://127.0.0.1:1", cfg, "cannot reach"},
	} {
		t.Run(c.name, func(t *testing.T) {
			meta.Store(c.meta)
			if c.meta == nil {
				meta.Store(map[string]string(nil))
			}
			if err := Probe(t.Context(), c.cfg, c.base); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v, want %q", err, c.want)
			}
		})
	}
}

// The service in the settings knows the machine as another host, and wants
// what the old state held: the old releases go, and what it wants runs.
func TestMoveToAnotherHostSameDesired(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		moved(t, w, "https://old.test")
		path := filepath.Join(w.cfg.stateDir, "state.json")
		var s State
		if err := readJSON(path, &s); err != nil {
			t.Fatal(err)
		}
		s.HostID = "h-old-other"
		if err := writeJSON(path, s); err != nil {
			t.Fatal(err)
		}
		w.start(0)
		w.until("the new service's state", 10*time.Minute, func() bool { return w.agent.store.get().Service == w.cfg.Service })
		time.Sleep(30 * time.Minute)
		if got := w.agent.store.get(); got.Desired == nil || got.HostID == "h-old-other" {
			t.Errorf("%+v", got)
		}
		if !w.runs("ep", "1") {
			t.Errorf("version 1 does not run 30 minutes after the move")
		}
	})
}

// A machine that waits for staff when the settings move to another address
// of the same service goes on waiting there, as the same host.
func TestAwaitingDomainMove(t *testing.T) {
	awaitingWorld(t, func(t *testing.T, w *world) {
		w.start(0)
		w.enrollFor(func(ev EnrollEvent) {
			if ev.Code != nil {
				_ = w.fleet.Decide(ev.Code.UserCode, true)
			}
			if ev.Awaiting != nil {
				w.stop()
			}
		})
		<-w.gone
		w.stop = nil
		path := filepath.Join(w.cfg.stateDir, "state.json")
		var s State
		if err := readJSON(path, &s); err != nil {
			t.Fatal(err)
		}
		if s.Awaiting == nil {
			t.Fatalf("%+v", s)
		}
		s.Service = "https://old.test"
		if err := writeJSON(path, s); err != nil {
			t.Fatal(err)
		}
		before := len(w.raw(auditAwaiting))
		w.start(0)
		w.until("the new address's state", 30*time.Minute, func() bool { return w.agent.store.get().Service == w.cfg.Service })
		time.Sleep(30 * time.Minute)
		got := w.agent.store.get()
		if got.Awaiting == nil || got.Awaiting.HostID != s.Awaiting.HostID || got.Awaiting.Owner != s.Awaiting.Owner {
			t.Errorf("%+v", got.Awaiting)
		}
		if n := len(w.raw(auditAwaiting)); n != before {
			t.Errorf("waits again: %d records, %d before", n, before)
		}
	})
}

// Staff of the old service turned the machine down: that is not kept for
// the service in the settings.
func TestRefusedByAnotherFleet(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		if err := writeJSON(filepath.Join(w.cfg.stateDir, "state.json"),
			State{Service: "https://old.test", Awaiting: &Awaiting{HostID: "h-old", Ended: api.HostRefused}}); err != nil {
			t.Fatal(err)
		}
		w.setOffline(true)
		w.start(0)
		if s := w.agent.store.get(); s.Awaiting != nil || s.Service != w.cfg.Service {
			t.Errorf("%+v", s)
		}
		if g := w.agent.glanceFor(501); g.Reason != "This machine is not connected to a fleet." {
			t.Errorf("%+v", g)
		}
	})
}

// Only the user logged in at the screen gets a place on the console socket.
func TestAtScreen(t *testing.T) {
	at := func(uid int, err error) func(int) bool { return atScreen(func() (int, error) { return uid, err }) }
	if !at(501, nil)(501) || at(501, nil)(502) || at(0, nil)(0) || at(-1, errors.New("none"))(-1) || at(501, errors.New("none"))(501) {
		t.Error("let in the wrong user")
	}
}
