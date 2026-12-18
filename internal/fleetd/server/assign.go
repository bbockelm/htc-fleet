package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/fleetrepo"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/policy"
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
	// Refusals are what the host's allow settings, as it reported them, do
	// not allow in the release; RefusedBy names those settings.
	Refusals  []string
	RefusedBy string
}

// fits reports whether the profile, the release and the values go together.
func (a *assignment) fits() bool { return !a.ProfileGone && len(a.Problems) == 0 }

// ok reports whether the assignment can be sent to the host.
func (a *assignment) ok() bool { return a.fits() && len(a.Refusals) == 0 }

// why says what is wrong, in one sentence.
func (a *assignment) why() string {
	if a.ProfileGone {
		return "its profile no longer exists"
	}
	if len(a.Problems) == 0 {
		return a.refusal("it")
	}
	parts := make([]string, len(a.Problems))
	for i, p := range a.Problems {
		parts[i] = p.Error()
	}
	return strings.Join(parts, "; ")
}

// refusal says why the host's settings refuse the release, called what.
func (a *assignment) refusal(what string) string {
	if len(a.Refusals) == 0 {
		return ""
	}
	return truncate(a.RefusedBy+" refuse "+what+": "+strings.Join(a.Refusals, "; "), maxMessage)
}

// reported is what a host last said about its settings, or nil.
func reported(h *store.Host) *api.Settings {
	if h.Status == nil {
		return nil
	}
	return h.Status.Settings
}

// assign applies a profile to a host's values, and checks the release against
// the settings that the host reported, if it did.
func assign(snap *fleetrepo.Snapshot, profile string, own map[string]store.Value, settings *api.Settings) *assignment {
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
	if len(a.Problems) == 0 {
		a.Refusals, a.RefusedBy = refusals(a.Release, a.Values, settings)
	}
	return a
}

// refusals lists what a host's allow settings do not allow in a release with
// values, and names those settings. A host that did not report them refuses
// nothing here.
func refusals(r *fleetrepo.Release, values map[string]string, settings *api.Settings) ([]string, string) {
	if settings == nil || settings.Allow == nil {
		return nil, ""
	}
	out, ok := verdicts.check(r, values, settings.Allow)
	if !ok {
		return nil, "" // what is wrong with the values is found elsewhere
	}
	return out, allowBy(settings)
}

// allowBy names the settings that make a host's allow policy, for a
// sentence.
func allowBy(settings *api.Settings) string {
	if settings.Origins["allow"] == api.FromFile { // a host before the knobs
		return "its allow settings in " + cmp.Or(settings.File, "its settings file")
	}
	var files []string
	for name, from := range settings.Origins {
		if !strings.HasPrefix(name, "ZYGOTE_ALLOW") && name != "ZYGOTE_REQUIRE_ISOLATION" || from == api.FromDefault || from == api.FromInstall {
			continue
		}
		file, _, _ := strings.Cut(from, ":")
		if !slices.Contains(files, file) {
			files = append(files, file)
		}
	}
	if len(files) == 0 {
		return "its built-in allow settings"
	}
	slices.Sort(files)
	return "its ZYGOTE_ALLOW settings in " + strings.Join(files, ", ")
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
// does not stop it, and the commit is "": the one in force did not assign it.
func (s *Server) desiredFor(ctx context.Context, h *store.Host) (*api.Desired, string, error) {
	snap := s.snapshot()
	if snap == nil {
		return nil, "", errUnavailable
	}
	if a := assign(snap, h.Profile, h.Values, reported(h)); a.ok() {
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
	return last, "", nil // what it was told before keeps its commit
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
			a := assign(old, h.Profile, h.Values, reported(h))
			i.From = a.releaseName()
			if a.ok() {
				before = a.desired(false, nil).Generation
			}
		}
		a := assign(next, h.Profile, h.Values, reported(h))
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

// verdictCache keeps what policies refuse in releases with values, so that a
// release is rendered and checked once for each machine's policy and values,
// not at every look at the machine.
type verdictCache struct {
	mu   sync.Mutex
	max  int
	seen map[[32]byte]verdict
}

type verdict struct {
	refusals []string
	rendered bool
}

var verdicts = &verdictCache{max: 4096}

// check returns what p refuses in r with values, and false if r cannot be
// rendered with them.
func (c *verdictCache) check(r *fleetrepo.Release, values map[string]string, p *policy.Policy) ([]string, bool) {
	h := sha256.New()
	for _, part := range []string{r.Digest, toJSON(values), toJSON(p)} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	var key [32]byte
	h.Sum(key[:0])
	c.mu.Lock()
	v, known := c.seen[key]
	c.mu.Unlock()
	if known {
		return v.refusals, v.rendered
	}
	if full, err := r.Render(values); err == nil {
		v.rendered = true
		for _, err := range p.Refusals(full, nil) {
			v.refusals = append(v.refusals, err.Error())
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil || len(c.seen) >= c.max {
		c.seen = map[[32]byte]verdict{}
	}
	c.seen[key] = v
	return v.refusals, v.rendered
}

// size is how many verdicts are kept.
func (c *verdictCache) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.seen)
}

func toJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "" // only plain data comes here
	}
	return string(b)
}
