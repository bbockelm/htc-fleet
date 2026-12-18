package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/fleetrepo"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/release"
)

// assignment is what a host's profile and values come to.
type assignment struct {
	Profile *fleetrepo.Profile
	Release *fleetrepo.Release
	// Values are the profile's with the host's own over them.
	Values map[string]string
	// Unused are values that an owner set for variables that the profile no
	// longer leaves to owners. They have no effect.
	Unused []string
	// Problems keep the release from running here.
	Problems []fleetrepo.Problem
	// ProfileGone is set if the profile is not in the configuration.
	ProfileGone bool
}

// ok reports whether the assignment can be sent to the host.
func (a *assignment) ok() bool { return !a.ProfileGone && len(a.Problems) == 0 }

// why says what is wrong, in one sentence.
func (a *assignment) why() string {
	if a.ProfileGone {
		return "its profile no longer exists"
	}
	parts := make([]string, len(a.Problems))
	for i, p := range a.Problems {
		parts[i] = p.Error()
	}
	return strings.Join(parts, "; ")
}

// assign applies a profile to a host's values.
func assign(snap *fleetrepo.Snapshot, profile string, own map[string]store.Value) *assignment {
	a := &assignment{Values: map[string]string{}}
	if profile == "" {
		return a
	}
	a.Profile = snap.Profiles[profile]
	if a.Profile == nil {
		a.ProfileGone = true
		return a
	}
	a.Release = snap.Releases[a.Profile.Release]
	maps.Copy(a.Values, a.Profile.Values)
	for _, name := range slices.Sorted(maps.Keys(own)) {
		v := own[name]
		if !v.ByStaff && !slices.Contains(a.Profile.OwnerMaySet, name) {
			a.Unused = append(a.Unused, name)
			continue
		}
		a.Values[name] = v.Value
	}
	a.Problems = fleetrepo.Problems(a.Release.Release, a.Values)
	return a
}

// desired is the assignment as the host receives it.
func (a *assignment) desired(suspended bool, update *release.Envelope) *api.Desired {
	d := &api.Desired{Suspended: suspended, Update: update}
	if a.Release != nil {
		d.Release = a.Release.Envelope
		if len(a.Values) > 0 {
			d.Values = a.Values
		}
	}
	d.Generation = Generation(d)
	return d
}

// Generation is what identifies a desired state: a hash of everything else
// in d.
func Generation(d *api.Desired) string {
	c := *d
	c.Generation = ""
	b, err := json.Marshal(c) // maps are written in order
	if err != nil {
		panic(err) // only strings and bytes
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// errUnavailable means the service cannot say now what a host should run. The
// host carries on with what it has.
var errUnavailable = errors.New("no usable configuration")

// desiredFor returns what a host should run, and the commit in force. If its
// assignment has a problem, that is what it was last told, so that a mistake
// does not stop it.
func (s *Server) desiredFor(ctx context.Context, h *store.Host) (*api.Desired, string, error) {
	snap := s.snapshot()
	if snap == nil {
		return nil, "", errUnavailable
	}
	if a := assign(snap, h.Profile, h.Values); a.ok() {
		return a.desired(h.Suspended, s.offer(h)), snap.Commit, nil
	}
	last, err := s.store.LastDesired(ctx, h.ID)
	if err != nil {
		return nil, "", err
	}
	if last == nil {
		last = &api.Desired{}
	}
	if last.Release != nil {
		if _, err := release.Open(last.Release, s.cfg.Keys()); err != nil {
			return nil, "", fmt.Errorf("%w: the release that %s last ran: %w", errUnavailable, h.ID, err)
		}
	}
	last.Suspended, last.Update = h.Suspended, s.offer(h)
	last.Generation = Generation(last)
	return last, snap.Commit, nil
}

// impact is how a new snapshot would change one host.
type impact struct {
	Host    *store.Host
	From    string // release names
	To      string
	Changed bool
	Problem string // why it would keep its previous configuration
}

// impacts compares two snapshots over the active hosts. old may be nil.
func impacts(old, next *fleetrepo.Snapshot, hosts []*store.Host) (out []impact) {
	for _, h := range hosts {
		if h.State != store.StateActive {
			continue
		}
		i := impact{Host: h}
		var before string
		if old != nil {
			a := assign(old, h.Profile, h.Values)
			i.From = a.releaseName()
			if a.ok() {
				before = a.desired(false, nil).Generation
			}
		}
		a := assign(next, h.Profile, h.Values)
		i.To = a.releaseName()
		if a.ok() {
			i.Changed = a.desired(false, nil).Generation != before
		} else {
			i.Problem = a.why()
		}
		if i.Changed || i.Problem != "" {
			out = append(out, i)
		}
	}
	return out
}

func (a *assignment) releaseName() string {
	if a.Release == nil {
		return "nothing"
	}
	return a.Release.Name + " " + a.Release.Version
}
