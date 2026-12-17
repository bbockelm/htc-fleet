// Package fleetrepo reads releases and profiles from a git repository.
//
//	releases/*.json   signed release.Envelope files
//	profiles/*.json   Profile files; the file's name is the profile's
//	fleet.json        Fleet, optional
//
// A commit is taken whole or not at all.
package fleetrepo

import (
	"bytes"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/release"
)

// Profile says what a group of hosts runs.
type Profile struct {
	Description string            `json:"description"`
	Release     string            `json:"release"` // "name/version"
	Values      map[string]string `json:"values,omitempty"`
	// OwnerMaySet are the variables that a host's owner may set for it.
	OwnerMaySet []string `json:"owner_may_set,omitempty"`
}

// Fleet holds the settings that are for the whole fleet.
type Fleet struct {
	// DefaultProfile is the profile of a new host. It must be a profile of
	// the same commit.
	DefaultProfile string  `json:"default_profile,omitempty"`
	Updates        Updates `json:"updates"`
}

// Updates says how hosts are offered newer builds of htc-zygote.
type Updates struct {
	Offer bool `json:"offer"` // true if not given
	// OnlyProfiles limits the offer to the hosts with these profiles.
	OnlyProfiles []string `json:"only_profiles,omitempty"`
	// Spread is how long it takes to offer an update to every host.
	Spread config.Duration `json:"spread"`
	// StopAfter is how many hosts may fail to install an update before it is
	// no longer offered.
	StopAfter int `json:"stop_after"`
}

// Limits of Updates.Spread, and the defaults.
const (
	minSpread        = time.Hour
	maxSpread        = 30 * 24 * time.Hour
	defaultSpread    = 24 * time.Hour
	defaultStopAfter = 3
)

func defaultFleet() Fleet {
	return Fleet{Updates: Updates{Offer: true, Spread: config.Duration(defaultSpread), StopAfter: defaultStopAfter}}
}

// For reports whether hosts with a profile are offered updates.
func (u *Updates) For(profile string) bool {
	return u.Offer && (len(u.OnlyProfiles) == 0 || slices.Contains(u.OnlyProfiles, profile))
}

func (f *Fleet) check(profiles map[string]*Profile) error {
	var errs []error
	if f.DefaultProfile != "" && profiles[f.DefaultProfile] == nil {
		errs = append(errs, fmt.Errorf("default_profile names %q, which is not a good profile of this commit", f.DefaultProfile))
	}
	u := f.Updates
	if u.OnlyProfiles != nil && len(u.OnlyProfiles) == 0 {
		errs = append(errs, errors.New("updates.only_profiles is empty; leave it out to offer updates to every machine, or set updates.offer to false"))
	}
	for _, p := range u.OnlyProfiles {
		if profiles[p] == nil {
			errs = append(errs, fmt.Errorf("updates.only_profiles names %q, which is not a good profile of this commit", p))
		}
	}
	if d := u.Spread.D(); d < minSpread || d > maxSpread {
		errs = append(errs, fmt.Errorf("updates.spread must be between %v and %v", minSpread, maxSpread))
	}
	if u.StopAfter < 1 {
		errs = append(errs, errors.New("updates.stop_after must be at least 1"))
	}
	return errors.Join(errs...)
}

// Release is a verified release and the envelope it came in.
type Release struct {
	*release.Release
	Envelope *release.Envelope
	Digest   string
	File     string
}

// Snapshot is the content of one good commit.
type Snapshot struct {
	Commit   string
	Files    map[string][]byte
	Releases map[string]*Release // by "name/version"
	Profiles map[string]*Profile
	Fleet    Fleet
}

// ReleaseNames returns the releases' names in order.
func (s *Snapshot) ReleaseNames() []string { return slices.Sorted(maps.Keys(s.Releases)) }

// ProfileNames returns the profiles' names in order.
func (s *Snapshot) ProfileNames() []string { return slices.Sorted(maps.Keys(s.Profiles)) }

var profileRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// Parse checks a commit's files and returns what they hold. The error lists
// every problem.
func Parse(commit string, files map[string][]byte, trusted []*mldsa.PublicKey) (*Snapshot, error) {
	s := &Snapshot{Commit: commit, Files: files, Releases: map[string]*Release{}, Profiles: map[string]*Profile{}, Fleet: defaultFleet()}
	var errs []error
	bad := func(file string, err error) { errs = append(errs, fmt.Errorf("%s: %w", file, err)) }
	names := slices.Sorted(maps.Keys(files))
	for _, file := range names {
		if !strings.HasPrefix(file, releaseDir) {
			continue
		}
		var e release.Envelope
		if err := strict(files[file], &e); err != nil {
			bad(file, err)
			continue
		}
		r, err := release.Open(&e, trusted)
		if err != nil {
			bad(file, err)
			continue
		}
		key := r.Name + "/" + r.Version
		if other := s.Releases[key]; other != nil {
			bad(file, fmt.Errorf("release %s is also in %s", key, other.File))
			continue
		}
		s.Releases[key] = &Release{Release: r, Envelope: &e, Digest: e.Digest(), File: file}
	}
	for _, file := range names {
		base, ok := strings.CutPrefix(file, profileDir)
		if !ok {
			continue
		}
		name := strings.TrimSuffix(base, ".json")
		if !profileRE.MatchString(name) {
			bad(file, errors.New("a profile's name is lower-case letters, digits, '.', '_' and '-'"))
			continue
		}
		var p Profile
		if err := strict(files[file], &p); err != nil {
			bad(file, err)
			continue
		}
		r := s.Releases[p.Release]
		if r == nil {
			bad(file, fmt.Errorf("release %q is not in this commit", p.Release))
			continue
		}
		if err := p.check(r.Release); err != nil {
			bad(file, err)
			continue
		}
		s.Profiles[name] = &p
	}
	if data, ok := files[fleetFile]; ok {
		err := strict(data, &s.Fleet)
		if err == nil {
			err = s.Fleet.check(s.Profiles)
		}
		if err != nil {
			bad(fleetFile, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return s, nil
}

// check requires that the profile's values render. A variable without a value
// is allowed only if a host's owner may set it: such a host waits for it.
func (p *Profile) check(r *release.Release) error {
	var errs []error
	for _, n := range p.OwnerMaySet {
		if _, ok := r.Variables[n]; !ok {
			errs = append(errs, fmt.Errorf("owner_may_set names %q, which release %s does not declare", n, p.Release))
		}
	}
	missing := false
	for _, pr := range Problems(r, p.Values) {
		if pr.Missing && slices.Contains(p.OwnerMaySet, pr.Variable) {
			missing = true
			continue
		}
		errs = append(errs, pr)
	}
	if len(errs) == 0 && !missing {
		if _, err := r.Render(p.Values); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Problem is why one variable keeps a release from rendering.
type Problem struct {
	Variable   string
	Missing    bool // it has no value and needs one
	Undeclared bool // the release does not know it
	Reason     string
}

func (p Problem) Error() string { return p.Variable + ": " + p.Reason }

// Problems finds what Render would object to, variable by variable.
func Problems(r *release.Release, values map[string]string) []Problem {
	var out []Problem
	for _, n := range slices.Sorted(maps.Keys(values)) {
		v, ok := r.Variables[n]
		if !ok {
			out = append(out, Problem{Variable: n, Undeclared: true, Reason: "this release has no such setting"})
		} else if err := v.Check(values[n]); err != nil {
			out = append(out, Problem{Variable: n, Reason: err.Error()})
		}
	}
	for _, n := range slices.Sorted(maps.Keys(r.Variables)) {
		if _, ok := values[n]; !ok && r.Variables[n].Default == nil {
			out = append(out, Problem{Variable: n, Missing: true, Reason: "needs a value"})
		}
	}
	return out
}

// strict decodes one JSON value, refusing unknown fields and anything after.
func strict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}
	return nil
}
