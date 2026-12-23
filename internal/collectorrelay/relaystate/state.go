// Package relaystate is the state file of the collector relay, which says
// how forwarding a host's ads to the pool's collectors goes.
package relaystate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// StateFileKnob is the setting that names the state file. Default
// $(SPOOL)/collector_relay.json.
const StateFileKnob = "HTC_EP_COLLECTOR_RELAY_STATE_FILE"

// The families of ads.
const (
	FamilyMaster = "MASTER"
	FamilyStartd = "STARTD"
)

// State is what the relay says of its work, in its state file.
type State struct {
	// Started is when the relay started; Updated, when it last wrote the
	// file. It writes the file at least every Heartbeat.
	Started time.Time `json:"started"`
	Updated time.Time `json:"updated"`
	// Received is when the daemons of each family (FamilyMaster,
	// FamilyStartd) last sent the relay an ad.
	Received map[string]time.Time `json:"received,omitempty"`
	// Upstreams are the collectors that the relay forwards to.
	Upstreams []UpstreamState `json:"upstreams"`
}

// UpstreamState is how forwarding to one collector goes.
type UpstreamState struct {
	Address string `json:"address"`
	// Ads are by family. A family is missing until the relay has tried to
	// forward one of its ads.
	Ads map[string]AdState `json:"ads,omitempty"`
}

// AdState is how forwarding the ads of one family to one collector goes.
type AdState struct {
	LastAttempt time.Time `json:"last_attempt,omitzero"`
	LastSuccess time.Time `json:"last_success,omitzero"`
	// LastError is why the last attempt failed; empty if it did not.
	LastError string `json:"last_error,omitempty"`
	// Failures counts the attempts that failed since the last that did
	// not; FailingSince is when the first of them was.
	Failures     int       `json:"consecutive_failures"`
	FailingSince time.Time `json:"failing_since,omitzero"`
}

// MaxErrorText is the most of an error that the state keeps.
const MaxErrorText = 500

// maxStateSize is the largest state file that ReadState reads.
const maxStateSize = 1 << 20

// ReadState reads a state file. It reads a regular file only, not a link.
func ReadState(name string) (State, error) {
	var s State
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // the relay's state file, which the configuration names
	if err != nil {
		return s, err
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil {
		return s, err
	} else if !info.Mode().IsRegular() {
		return s, fmt.Errorf("%s is not a regular file", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxStateSize+1))
	if err != nil {
		return s, err
	}
	if len(data) > maxStateSize {
		return s, errors.New(name + " is too large")
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return State{}, fmt.Errorf("%s: %w", name, err)
	}
	return s, nil
}

// Write writes s to name in one step, readable by everybody whatever the
// umask: the file holds no secret.
func Write(name string, s State) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(name), filepath.Base(name)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	_, err = f.Write(append(data, '\n'))
	if err == nil {
		err = f.Chmod(0o644)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, name)
}

// RemoveTemps removes what Write leaves behind when it is stopped
// before the rename.
func RemoveTemps(name string, log *slog.Logger) {
	temps, _ := filepath.Glob(filepath.Join(filepath.Dir(name), globEscape(filepath.Base(name))+".*"))
	for _, t := range temps {
		if err := os.Remove(t); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warn("removing a stale state file failed", "file", t, "error", err)
		}
	}
}

// globEscape escapes what filepath.Match reads in s.
func globEscape(s string) string {
	var b strings.Builder
	for _, c := range s {
		if strings.ContainsRune(`*?[\`, c) {
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}
