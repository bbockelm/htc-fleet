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
	"strconv"
	"strings"
	"sync"
	"time"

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
	// Values are the profile's with the host's own over them; Own are the
	// host's own that have effect.
	Values map[string]string
	Own    map[string]string
	// Unused are values that an owner set for variables that the profile no
	// longer leaves to owners. They have no effect.
	Unused []string
	// Limited are values that an owner set that give more than the profile
	// now allows. The more conservative value is in effect.
	Limited []limited
	// Problems keep the release from running here.
	Problems []fleetrepo.Problem
	// ProfileGone is set if the profile is not in the configuration.
	ProfileGone bool
	// Refusals are what the host's allow settings, as it reported them, do
	// not allow in the release; RefusedBy names those settings.
	Refusals  []string
	RefusedBy string
	// Unreadable is set if the release's format is not one that the host
	// reported that it reads; Formats are those it reported.
	Unreadable bool
	Formats    []int
	// OtherKind says why the release is not for this kind of machine, or is
	// empty.
	OtherKind string
	// Lacks are the features of the release that the host did not report that
	// it knows.
	Lacks []string
	// Untrusted says why the release cannot be sent to any host: the
	// endorsement of the key that signed it no longer lets it sign.
	Untrusted string
	// Endorsements are those of the configuration, which go with what the
	// host is sent.
	Endorsements []*release.Envelope
}

// fits reports whether the profile, the release and the values go together.
func (a *assignment) fits() bool { return !a.ProfileGone && len(a.Problems) == 0 }

// ok reports whether the assignment can be sent to the host.
func (a *assignment) ok() bool {
	return a.fits() && a.Untrusted == "" && a.OtherKind == "" && !a.Unreadable && len(a.Lacks) == 0 && len(a.Refusals) == 0
}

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

// refusal says why the host refuses the release, called what: it is no
// longer trusted, it is for another kind of machine, the host cannot read it,
// is too old for it, or its settings do not allow it.
func (a *assignment) refusal(what string) string {
	if a.Untrusted != "" {
		return what + " is not trusted: " + a.Untrusted
	}
	if a.OtherKind != "" {
		return what + " " + a.OtherKind
	}
	if a.Unreadable {
		formats := make([]string, len(a.Formats))
		for i, f := range a.Formats {
			formats[i] = strconv.Itoa(f)
		}
		return fmt.Sprintf("its htc-zygote reads release format %s only, and %s is format %d",
			strings.Join(formats, " and "), what, a.Release.Format)
	}
	if len(a.Lacks) > 0 {
		return "its htc-zygote is too old for " + what
	}
	if len(a.Refusals) == 0 {
		return ""
	}
	return truncate(a.RefusedBy+" refuse "+what+": "+strings.Join(a.Refusals, "; "), maxMessage)
}

// otherKind says why a release is not for a machine, or returns "" if it is,
// or if the machine has yet to say what it is.
func otherKind(r *release.Release, m *api.Machine) string {
	switch {
	case *m == api.Machine{}:
		return ""
	case r.Host == release.HostWSL && m.Host != release.HostWSL:
		return "is for Windows PCs, and this machine is none"
	case r.Host != release.HostWSL && m.Host == release.HostWSL:
		return "is not for Windows PCs, and this machine is one"
	}
	platform := machinePlatform(m)
	if goos, goarch, _ := strings.Cut(platform, "/"); r.RunsOn(goos, goarch) {
		return ""
	}
	want := r.Platform
	if want == "" {
		want = "Linux"
	}
	return "is for " + want + ", and this machine is " + platform
}

// machinePlatform is the machine's GOOS/GOARCH. A host that does not report
// it runs Linux.
func machinePlatform(m *api.Machine) string {
	if m.Platform != "" {
		return m.Platform
	}
	return "linux/" + m.Arch
}

// profilesFor are the names of the profiles whose release is for a kind of
// machine, and the one that the machine has.
func profilesFor(snap *fleetrepo.Snapshot, h *store.Host) []string {
	return slices.DeleteFunc(snap.ProfileNames(), func(name string) bool {
		return name != h.Profile && otherKind(snap.Releases[snap.Profiles[name].Release].Release, &h.Machine) != ""
	})
}

// formats are the release formats that a host reported that it reads.
func formats(st *api.Status) []int {
	if st == nil || len(st.ReleaseFormats) == 0 {
		return []int{release.Format} // a host from before format 2
	}
	return st.ReleaseFormats
}

// lacks returns the features that r uses and a host did not report.
func lacks(r *fleetrepo.Release, st *api.Status) []string {
	needs := r.Needs()
	if r.Endorsed != nil {
		needs = append(needs, release.FeatureEndorsed)
	}
	return slices.DeleteFunc(needs, func(f string) bool { return st != nil && slices.Contains(st.ReleaseFeatures, f) })
}

// assign applies a profile to a host's values, and checks the release against
// what the host last reported, if it did: its kind, the release formats it
// reads, the features it knows, and its settings.
func assign(snap *fleetrepo.Snapshot, profile string, own map[string]store.Value, h *store.Host) *assignment {
	st := h.Status
	now := time.Now()
	a := &assignment{Values: map[string]string{}, Endorsements: snap.Endorsements(now)}
	if profile == "" {
		return a
	}
	a.Profile = snap.Profiles[profile]
	if a.Profile == nil {
		a.ProfileGone = true
		return a
	}
	a.Release = snap.Releases[a.Profile.Release]
	a.Untrusted = snap.Untrusted(a.Release, now)
	a.OtherKind = otherKind(a.Release.Release, &h.Machine)
	maps.Copy(a.Values, a.Profile.Values)
	for _, name := range slices.Sorted(maps.Keys(own)) {
		v := own[name]
		if !v.ByStaff && !slices.Contains(a.Profile.OwnerMaySet, name) {
			a.Unused = append(a.Unused, name)
			continue
		}
		value := v.Value
		l, ok := a.limitOf(name)
		if ok && !v.ByStaff && l.unset {
			a.Unused = append(a.Unused, name)
			continue
		}
		if ok && !v.ByStaff && !l.within(value) {
			// What the release refuses gives way to the limit's own.
			decl := a.Release.Variables[name]
			if value = l.tighter(value); decl.CheckAs(a.Release.Format, name, value) != nil {
				value = l.value
			}
			a.Limited = append(a.Limited, limited{Name: name, Own: v.Value, Limit: l.value, Effective: value})
			if value == l.value {
				continue // the profile's, or the release's, is in effect
			}
		}
		a.Values[name] = value
		if a.Own == nil {
			a.Own = map[string]string{}
		}
		a.Own[name] = value
	}
	a.Problems = fleetrepo.Problems(a.Release.Release, a.Values)
	if len(a.Problems) == 0 {
		a.Formats = formats(st)
		a.Unreadable = !slices.Contains(a.Formats, a.Release.Format)
		a.Lacks = lacks(a.Release, st)
		var settings *api.Settings
		if st != nil {
			settings = st.Settings
		}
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

// layers are the values as a release of release.FormatConf writes them.
func (a *assignment) layers() release.Layers {
	if a.Release.Format != release.FormatConf {
		return release.Layers{Profile: a.Values}
	}
	return release.Layers{Profile: maps.Clone(a.Profile.Values), Machine: maps.Clone(a.Own)}
}

// render fills in the release as the host does.
func (a *assignment) render() (*release.Release, error) {
	return a.Release.RenderLayers(a.layers())
}

// desired is the assignment as the host receives it.
func (a *assignment) desired(suspended bool, u hostUpdate) *api.Desired {
	d := &api.Desired{Suspended: suspended, Endorsements: a.Endorsements}
	u.fill(d)
	if a.Release != nil {
		d.Release = a.Release.Envelope
		if len(a.Values) > 0 {
			d.Values = a.Values
		}
		if a.Release.Format == release.FormatConf {
			l := a.layers()
			d.ProfileValues, d.MachineValues = l.Profile, l.Machine
			if len(d.ProfileValues) == 0 {
				d.ProfileValues = nil
			}
			if len(d.MachineValues) == 0 {
				d.MachineValues = nil
			}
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

// desiredFor returns what a host should run, the commit in force, and why
// the host must stop what it ran before, if it must. If its assignment has a
// problem, that is what it was last told, so that a mistake does not stop it,
// and the commit is "": the one in force did not assign it. But if the
// release it was last told is no longer trusted, it is told to run nothing.
// Either way it is sent the endorsements in effect, so that it learns of a
// revocation.
func (s *Server) desiredFor(ctx context.Context, h *store.Host) (*api.Desired, string, string, error) {
	snap := s.snapshot()
	if snap == nil {
		return nil, "", "", errUnavailable
	}
	if a := assign(snap, h.Profile, h.Values, h); a.ok() {
		return a.desired(h.Suspended, s.updateFor(h)), snap.Commit, "", nil
	}
	last, err := s.store.LastDesired(ctx, h.ID)
	if err != nil {
		return nil, "", "", err
	}
	if last == nil {
		last = &api.Desired{}
	}
	trust := s.trustWith(snap, last.Endorsements)
	stopped := h.Stopped
	if last.Release != nil {
		stopped = ""
		r, _, why, err := trust.Check(last.Release)
		switch {
		case err == nil && why == "":
		case err == nil:
			stopped = fmt.Sprintf("release %s %s is no longer trusted: %s", r.Name, r.Version, why)
		case errors.Is(err, release.ErrUntrusted):
			stopped = "the release that it ran is no longer trusted: " + err.Error()
		default:
			return nil, "", "", fmt.Errorf("%w: the release that %s last ran: %w", errUnavailable, h.ID, err)
		}
		if stopped != "" {
			last = &api.Desired{}
		}
	}
	last.Suspended, last.Endorsements = h.Suspended, trust.Current()
	s.updateFor(h).fill(last)
	last.Generation = Generation(last)
	return last, "", stopped, nil // what it was told before keeps its commit
}

// trustWith is the trust of the configuration in force, with endorsements
// that a host was sent before as well. Those that no key of the service's
// signed are left out.
func (s *Server) trustWith(snap *fleetrepo.Snapshot, sent []*release.Envelope) *release.Trust {
	now := time.Now()
	var all []*release.Endorsed
	if snap.Trust != nil {
		all = snap.Trust.Endorsed()
	}
	if len(sent) > 0 {
		more, err := release.OpenEndorsements(sent, s.cfg.Keys(), now)
		if err != nil {
			s.log.Warn("an endorsement that was sent before is no longer good", "err", err)
		}
		all = append(all, more...)
	}
	return release.NewTrust(s.cfg.Keys(), s.cfg.PublicURL, now, all...)
}

// trust is trustWith of the configuration in force, if there is one.
func (s *Server) trust(sent []*release.Envelope) *release.Trust {
	snap := s.snapshot()
	if snap == nil {
		snap = &fleetrepo.Snapshot{}
	}
	return s.trustWith(snap, sent)
}

// impact is how a new snapshot would change one host.
type impact struct {
	Host    *store.Host
	From    string // release names
	To      string
	Changed bool
	Problem string // why it would keep its previous configuration
	// Limited are the owner's values that it newly gives more than the
	// profile allows.
	Limited []limited
}

// impacts compares two snapshots over the active hosts. old may be nil.
func impacts(old, next *fleetrepo.Snapshot, hosts []*store.Host) (out []impact) {
	for _, h := range hosts {
		if h.State != store.StateActive {
			continue
		}
		i := impact{Host: h}
		var before string
		var was *assignment
		if old != nil {
			was = assign(old, h.Profile, h.Values, h)
			i.From = was.releaseName()
			if was.ok() {
				was.Endorsements = nil // what runs is what counts
				before = was.desired(false, hostUpdate{}).Generation
			}
		}
		a := assign(next, h.Profile, h.Values, h)
		i.To = a.releaseName()
		i.Limited = newlyLimited(was, a)
		if a.ok() {
			a.Endorsements = nil
			i.Changed = a.desired(false, hostUpdate{}).Generation != before
		} else {
			i.Problem = a.why()
		}
		if i.Changed || i.Problem != "" { // a value newly limited changes it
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
