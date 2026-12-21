package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/bbockelm/htc-fleet/api"
)

// ConsoleSocket is where the person at the screen asks how the machine is,
// and pauses or resumes it, without being root. Anybody may open it; only
// the user logged in at the console is answered.
func (c *Config) ConsoleSocket() string { return filepath.Join(c.runDir, "console.sock") }

// ListenConsole opens the console socket.
func ListenConsole(cfg *Config) (net.Listener, error) {
	path := cfg.ConsoleSocket()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	ln, err := net.Listen("unix", path) //nolint:noctx // nothing to wait for
	if err != nil {
		return nil, err
	}
	// Writable by all, to connect; whoever connects is checked.
	if err := os.Chmod(path, 0o666); err != nil { //nolint:gosec // see above
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

// ServeConsole answers on the console socket until the listener closes.
func ServeConsole(ln net.Listener, h http.Handler) *http.Server {
	server := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ConnContext: withPeer}
	go func() { _ = server.Serve(ln) }()
	return server
}

type peerKey struct{}

// withPeer notes who is at the other end of a connection: their user ID, or
// -1 if that cannot be told.
func withPeer(ctx context.Context, c net.Conn) context.Context {
	uid := -1
	if uc, ok := c.(*net.UnixConn); ok {
		if raw, err := uc.SyscallConn(); err == nil {
			_ = raw.Control(func(fd uintptr) {
				if n, err := peerUID(int(fd)); err == nil {
					uid = n
				}
			})
		}
	}
	return context.WithValue(ctx, peerKey{}, uid)
}

func peerOf(ctx context.Context) int {
	if uid, ok := ctx.Value(peerKey{}).(int); ok {
		return uid
	}
	return -1
}

// consoleAgent is what the console socket reaches of the agent.
type consoleAgent interface {
	glanceFor(uid int) Glance
	setPaused(paused bool, who string) error
}

// Console serves the console socket: status, pause and resume, and nothing
// else.
func (a *Agent) Console() http.Handler { return consoleHandler(a, ConsoleUser) }

// consoleHandler answers only the user that consoleUser names, and records
// them as who paused or resumed, as "htc-zygote pause" does.
func consoleHandler(a consoleAgent, consoleUser func() (int, error)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.glanceFor(peerOf(r.Context())))
	})
	switchTo := func(paused bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if err := a.setPaused(paused, "uid:"+strconv.Itoa(peerOf(r.Context()))); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}
	}
	mux.HandleFunc("POST /pause", switchTo(true))
	mux.HandleFunc("POST /resume", switchTo(false))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := peerOf(r.Context())
		at, err := consoleUser()
		switch {
		case uid < 0:
			http.Error(w, "who is asking cannot be told", http.StatusForbidden)
		case err != nil || at <= 0:
			http.Error(w, "nobody is logged in at this machine's screen", http.StatusForbidden)
		case uid != at:
			http.Error(w, "only the person logged in at this machine's screen may ask", http.StatusForbidden)
		default:
			mux.ServeHTTP(w, r)
		}
	})
}

// The states of a Glance.
const (
	GlanceLending      = "lending"
	GlancePaused       = "paused"
	GlanceNotWorking   = "not-working"
	GlanceNotConnected = "not-connected"
	GlanceWaiting      = "waiting" // for staff to approve the machine
)

// Glance is how the machine stands, in a few plain words, for the person at
// the screen.
type Glance struct {
	Service     string `json:"service,omitempty"`
	Connected   bool   `json:"connected"`
	State       string `json:"state"`
	Reason      string `json:"reason"`
	Note        string `json:"note,omitempty"` // something wrong that does not stop the work
	MachinePage string `json:"machine_page,omitempty"`
	// Connecting is the enrollment that root started for this user, if
	// there is one.
	Connecting *Connecting `json:"connecting,omitempty"`
}

// Connecting is where an enrollment that runs on its own stands.
type Connecting struct {
	Code    string    `json:"code,omitempty"`
	Link    string    `json:"link,omitempty"` // where to enter the code
	Expires time.Time `json:"expires,omitzero"`
	// AcceptedBy is set once the owner accepted the machine and staff have
	// to approve it.
	AcceptedBy string `json:"accepted_by,omitempty"`
	Note       string `json:"note,omitempty"`
	Failed     string `json:"failed,omitempty"`
	Done       bool   `json:"done,omitempty"`
}

// glance makes an Overview plain.
func glance(o *Overview) Glance {
	g := Glance{Service: o.Service, Connected: o.Enrolled && !o.Revoked}
	if g.Connected && o.HostID != "" && strings.HasPrefix(o.Service, "https://") {
		g.MachinePage = strings.TrimRight(o.Service, "/") + "/machines/" + o.HostID
	}
	set := func(state, reason string) { g.State, g.Reason = state, sentence(reason) }
	act := o.Activity
	switch {
	case o.Revoked:
		set(GlanceNotWorking, "the fleet has removed this machine")
	case !o.Enrolled && o.Awaiting != nil && o.Awaiting.Ended == api.HostRefused:
		set(GlanceNotConnected, "staff turned this machine down")
	case !o.Enrolled && o.Awaiting != nil && o.Awaiting.Ended == api.HostLapsed:
		set(GlanceNotConnected, "staff did not approve this machine in time")
	case !o.Enrolled && o.Awaiting != nil:
		set(GlanceWaiting, "waiting for staff to approve this machine")
	case !o.Enrolled:
		set(GlanceNotConnected, "this machine is not connected to a fleet")
	case o.Status.OwnerPaused:
		set(GlancePaused, "paused by you")
	case o.DockerProblem != "":
		set(GlanceNotWorking, "the programs that run jobs cannot be started")
	case o.Idle != "":
		set(GlanceNotWorking, o.Idle)
	case act == nil:
		set(GlanceLending, "starting")
	case act.State == StateProblem:
		set(GlanceNotWorking, act.Why)
	case act.State == StatePaused:
		set(GlancePaused, act.Why)
	case act.State == StateWorking:
		set(GlanceLending, "running jobs for others")
	case act.State == StateReady:
		set(GlanceLending, "ready for jobs")
	default:
		set(GlanceLending, act.Why)
	}
	if g.Reason == "" {
		g.Reason = sentence(map[string]string{GlanceLending: "lending", GlancePaused: "paused", GlanceNotWorking: "not working"}[g.State])
	}
	if g.Connected && o.ServiceProblem != "" {
		g.Note = sentence("the fleet cannot be reached at the moment")
	}
	return g
}

// sentence makes words from the agent a sentence about a Mac's owner.
func sentence(s string) string {
	s = strings.TrimSuffix(strings.TrimSpace(s), ".")
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "the owner is", "you are")
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	return string(r) + "."
}

// connectTime bounds an enrollment that runs on its own. The machine goes on
// waiting for staff after it.
const connectTime = 30 * time.Minute

// connecting is the enrollment that runs on its own, which root starts for the
// person at the screen.
type connecting struct {
	mu      sync.Mutex
	uid     int // who may see it
	events  []EnrollEvent
	expires time.Time // of the last code
	waits   bool      // for staff, who approve or refuse the machine without it
	ended   bool
	changed chan struct{} // closed and replaced at each event
	cancel  context.CancelFunc
	done    chan struct{}
}

// stopConnecting ends the enrollment that runs on its own, if there is one,
// and waits for it.
func (a *Agent) stopConnecting() {
	a.mu.Lock()
	c := a.connecting
	a.mu.Unlock()
	if c != nil {
		c.cancel()
		<-c.done
	}
}

// startConnecting starts an enrollment that runs on its own, which uid may
// see on the console socket.
func (a *Agent) startConnecting(uid int) *connecting {
	a.stopConnecting()
	ctx, cancel := context.WithTimeout(context.Background(), connectTime)
	c := &connecting{uid: uid, changed: make(chan struct{}), cancel: cancel, done: make(chan struct{})}
	a.mu.Lock()
	a.connecting = c
	a.mu.Unlock()
	go func() {
		defer close(c.done)
		defer cancel()
		a.enroll(ctx, c.add)
		c.mu.Lock()
		defer c.mu.Unlock()
		switch {
		case c.ended, c.waits:
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			c.events = append(c.events, EnrollEvent{Fail: "the code was not approved in time"})
		default:
			c.events = append(c.events, EnrollEvent{Fail: "stopped"})
		}
		c.ended = true
		close(c.changed)
		c.changed = make(chan struct{})
	}()
	return c
}

func (c *connecting) add(ev EnrollEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
	if ev.Code != nil {
		c.expires = time.Now().Add(time.Duration(ev.Code.ExpiresIn) * time.Second)
	}
	c.waits = c.waits || ev.Awaiting != nil
	if ev.Done || ev.Fail != "" {
		c.ended = true
	}
	close(c.changed)
	c.changed = make(chan struct{})
}

// since returns the events after the first n, whether it is over, and a
// channel that is closed at the next event.
func (c *connecting) since(n int) ([]EnrollEvent, bool, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]EnrollEvent(nil), c.events[min(n, len(c.events)):]...), c.ended, c.changed
}

// view is what the person at the screen sees of it.
func (c *connecting) view() *Connecting {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := &Connecting{}
	for _, ev := range c.events {
		switch {
		case ev.Code != nil:
			v.Code, v.Link, v.Expires = ev.Code.UserCode, cmp.Or(ev.Code.VerificationURIComplete, ev.Code.VerificationURI), c.expires
			v.Failed, v.Note = "", ""
		case ev.Awaiting != nil:
			v.AcceptedBy, v.Code, v.Link, v.Expires = cmp.Or(ev.Awaiting.Owner, "you"), "", "", time.Time{}
		case ev.Note != "":
			v.Note = ev.Note
		case ev.Fail != "":
			v.Failed = sentence(ev.Fail)
		case ev.Done:
			v.Done = true
		}
	}
	return v
}

// glanceFor is the Glance that uid sees.
func (a *Agent) glanceFor(uid int) Glance {
	o := a.overview()
	g := glance(&o)
	a.mu.Lock()
	c := a.connecting
	a.mu.Unlock()
	if c != nil && c.uid == uid && uid >= 0 {
		g.Connecting = c.view()
	}
	return g
}

// connectFor starts an enrollment on its own for uid, and shows its events
// until a code is there or it is over.
func (a *Agent) connectFor(ctx context.Context, uid int, show func(EnrollEvent)) {
	c := a.startConnecting(uid)
	n := 0
	for {
		events, ended, changed := c.since(n)
		n += len(events)
		for _, ev := range events {
			show(ev)
			if ev.Code != nil || ev.Awaiting != nil {
				return // it goes on without whoever started it
			}
		}
		if ended {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
}
