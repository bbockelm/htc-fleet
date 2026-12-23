package agent

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/agent/dockerproxy"
)

// State is what must survive a restart. An older version of this program may
// read it after an update was taken back, so fields are only ever added, and
// keep their meaning.
type State struct {
	// Service is the fleet that HostID, Revoked and Awaiting are of. A state
	// without it is of the service in the settings when it is read. Once
	// the settings name another, the state stays as it is until that service
	// answers: it becomes the new service's if the service knows this
	// machine, and is dropped if it does not.
	Service string `json:"service,omitempty"`
	HostID  string `json:"host_id,omitempty"`
	Revoked bool   `json:"revoked,omitempty"`
	Paused  bool   `json:"paused,omitempty"`
	// ScreenPause is the user at the screen who paused, if the pause was
	// made there; zero if root made it. An older version drops it when it
	// writes the state, and the pause is then root's.
	ScreenPause int `json:"screen_pause,omitempty"`

	// MaxEpoch is the highest epoch of a release signed by one of the
	// machine's own keys that has run here. Before Epochs it was of any
	// release, and an older version of this program still applies it to
	// every release.
	MaxEpoch int `json:"max_epoch"`
	// Epochs are the highest epoch of each release name that has run here: a
	// release of that name with a lower one is refused. It is nil in a state
	// from before it, until openStore fills it in.
	Epochs map[string]int `json:"epochs"`

	// Desired is what the service last asked for, Good the last of those that
	// ran well. Both are verified again whenever they are read.
	Desired *api.Desired `json:"desired,omitempty"`
	Good    *api.Desired `json:"good,omitempty"`
	// Applied is the generation last put fully into effect.
	Applied string  `json:"applied,omitempty"`
	Trial   *Trial  `json:"trial,omitempty"`
	Failed  *Failed `json:"failed,omitempty"`

	// JobLabels are the labels of containers to clean up after components.
	JobLabels []string `json:"job_labels,omitempty"`
	// Pulled are the images that were not here before this program fetched them.
	Pulled []string `json:"pulled,omitempty"`
	// UpdateEpoch is the highest epoch of any update installed, and BadUpdate
	// the SHA-256 of a build that did not work here.
	UpdateEpoch int     `json:"update_epoch,omitempty"`
	BadUpdate   *Failed `json:"bad_update,omitempty"`
	// Updated is the last package of an update that a Mac installed itself.
	Updated *api.Updated `json:"updated,omitempty"`
	// Profiles are the AppArmor profiles loaded.
	Profiles []string `json:"profiles,omitempty"`
	// Awaiting is set while HostID is not: once the owner has accepted this
	// machine, while staff have yet to approve it, and afterwards if they did
	// not.
	Awaiting *Awaiting `json:"awaiting,omitempty"`
	// JobSockets are the policies of the Docker sockets of components with
	// docker_jobs, which are served again after a restart.
	JobSockets []JobSocket `json:"job_sockets,omitempty"`
}

// JobSocket is the policy of the Docker socket of a component, for its
// container made as Spec says.
type JobSocket struct {
	Component string              `json:"component"`
	Spec      string              `json:"spec"`
	Policy    *dockerproxy.Policy `json:"policy"`
}

// Awaiting is a machine that its owner accepted, and that waits for staff.
type Awaiting struct {
	HostID string    `json:"host_id"`
	Owner  string    `json:"owner,omitempty"` // who accepted it, once the service has said
	Until  time.Time `json:"until,omitzero"`  // when staff's time runs out, by this machine's clock
	// Ended is api.HostRefused or api.HostLapsed if staff did not approve it.
	Ended string `json:"ended,omitempty"`
}

// enrolledWith reports whether the machine is enrolled with service.
func (s *State) enrolledWith(service string) bool {
	return s.HostID != "" && !s.Revoked && s.Service == service
}

// elsewhere returns the service that the machine is enrolled with, if it is
// one other than service.
func (s *State) elsewhere(service string) string {
	if s.HostID == "" || s.Revoked || s.Service == service {
		return ""
	}
	return s.Service
}

// of makes the state that of service. What the machine was to another
// service is over: it returns that service, or "" if there was none.
func (s *State) of(service string) string {
	was := s.Service
	s.Service = service
	if was == "" || was == service {
		return ""
	}
	s.HostID, s.Revoked, s.Applied = "", false, ""
	s.Desired, s.Good, s.Trial, s.Failed, s.Awaiting = nil, nil, nil, nil, nil
	return was
}

// EnrolledWith reads the state that cfg names, without the agent, and
// returns the service that this machine is enrolled with, if it is. That
// service is empty if the state does not say and cfg names none.
func EnrolledWith(cfg *Config) (service string, enrolled bool, err error) {
	var s State
	if err := readJSON(filepath.Join(cfg.stateDir, "state.json"), &s); err != nil {
		return "", false, err
	}
	if s.HostID == "" || s.Revoked {
		return "", false, nil
	}
	if s.Service == "" {
		return cfg.Service, true, nil
	}
	return s.Service, true, nil
}

// WaitingAt reads the state that cfg names, without the agent, and returns
// the service whose staff this machine waits for, or "" if it waits for none.
func WaitingAt(cfg *Config) (string, error) {
	var s State
	if err := readJSON(filepath.Join(cfg.stateDir, "state.json"), &s); err != nil {
		return "", err
	}
	if s.Awaiting != nil && s.Awaiting.lapsed() {
		return "", nil // the agent ends the wait when it next runs
	}
	return s.waitsAt(cfg.Service), nil
}

// waitsAt returns the service whose staff the machine waits for, or "" if
// it waits for none. A state that names no service is of service.
func (s *State) waitsAt(service string) string {
	switch {
	case !s.waiting():
		return ""
	case s.Service != "":
		return s.Service
	}
	return service
}

// waiting reports whether the machine waits for staff.
func (s *State) waiting() bool {
	return s.HostID == "" && !s.Revoked && s.Awaiting != nil && s.Awaiting.Ended == ""
}

// waitingAs reports whether the machine waits for staff as host id.
func (s *State) waitingAs(id string) bool { return s.waiting() && s.Awaiting.HostID == id }

// notApproved reports whether staff did not approve the machine.
func (s *State) notApproved() bool {
	return s.HostID == "" && !s.Revoked && s.Awaiting != nil && s.Awaiting.Ended != ""
}

// lapsed reports whether staff's time to approve the machine has run out.
func (w *Awaiting) lapsed() bool { return !w.Until.IsZero() && !time.Now().Before(w.Until) }

// Trial is a switch to a new release that has begun and is not yet known to work.
type Trial struct {
	Key    string `json:"key"`
	Starts int    `json:"starts"` // times this program started during the trial
}

// Failed is a release that was given up on. It is not tried again until the
// service asks for something else or the owner says resume.
type Failed struct {
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// store keeps State on disk.
type store struct {
	path string
	mu   sync.Mutex
	s    State
}

func openStore(dir string) (*store, error) {
	st := &store{path: filepath.Join(dir, "state.json")}
	err := readJSON(st.path, &st.s)
	if st.s.Epochs == nil {
		st.s.Epochs = epochsBefore(&st.s)
	}
	return st, err
}

// epochsBefore are the Epochs of a state from before there were any: its
// MaxEpoch for the releases that it ran, the last that ran well and the one
// last put into effect.
func epochsBefore(s *State) map[string]int {
	out := map[string]int{}
	if s.MaxEpoch == 0 {
		return out
	}
	ran := []*api.Desired{s.Good}
	if s.Desired != nil && s.Applied == s.Desired.Generation {
		ran = append(ran, s.Desired)
	}
	for _, d := range ran {
		if d == nil || d.Release == nil {
			continue
		}
		// Only its name is read, to keep the protection that the machine
		// had; the release is verified when it is used.
		var r struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(d.Release.Payload, &r) == nil && r.Name != "" {
			out[r.Name] = s.MaxEpoch
		}
	}
	return out
}

// epochRan returns epochs with the epoch of a release of the name that ran.
// The map is never changed in place.
func epochRan(epochs map[string]int, name string, epoch int) map[string]int {
	out := maps.Clone(epochs)
	if out == nil {
		out = map[string]int{}
	}
	out[name] = max(out[name], epoch)
	return out
}

func (st *store) get() State {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.s
	s.JobLabels, s.Pulled, s.Profiles = slices.Clone(s.JobLabels), slices.Clone(s.Pulled), slices.Clone(s.Profiles)
	s.JobSockets = slices.Clone(s.JobSockets)
	return s
}

// update changes the state. The change holds in memory even if it cannot be
// written, so that a full disk does not keep the owner from pausing. What a
// pointer in State leads to is never changed, only replaced. f works on a
// copy, so that if it panics nothing changes.
func (st *store) update(f func(*State)) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.s
	s.JobLabels, s.Pulled, s.Profiles = slices.Clone(s.JobLabels), slices.Clone(s.Pulled), slices.Clone(s.Profiles)
	s.JobSockets = slices.Clone(s.JobSockets)
	f(&s)
	st.s = s
	return writeJSON(st.path, &st.s)
}

func addOnce(list []string, item string) []string {
	if slices.Contains(list, item) {
		return list
	}
	return append(slices.Clone(list), item)
}

// offline measures how long the service has been out of reach. It counts the
// time this program runs on a clock that cannot be set, and adds the time it
// was not running as the wall clock shows it. Setting the clock back or
// restarting gains at most the few minutes since the last save.
type offline struct {
	path  string
	clock func() time.Duration // never goes back

	mu    sync.Mutex
	used  time.Duration
	last  time.Duration // clock at the last tick
	saved time.Duration // clock at the last save
}

type offlineFile struct {
	UsedSeconds int64     `json:"used_seconds"`
	SavedAt     time.Time `json:"saved_at"`
}

func openOffline(dir string, clock func() time.Duration) (*offline, error) {
	o := &offline{path: filepath.Join(dir, "offline.json"), clock: clock, last: clock(), saved: clock()}
	var f offlineFile
	if err := readJSON(o.path, &f); err != nil {
		return nil, err
	}
	o.used = time.Duration(f.UsedSeconds) * time.Second
	if away := time.Since(f.SavedAt); !f.SavedAt.IsZero() && away > 0 {
		o.used += away
	}
	return o, o.save()
}

func (o *offline) save() error {
	o.saved = o.last
	return writeJSON(o.path, offlineFile{UsedSeconds: int64(o.used / time.Second), SavedAt: time.Now()})
}

// time returns how long the service has been out of reach.
func (o *offline) time() (time.Duration, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := o.clock()
	o.used += now - o.last
	o.last = now
	// In normal times the service answers every minute, which needs no saving.
	if age := now - o.saved; age >= 10*time.Minute || age >= time.Minute && o.used >= 2*time.Minute {
		return o.used, o.save()
	}
	return o.used, nil
}

// contact notes that the service answered.
func (o *offline) contact() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := o.clock()
	stale := o.used+now-o.last >= time.Minute || now-o.saved >= 10*time.Minute
	o.used, o.last = 0, now
	if stale {
		return o.save()
	}
	return nil
}
