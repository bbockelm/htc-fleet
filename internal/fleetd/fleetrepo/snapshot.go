// Package fleetrepo reads releases and profiles from a git repository.
//
//	releases/*.json      signed release.Envelope files
//	endorsements/*.json  signed release.Endorsement files: keys that may
//	                     sign releases besides the service's own
//	profiles/*.conf      profiles in HTCondor's configuration language (conf.go);
//	                     the file's name is the profile's
//	profiles/*.json      profiles in the JSON form of earlier releases
//	fleet.conf           Fleet, optional; or fleet.json in the JSON form
//
// A profile in both forms, or both fleet.conf and fleet.json, refuses the
// commit. A commit is taken whole or not at all.
package fleetrepo

import (
	"bytes"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/lending"
	"github.com/bbockelm/htc-fleet/release"
)

// Profile says what a group of hosts runs.
type Profile struct {
	Description string            `json:"description"`
	Release     string            `json:"release"` // "name/version"
	Values      map[string]string `json:"values,omitempty"`
	// OwnerMaySet are the variables that a host's owner may set for it.
	OwnerMaySet []string `json:"owner_may_set,omitempty"`
	// File is where the profile is, such as profiles/demo.conf.
	File string `json:"-"`
}

// Fleet holds the settings that are for the whole fleet.
type Fleet struct {
	// DefaultProfile is the profile of a new host. It must be a profile of
	// the same commit.
	DefaultProfile string `json:"default_profile,omitempty"`
	// DefaultProfileWSL is that of a new Windows PC, with a release for
	// release.HostWSL. Only fleet.conf has it.
	DefaultProfileWSL string `json:"-"`
	// DefaultProfileMac is that of a new Mac, with a release for a darwin
	// platform. Only fleet.conf has it.
	DefaultProfileMac string  `json:"-"`
	Updates           Updates `json:"updates"`
	// File is fleet.conf or fleet.json, or "" if there is neither.
	File string `json:"-"`
	conf bool   // read from fleet.conf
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

// Names of the settings of Fleet in each form, for errors.
var fleetNames = map[bool]map[string]string{
	false: {"default": "default_profile", "only": "updates.only_profiles", "offer": "updates.offer",
		"spread": "updates.spread", "stop": "updates.stop_after"},
	true: {"default": knobDefaultProfile.Name(), "only": knobUpdateProfiles.Name(), "offer": knobUpdateOffer.Name(),
		"spread": knobUpdateSpread.Name(), "stop": knobUpdateStopAfter.Name()},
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

func (f *Fleet) check(s *Snapshot) error {
	var errs []error
	profiles := s.Profiles
	n := fleetNames[f.conf]
	if f.DefaultProfile != "" && profiles[f.DefaultProfile] == nil {
		errs = append(errs, fmt.Errorf("%s names %q, which is not a good profile of this commit", n["default"], f.DefaultProfile))
	}
	if name := f.DefaultProfileWSL; name != "" {
		if p := profiles[name]; p == nil {
			errs = append(errs, fmt.Errorf("%s names %q, which is not a good profile of this commit", knobDefaultProfileWSL.Name(), name))
		} else if s.Releases[p.Release].Host != release.HostWSL {
			errs = append(errs, fmt.Errorf("%s names %q, whose release %s is not for Windows PCs", knobDefaultProfileWSL.Name(), name, p.Release))
		}
	}
	if name := f.DefaultProfileMac; name != "" {
		if p := profiles[name]; p == nil {
			errs = append(errs, fmt.Errorf("%s names %q, which is not a good profile of this commit", knobDefaultProfileMac.Name(), name))
		} else if !strings.HasPrefix(s.Releases[p.Release].Platform, "darwin/") {
			errs = append(errs, fmt.Errorf("%s names %q, whose release %s is not for Macs", knobDefaultProfileMac.Name(), name, p.Release))
		}
	}
	u := f.Updates
	if u.OnlyProfiles != nil && len(u.OnlyProfiles) == 0 {
		errs = append(errs, fmt.Errorf("%s is empty; leave it out to offer updates to every machine, or set %s to false", n["only"], n["offer"]))
	}
	for _, p := range u.OnlyProfiles {
		if profiles[p] == nil {
			errs = append(errs, fmt.Errorf("%s names %q, which is not a good profile of this commit", n["only"], p))
		}
	}
	if d := u.Spread.D(); d < minSpread || d > maxSpread {
		errs = append(errs, fmt.Errorf("%s must be between %v and %v", n["spread"], minSpread, maxSpread))
	}
	if u.StopAfter < 1 {
		errs = append(errs, fmt.Errorf("%s must be at least 1", n["stop"]))
	}
	return errors.Join(errs...)
}

// Release is a verified release and the envelope it came in.
type Release struct {
	*release.Release
	Envelope *release.Envelope
	Digest   string
	File     string
	// Endorsed is the endorsement of the key that signed it, or nil if one
	// of the service's own keys did. It may have expired, or be a
	// revocation: see Snapshot.Untrusted.
	Endorsed *release.Endorsed
}

// Snapshot is the content of one good commit.
type Snapshot struct {
	Commit   string
	Files    map[string][]byte
	Releases map[string]*Release // by "name/version"
	Profiles map[string]*Profile
	Fleet    Fleet
	// Trust is the service's keys and the endorsements of the commit, as
	// they were when it was read.
	Trust *release.Trust
	// notes are what is wrong in the commit that does not refuse it.
	notes []string
	fleet string
}

// Endorsements are those that hosts are sent at now: the endorsements in
// effect that have not expired, and the revocations.
func (s *Snapshot) Endorsements(now time.Time) []*release.Envelope {
	if s.Trust == nil {
		return nil
	}
	return s.Trust.At(now).Current()
}

// Untrusted says why the release cannot be sent to a host at now: the
// endorsement of the key that signed it expired, was withdrawn, or is for
// other fleets. It is empty if the release can be sent.
func (s *Snapshot) Untrusted(r *Release, now time.Time) string {
	if r.Endorsed == nil {
		return ""
	}
	if why := r.Endorsed.Problem(s.fleet, now); why != "" {
		return "the endorsement of key " + r.Endorsed.KeyID + " " + why
	}
	return ""
}

// ExpiresSoon is how long before an endorsement that a release uses expires
// that Notes warns of it.
const ExpiresSoon = 30 * 24 * time.Hour

// Notes are what is wrong in the commit at now that does not refuse it: an
// endorsement of one of the service's own keys, a release that cannot be sent
// to hosts, and an endorsement that a release uses that expires within
// ExpiresSoon.
func (s *Snapshot) Notes(now time.Time) []string {
	out := slices.Clone(s.notes)
	soon := map[*release.Endorsed][]string{}
	for _, n := range s.ReleaseNames() {
		r := s.Releases[n]
		if why := s.Untrusted(r, now); why != "" {
			out = append(out, fmt.Sprintf("%s: release %s %s cannot be sent to machines: %s", r.File, r.Name, r.Version, why))
		} else if d := r.Endorsed; d != nil && d.Expires.Sub(now) < ExpiresSoon {
			soon[d] = append(soon[d], r.Name+" "+r.Version)
		}
	}
	for _, d := range slices.SortedFunc(maps.Keys(soon), func(a, b *release.Endorsed) int { return strings.Compare(a.KeyID, b.KeyID) }) {
		out = append(out, fmt.Sprintf("the endorsement of key %s expires on %s, in %d days; renew it, or machines stop taking %s",
			d.KeyID, d.Expires.UTC().Format(time.DateOnly), int(d.Expires.Sub(now).Hours()/24), strings.Join(soon[d], ", ")))
	}
	return out
}

// ReleaseNames returns the releases' names in order.
func (s *Snapshot) ReleaseNames() []string { return slices.Sorted(maps.Keys(s.Releases)) }

// ProfileNames returns the profiles' names in order.
func (s *Snapshot) ProfileNames() []string { return slices.Sorted(maps.Keys(s.Profiles)) }

var profileRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// Parse checks a commit's files and returns what they hold, for a service
// whose address is not known. The error lists every problem.
func Parse(commit string, files map[string][]byte, trusted []*mldsa.PublicKey) (*Snapshot, error) {
	return ParseFor(commit, files, trusted, "", time.Now())
}

// ParseFor checks a commit's files and returns what they hold, for the
// service at the address, at now: each release is signed by one of trusted,
// or by a key that an endorsement of the commit endorses for its name. The
// error lists every problem. A release whose key's endorsement has expired,
// was withdrawn or is for other fleets does not refuse the commit: it cannot
// be sent to hosts, and Notes says so.
func ParseFor(commit string, files map[string][]byte, trusted []*mldsa.PublicKey, fleet string, now time.Time) (*Snapshot, error) {
	s := &Snapshot{Commit: commit, Files: files, Releases: map[string]*Release{}, Profiles: map[string]*Profile{}, Fleet: defaultFleet(),
		fleet: fleet}
	var errs []error
	bad := func(file string, err error) { errs = append(errs, fmt.Errorf("%s: %w", file, err)) }
	names := slices.Sorted(maps.Keys(files))
	var endorsed []*release.Endorsed
	for _, file := range names {
		if !strings.HasPrefix(file, endorsementDir) {
			continue
		}
		var e release.Envelope
		if err := strict(files[file], &e); err != nil {
			bad(file, err)
			continue
		}
		d, err := release.OpenEndorsement(&e, trusted, now)
		if err != nil {
			bad(file, err)
			continue
		}
		endorsed = append(endorsed, d)
		if release.Keys(trusted).IsRoot(d.KeyID) {
			what := "an endorsement"
			if d.Revoked {
				what = "a revocation"
			}
			s.notes = append(s.notes, fmt.Sprintf("%s: %s of key %s has no effect: it is one of the service's own keys (FLEET_RELEASE_KEYS), "+
				"which signs any release for as long as it is one of them, and of the machines' own", file, what, d.KeyID))
		}
	}
	s.Trust = release.NewTrust(trusted, fleet, now, endorsed...)
	for _, file := range names {
		if !strings.HasPrefix(file, releaseDir) {
			continue
		}
		var e release.Envelope
		if err := strict(files[file], &e); err != nil {
			bad(file, err)
			continue
		}
		r, d, _, err := s.Trust.Check(&e)
		if err != nil {
			bad(file, err)
			continue
		}
		key := r.Name + "/" + r.Version
		if other := s.Releases[key]; other != nil {
			bad(file, fmt.Errorf("release %s is also in %s", key, other.File))
			continue
		}
		s.Releases[key] = &Release{Release: r, Envelope: &e, Digest: e.Digest(), File: file, Endorsed: d}
	}
	forms := map[string]string{} // the file of each profile
	for _, file := range names {
		base, ok := strings.CutPrefix(file, profileDir)
		if !ok {
			continue
		}
		ext := path.Ext(base)
		name := strings.TrimSuffix(base, ext)
		if !profileRE.MatchString(name) {
			bad(file, errors.New("a profile's name is lower-case letters, digits, '.', '_' and '-'"))
			continue
		}
		if other, ok := forms[name]; ok {
			bad(file, fmt.Errorf("profile %s is also in %s; keep one of the two", name, other))
			delete(s.Profiles, name)
			continue
		}
		forms[name] = file
		var p *Profile
		var r *Release
		if ext == confExt {
			var err error
			if p, r, err = parseConfProfile(files[file], s.Releases); err != nil {
				bad(file, err)
				continue
			}
		} else {
			p = &Profile{}
			if err := strict(files[file], p); err != nil {
				bad(file, err)
				continue
			}
			if r = s.Releases[p.Release]; r == nil {
				bad(file, fmt.Errorf("release %q is not in this commit", p.Release))
				continue
			}
		}
		if err := p.check(r.Release); err != nil {
			bad(file, err)
			continue
		}
		p.File = file
		s.Profiles[name] = p
	}
	_, hasJSON := files[fleetFile]
	_, hasConf := files[fleetConf]
	switch {
	case hasJSON && hasConf:
		bad(fleetConf, fmt.Errorf("%s is there as well; keep one of the two", fleetFile))
	case hasConf:
		f, err := parseConfFleet(files[fleetConf])
		if err == nil {
			err = f.check(s)
		}
		if err != nil {
			bad(fleetConf, err)
		}
		f.File = fleetConf
		s.Fleet = f
	case hasJSON:
		err := strict(files[fleetFile], &s.Fleet)
		if err == nil {
			err = s.Fleet.check(s)
		}
		if err != nil {
			bad(fleetFile, err)
		}
		s.Fleet.File = fleetFile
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
	for n, v := range p.Values {
		if strings.ContainsAny(v, "\r\n") || strings.HasSuffix(strings.TrimRight(v, " \t"), `\`) {
			errs = append(errs, fmt.Errorf("%s: a value may not hold a line break or end in \\", n))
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
		} else if err := v.CheckAs(r.Format, n, values[n]); err != nil {
			out = append(out, Problem{Variable: n, Reason: err.Error()})
		} else if err := CheckKnob(r.Format, n, v, values[n]); err != nil {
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

// knobChecks read the values of knobs that releases are known to declare,
// beyond what the release itself checks, by name in upper case.
var knobChecks = map[string]struct {
	typ   string
	check func(string) error
}{
	"HTC_EP_LENDING_HOURS": {"string", func(v string) error { _, err := lending.Parse(v); return err }},
}

// CheckKnob checks, in a release whose variables are knobs, what a known
// knob's value must be beyond what the release says.
func CheckKnob(format int, name string, v release.Variable, value string) error {
	if k, ok := knobChecks[strings.ToUpper(name)]; ok && format == release.FormatConf && v.Type == k.typ {
		return k.check(value)
	}
	return nil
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
