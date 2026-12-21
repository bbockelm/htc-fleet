package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
)

// fakeConsoleAgent records what the console socket asks of the agent.
type fakeConsoleAgent struct {
	mu       sync.Mutex
	switched []string
	glanced  []int
}

func (f *fakeConsoleAgent) glanceFor(uid int) Glance {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.glanced = append(f.glanced, uid)
	return Glance{State: GlanceLending, Reason: "Ready for jobs.", Connected: true}
}

func (f *fakeConsoleAgent) setPaused(paused bool, who string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.switched = append(f.switched, strconv.FormatBool(paused)+" "+who)
	return nil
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
	server := ServeConsole(ln, consoleHandler(fake, func() (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return console, consoleErr
	}))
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
				for _, r := range [][2]string{{http.MethodGet, "/status"}, {http.MethodPost, "/pause"}, {http.MethodPost, "/resume"}} {
					if code, body := askConsole(t, c, r[0], r[1]); code != http.StatusForbidden || strings.Contains(body, "state") {
						t.Errorf("%s %s: %d %s", r[0], r[1], code, body)
					}
				}
				if after, glanced := fake.calls(); !slices.Equal(after, before) || !slices.Equal(glanced, glancedBefore) {
					t.Errorf("answered anyway: %q %v", after, glanced)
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
		{"paused", with(func(o *Overview) { o.Status.OwnerPaused = true; o.Activity = act(StateWorking, "") }), GlancePaused, "Paused by you.", true},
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
			g := glance(&c.o)
			if g.State != c.state || g.Reason != c.reason || g.Connected != c.connected {
				t.Errorf("%+v", g)
			}
			if (g.MachinePage == "https://fleet.test/machines/h-abc") != c.connected {
				t.Errorf("machine page %q", g.MachinePage)
			}
		})
	}
	o := with(func(o *Overview) { o.ServiceProblem = "connection refused" })
	if g := glance(&o); g.Note != "The fleet cannot be reached at the moment." || g.State != GlanceLending {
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
