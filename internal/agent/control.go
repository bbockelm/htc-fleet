package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/api"
)

// ControlSocket is where the owner's commands go. Only root can open it.
func (c *Config) ControlSocket() string { return filepath.Join(c.runDir, "control.sock") }

// Overview is what "htc-zygote status" shows.
type Overview struct {
	Service        string     `json:"service"`
	ServiceProblem string     `json:"service_problem,omitempty"`
	LastContact    *time.Time `json:"last_contact,omitempty"`
	// OfflineHours and OfflineLimitHours say how long the service has been out
	// of reach, and after how long everything stops.
	OfflineHours      float64 `json:"offline_hours"`
	OfflineLimitHours float64 `json:"offline_limit_hours,omitempty"`
	Enrolled          bool    `json:"enrolled"`
	Revoked           bool    `json:"revoked"`
	// EnrolledElsewhere is the service that the machine is enrolled with
	// while the settings name another that has yet to say that it knows the
	// machine.
	EnrolledElsewhere string `json:"enrolled_elsewhere,omitempty"`
	// ScreenPause is the user at the screen who paused the machine, if the
	// owner's pause was made there.
	ScreenPause int `json:"screen_pause,omitempty"`
	// Awaiting is set while staff have yet to approve the machine, and
	// afterwards if they did not.
	Awaiting *Awaiting `json:"awaiting,omitempty"`
	// WaitsAt is the service whose staff the machine waits for, if it
	// waits.
	WaitsAt       string `json:"waits_at,omitempty"`
	HostID        string `json:"host_id,omitempty"`
	Thumbprint    string `json:"thumbprint"`
	DockerProblem string `json:"docker_problem,omitempty"`
	Release       string `json:"release,omitempty"`
	Trial         bool   `json:"trial,omitempty"`
	Idle          string `json:"idle,omitempty"` // why nothing runs
	// AuditWaiting and LogsWaiting count what is kept here until the service
	// has it, and SendProblem says why it does not go there.
	AuditWaiting int64      `json:"audit_waiting"`
	LogsWaiting  int64      `json:"logs_waiting"`
	SendProblem  string     `json:"send_problem,omitempty"`
	Status       api.Status `json:"status"`
	// Settings say where each setting in effect came from: FromFile,
	// FromState or FromDefault. SettingsFile is the file, if there is one.
	Settings     map[string]string `json:"settings,omitempty"`
	SettingsFile string            `json:"settings_file,omitempty"`
	// AllowLacks says what allow in the settings file lacks of the built-in
	// policy, if it lacks anything.
	AllowLacks string `json:"allow_lacks,omitempty"`
	// Activity is what the machine does at the moment, if that is known.
	Activity *Activity `json:"activity,omitempty"`
	// ReleaseKeys are the keys that the machine trusts to sign releases.
	ReleaseKeys []ReleaseKey `json:"release_keys,omitempty"`
}

func (a *Agent) overview() Overview {
	s := a.store.get()
	away, _ := a.offline.time()
	a.mu.Lock()
	defer a.mu.Unlock()
	o := Overview{
		Service: a.cfg.Service, ServiceProblem: a.trouble, OfflineHours: away.Hours(), OfflineLimitHours: a.last.limit.Hours(),
		Enrolled: s.enrolledWith(a.cfg.Service), EnrolledElsewhere: s.elsewhere(a.cfg.Service), Revoked: s.Revoked, Awaiting: s.Awaiting, WaitsAt: s.waitsAt(a.cfg.Service), HostID: s.HostID, Thumbprint: a.fleet.thumbprint(),
		DockerProblem: a.last.docker, Trial: a.last.goal.trial, Idle: a.last.goal.why, Status: a.last.status,
		Settings: a.cfg.Origins(), SettingsFile: a.cfg.File(), AllowLacks: a.settings.AllowLacks,
	}
	o.AuditWaiting, o.LogsWaiting, o.SendProblem = a.sender.state()
	if s.Paused {
		o.ScreenPause = s.ScreenPause
	}
	o.ReleaseKeys = a.engine.keys.keys(a.cfg.origins[knobReleaseKeys], time.Now())
	if !a.contact.IsZero() {
		o.LastContact = &a.contact
	}
	if p := a.last.goal.plan; p != nil {
		o.Release = p.rel.Name + " " + p.rel.Version
	}
	if act := a.last.activity; act.State != "" || len(act.Reports) > 0 {
		o.Activity = &act
	}
	return o
}

// ListenControl opens the control socket.
func ListenControl(cfg *Config) (net.Listener, error) {
	path := cfg.ControlSocket()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	old := syscall.Umask(0o177)
	defer syscall.Umask(old)
	return net.Listen("unix", path) //nolint:noctx // nothing to wait for
}

// Control serves the owner's commands. Calling stop ends the program.
func (a *Agent) Control(stop func()) http.Handler {
	mux := http.NewServeMux()
	answer := func(w http.ResponseWriter, err error) {
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.overview())
	})
	mux.HandleFunc("POST /pause", func(w http.ResponseWriter, r *http.Request) { answer(w, a.setPaused(true, r.FormValue("by"))) })
	mux.HandleFunc("POST /resume", func(w http.ResponseWriter, r *http.Request) { answer(w, a.setPaused(false, r.FormValue("by"))) })
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, nil)
		stop()
	})
	mux.HandleFunc("POST /enroll", func(w http.ResponseWriter, r *http.Request) {
		enc := json.NewEncoder(w)
		flush := http.NewResponseController(w)
		a.stopConnecting() // one that runs on its own gives way
		a.enroll(r.Context(), func(ev EnrollEvent) {
			_ = enc.Encode(ev)
			_ = flush.Flush()
		})
	})
	mux.HandleFunc("POST /connect", func(w http.ResponseWriter, r *http.Request) {
		uid, err := strconv.Atoi(r.FormValue("for"))
		if err != nil || uid < 0 {
			http.Error(w, "for names no user", http.StatusBadRequest)
			return
		}
		enc := json.NewEncoder(w)
		flush := http.NewResponseController(w)
		a.connectFor(r.Context(), uid, func(ev EnrollEvent) {
			_ = enc.Encode(ev)
			_ = flush.Flush()
		})
	})
	return mux
}

// enroll runs while the person at the terminal waits for it.
func (a *Agent) enroll(ctx context.Context, show func(EnrollEvent)) {
	if !a.enrolled.TryLock() {
		show(EnrollEvent{Fail: "this machine is already being enrolled from another terminal"})
		return
	}
	defer a.enrolled.Unlock()
	err := a.fleet.enroll(ctx, a.cfg.describe(describeMachine()), show)
	waits, id := a.fleet.waitsForStaff()
	switch {
	case ctx.Err() != nil:
	case errorCode(err) == errDenied:
		show(EnrollEvent{Fail: "the request was turned down"})
	case isRevoked(err):
		a.refusedBy(err)
		show(EnrollEvent{Fail: "the service has removed this machine; ask the people who run it"})
	case err != nil:
		show(EnrollEvent{Fail: err.Error()})
	case waits:
		a.startWaiting(id)
		a.watchStaff(ctx, show)
	default:
		a.accept(nil, true) // the service let it in
		notify(a.kick)
		notify(a.changed)
		show(EnrollEvent{Done: true})
	}
}

// watchStaff shows what becomes of a machine that waits for staff, which
// the sync loop learns, until it is over.
func (a *Agent) watchStaff(ctx context.Context, show func(EnrollEvent)) {
	told := false
	for {
		updated := a.whenUpdated()
		s := a.store.get()
		w := s.Awaiting
		waits, _ := a.fleet.waitsForStaff()
		switch {
		case s.HostID != "" && !s.Revoked && !waits:
			show(EnrollEvent{Done: true})
			return
		case s.Revoked:
			show(EnrollEvent{Fail: "the service has removed this machine; ask the people who run it"})
			return
		case w == nil:
			show(EnrollEvent{Fail: "this machine no longer waits for staff. To ask again: sudo htc-zygote enroll"})
			return
		case w.Ended == api.HostRefused:
			show(EnrollEvent{Fail: "staff turned this machine down"})
			return
		case w.Ended == api.HostLapsed:
			show(EnrollEvent{Fail: "staff did not approve this machine in time. To ask again: sudo htc-zygote enroll"})
			return
		case !told && w.Owner != "":
			told = true
			show(EnrollEvent{Awaiting: &Approval{Owner: w.Owner, Until: w.Until}})
		}
		select {
		case <-updated:
		case <-ctx.Done():
			return
		}
	}
}

// Dial connects to the control socket of a running agent.
func Dial(cfg *Config) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", cfg.ControlSocket())
		},
	}}
}

// NotRunning reports whether a command failed because no agent listens.
func NotRunning(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT)
}
