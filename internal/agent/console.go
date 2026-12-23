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

	"github.com/htcondor/htc-fleet/api"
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
	return serveConsole(ln, h, consoleConns, 10*time.Second, atScreen(ConsoleUser))
}

// atScreen reports whether uid is the user that consoleUser names.
func atScreen(consoleUser func() (int, error)) func(uid int) bool {
	return func(uid int) bool {
		at, err := consoleUser()
		return err == nil && at > 0 && uid == at
	}
}

// consoleConns is how many connections the console socket takes at once.
const consoleConns = 16

// serveConsole answers at most conns connections at once, from users that
// admit lets in, and closes each that is quiet for limit. A connection from
// anybody else is closed at once.
func serveConsole(ln net.Listener, h http.Handler, conns int, limit time.Duration, admit func(uid int) bool) *http.Server {
	server := &http.Server{Handler: h, ReadHeaderTimeout: limit, ReadTimeout: limit, WriteTimeout: limit, IdleTimeout: limit,
		ConnContext: withPeer}
	go func() {
		_ = server.Serve(&limitedListener{Listener: ln, admit: admit, slots: make(chan struct{}, conns), closed: make(chan struct{})})
	}()
	return server
}

// limitedListener holds at most cap(slots) connections open at once, from
// the users that admit lets in.
type limitedListener struct {
	net.Listener
	admit  func(uid int) bool
	slots  chan struct{}
	closed chan struct{}
	once   sync.Once
}

func (l *limitedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		uid := connPeer(c)
		if !l.admit(uid) {
			_ = c.Close()
			continue
		}
		select {
		case l.slots <- struct{}{}:
		case <-l.closed:
			_ = c.Close()
			return nil, net.ErrClosed
		}
		return &limitedConn{Conn: c, uid: uid, release: func() { <-l.slots }}, nil
	}
}

func (l *limitedListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.Listener.Close()
}

type limitedConn struct {
	net.Conn
	uid     int // at the other end
	once    sync.Once
	release func()
}

func (c *limitedConn) Close() error {
	c.once.Do(c.release)
	return c.Conn.Close()
}

type peerKey struct{}

// withPeer notes who is at the other end of a connection: their user ID, or
// -1 if that cannot be told.
func withPeer(ctx context.Context, c net.Conn) context.Context {
	if lc, ok := c.(*limitedConn); ok {
		return context.WithValue(ctx, peerKey{}, lc.uid)
	}
	return context.WithValue(ctx, peerKey{}, connPeer(c))
}

// connPeer is the user ID at the other end of c, or -1 if that cannot be
// told.
func connPeer(c net.Conn) int {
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
	return uid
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
	pauseFromScreen(paused bool, uid int) error
	stopConnectingFor(uid int)
}

// Console serves the console socket: status, pause and resume, and the end
// of an enrollment that the user follows, and nothing else.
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
			switch err := a.pauseFromScreen(paused, peerOf(r.Context())); {
			case errors.Is(err, errPausedByRoot):
				http.Error(w, err.Error(), http.StatusForbidden)
			case err != nil:
				http.Error(w, err.Error(), http.StatusInternalServerError)
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		}
	}
	mux.HandleFunc("POST /pause", switchTo(true))
	mux.HandleFunc("POST /resume", switchTo(false))
	mux.HandleFunc("POST /stop-connecting", func(w http.ResponseWriter, r *http.Request) {
		a.stopConnectingFor(peerOf(r.Context()))
		w.WriteHeader(http.StatusNoContent)
	})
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
	// EnrolledElsewhere is the service that the machine is connected to
	// while Service has yet to say that it knows the machine.
	EnrolledElsewhere string `json:"enrolled_elsewhere,omitempty"`
	// WaitsAt is the service whose staff the machine waits for, if it
	// waits.
	WaitsAt string `json:"waits_at,omitempty"`
	// PausedBy says who made the owner's pause, if there is one:
	// PausedByYou, PausedByOther or PausedByAdministrator.
	PausedBy string `json:"paused_by,omitempty"`
	// Connecting is the enrollment that root started for this user, if
	// there is one.
	Connecting *Connecting `json:"connecting,omitempty"`
}

// Who made the owner's pause, as a Glance says.
const (
	PausedByYou           = "you"
	PausedByOther         = "another-user" // at the screen
	PausedByAdministrator = "administrator"
)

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

// glance makes an Overview plain, for uid at the screen.
func glance(o *Overview, uid int) Glance {
	g := Glance{Service: o.Service, Connected: o.Enrolled && !o.Revoked, EnrolledElsewhere: o.EnrolledElsewhere, WaitsAt: o.WaitsAt}
	if g.Connected && o.HostID != "" && strings.HasPrefix(o.Service, "https://") {
		g.MachinePage = strings.TrimRight(o.Service, "/") + "/machines/" + o.HostID
	}
	set := func(state, reason string) { g.State, g.Reason = state, sentence(reason) }
	act := o.Activity
	switch {
	case o.Revoked:
		set(GlanceNotWorking, "the fleet has removed this machine")
	case o.EnrolledElsewhere != "":
		set(GlanceNotConnected, "checking that the fleet knows this machine")
	case !o.Enrolled && o.Awaiting != nil && o.Awaiting.Ended == api.HostRefused:
		set(GlanceNotConnected, "staff turned this machine down")
	case !o.Enrolled && o.Awaiting != nil && o.Awaiting.Ended == api.HostLapsed:
		set(GlanceNotConnected, "staff did not approve this machine in time")
	case !o.Enrolled && o.Awaiting != nil:
		set(GlanceWaiting, "waiting for staff to approve this machine")
	case !o.Enrolled:
		set(GlanceNotConnected, "this machine is not connected to a fleet")
	case o.Status.OwnerPaused:
		g.PausedBy = pausedBy(o.ScreenPause, uid)
		set(GlancePaused, map[string]string{PausedByAdministrator: "paused by an administrator", PausedByYou: "paused by you",
			PausedByOther: "paused by another user of this machine"}[g.PausedBy])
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

// pausedBy says who made the owner's pause for uid at the screen: root if
// screenPause is zero, or the user at the screen who made it.
func pausedBy(screenPause, uid int) string {
	switch screenPause {
	case 0:
		return PausedByAdministrator
	case uid:
		return PausedByYou
	}
	return PausedByOther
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
	coded   bool      // a code was shown
	trouble string    // the last error that the enrollment tried again after
	ended   bool
	changed chan struct{} // closed and replaced at each event
	cancel  context.CancelFunc
	done    chan struct{}
}

// stopConnecting ends the enrollment that runs on its own, if there is one,
// and waits for it.
func (a *Agent) stopConnecting() {
	a.connectMu.Lock()
	defer a.connectMu.Unlock()
	a.stopConnectingFor(-1)
}

// stopConnectingFor ends the enrollment that runs on its own if uid follows
// it, or whoever does if uid is -1, and waits for it. connectMu is held, or
// is taken here when uid is not -1.
func (a *Agent) stopConnectingFor(uid int) {
	if uid >= 0 {
		a.connectMu.Lock()
		defer a.connectMu.Unlock()
	}
	a.mu.Lock()
	c := a.connecting
	a.mu.Unlock()
	if c != nil && (uid < 0 || c.uid == uid) {
		c.cancel()
		<-c.done
	}
}

// startConnecting starts an enrollment that runs on its own, which uid may
// see on the console socket.
func (a *Agent) startConnecting(uid int) *connecting {
	a.connectMu.Lock()
	defer a.connectMu.Unlock()
	a.stopConnectingFor(-1)
	ctx, cancel := context.WithTimeout(context.Background(), connectTime)
	c := &connecting{uid: uid, changed: make(chan struct{}), cancel: cancel, done: make(chan struct{})}
	a.mu.Lock()
	a.connecting = c
	a.mu.Unlock()
	go func() {
		defer close(c.done)
		defer cancel()
		a.enroll(ctx, c.add)
		c.end(ctx.Err())
	}()
	return c
}

func minutes(d time.Duration) string { return strconv.Itoa(int(d/time.Minute)) + " minutes" }

// end notes that the enrollment is over, as ctxErr says, unless it said so.
func (c *connecting) end(ctxErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.ended, c.waits:
	case errors.Is(ctxErr, context.DeadlineExceeded) && c.coded:
		c.events = append(c.events, EnrollEvent{Fail: "the code was not approved in time"})
	case errors.Is(ctxErr, context.DeadlineExceeded) && c.trouble != "":
		c.events = append(c.events, EnrollEvent{Fail: "the fleet gave no code in " + minutes(connectTime) + "; it last answered: " + c.trouble})
	case errors.Is(ctxErr, context.DeadlineExceeded):
		c.events = append(c.events, EnrollEvent{Fail: "the fleet gave no code in " + minutes(connectTime)})
	default:
		c.events = append(c.events, EnrollEvent{Fail: "stopped"})
	}
	c.ended = true
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *connecting) add(ev EnrollEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
	if ev.Code != nil {
		c.expires = time.Now().Add(time.Duration(ev.Code.ExpiresIn) * time.Second)
		c.coded = true
	}
	if t, ok := strings.CutSuffix(ev.Note, ". Trying again."); ok {
		c.trouble = t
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
	g := glance(&o, uid)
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
