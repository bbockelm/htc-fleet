package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/policy"
	"github.com/htcondor/htc-fleet/release"
)

// Labels on everything this program makes.
const (
	labelPrefix    = policy.ReservedLabelPrefix
	labelComponent = labelPrefix + ".component" // the component's name; on every container
	labelSpec      = labelPrefix + ".spec"      // hash of what it was made from
	labelMeta      = labelPrefix + ".meta"      // how to retire it, as JSON
	labelNetwork   = labelPrefix + ".network"   // on every network
	labelAfter     = labelPrefix + ".after"     // on a network: the component that provides its driver
	labelVolume    = labelPrefix + ".volume"    // on every volume
	labelBind      = labelPrefix + ".bind"      // on the volume of a bind for jobs: the job label of its component
)

// meta is kept on the container, so that it can be retired properly even when
// the release it came from is no longer known.
type meta struct {
	After []string `json:"after,omitempty"`
	// AfterSpecs are the specs of the components in After when it was made.
	// Containers made by earlier versions of this program have none, which
	// counts as different from every spec.
	AfterSpecs  map[string]string `json:"after_specs,omitempty"`
	Networks    []string          `json:"networks,omitempty"`
	Drain       []string          `json:"drain,omitempty"`
	Idle        []string          `json:"idle,omitempty"`
	DrainLimit  int               `json:"drain_limit,omitempty"`
	StopTimeout int               `json:"stop_timeout,omitempty"`
	JobLabel    string            `json:"job_label,omitempty"`
	Report      []string          `json:"report,omitempty"`
	// Dirs are the directories of the host that a process owns.
	Dirs []string `json:"dirs,omitempty"`
}

func (m *meta) stopTimeout() time.Duration {
	if m.StopTimeout <= 0 {
		return 10 * time.Second
	}
	return time.Duration(m.StopTimeout) * time.Second
}

// plan is a release made ready for this host: verified, rendered and within
// the policy.
type plan struct {
	key    string // names the release and the values
	digest string
	rel    *release.Release
	// endorsed is set if an endorsed key signed it, not one of the
	// machine's own.
	endorsed bool

	images   []string
	networks map[string]string   // network: hash
	parts    map[string]*part    // by component
	needs    map[string][]string // component: networks that must exist first
	token    bool                // some component wants the pool token
}

type part struct {
	c    *release.Component
	hash string // changes when the container must be replaced
	meta meta
}

// planKey names what a desired state would run, whatever its generation.
func planKey(d *api.Desired) string {
	key := d.Release.Digest() + "+" + hash(d.Values)[:16]
	if d.ProfileValues != nil || d.MachineValues != nil {
		key += "+" + hash([]map[string]string{d.ProfileValues, d.MachineValues})[:16]
	}
	return key
}

func hash(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain data comes here
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// makePlan verifies a desired state for a machine of the platform and kind, and works
// out what it means.
// A release whose epoch is below that in epochs of its name is refused.
func makePlan(d *api.Desired, trust *release.Trust, allow *Policy, epochs map[string]int, platform, kind string) (*plan, error) {
	signed, endorsed, err := trust.OpenSigned(d.Release)
	if err != nil {
		return nil, err
	}
	if err := checkPlatform(signed, platform, kind); err != nil {
		return nil, err
	}
	if ran := epochs[signed.Name]; signed.Epoch < ran {
		return nil, fmt.Errorf("release %s %s was withdrawn: its epoch is %d, and this machine has run epoch %d of %s",
			signed.Name, signed.Version, signed.Epoch, ran, signed.Name)
	}
	l, err := release.LayersOf(d.Values, d.ProfileValues, d.MachineValues)
	if err != nil {
		return nil, fmt.Errorf("release %s %s cannot be filled in: %w", signed.Name, signed.Version, err)
	}
	r, err := signed.RenderLayers(l)
	if err != nil {
		return nil, fmt.Errorf("release %s %s cannot be filled in: %w", signed.Name, signed.Version, err)
	}
	if err := checkPolicy(allow, r); err != nil {
		return nil, fmt.Errorf("release %s %s: %w", r.Name, r.Version, err)
	}
	p := &plan{
		key: planKey(d), digest: d.Release.Digest(), rel: r, endorsed: endorsed != nil,
		networks: map[string]string{}, parts: map[string]*part{}, needs: map[string][]string{},
	}
	return p, p.hashAll()
}

// hashAll hashes every component together with what it depends on. A component
// is therefore replaced along with the ones it comes after, and drained first.
func (p *plan) hashAll() error {
	r := p.rel
	onNetwork := map[string]bool{}
	for _, c := range r.Components {
		onNetwork[c.Network] = true
	}
	before := map[string]map[string]bool{} // component: all that come before it
	for i := range r.Components {
		c := &r.Components[i]
		before[c.Name] = map[string]bool{}
		for _, a := range c.After {
			before[c.Name][a] = true
			for b := range before[a] {
				before[c.Name][b] = true
			}
		}
	}
	for i := range r.Components {
		c := &r.Components[i]
		deps := map[string]string{}
		for _, a := range c.After {
			deps["component "+a] = p.parts[a].hash
		}
		after := slices.Clone(c.After)
		for _, n := range r.Networks {
			// A network that no component is on is for jobs, so whatever may
			// start jobs waits for it.
			jobs := !onNetwork[n.Name] && n.After == ""
			if c.Network != n.Name && !before[c.Name][n.After] && !jobs {
				continue
			}
			var provider string
			if n.After != "" {
				if p.parts[n.After] == nil {
					return fmt.Errorf("release %s %s: component %s uses network %s before %s, which provides its driver",
						r.Name, r.Version, c.Name, n.Name, n.After)
				}
				provider = p.parts[n.After].hash
				after = addOnce(after, n.After)
			}
			p.networks[n.Name] = hash([]any{n, provider})
			deps["network "+n.Name] = p.networks[n.Name]
			p.needs[c.Name] = append(p.needs[c.Name], n.Name)
		}
		own := *c
		own.Files = slices.Clone(c.Files)
		for j := range own.Files {
			if own.Files[j].Reload {
				own.Files[j].Template = ""
			}
		}
		specs := map[string]string{}
		for _, a := range after {
			specs[a] = p.parts[a].hash
		}
		p.parts[c.Name] = &part{
			c:    c,
			hash: hash([]any{own, deps}),
			meta: meta{
				After: after, AfterSpecs: specs, Networks: p.needs[c.Name], Drain: c.Drain, Idle: c.Idle,
				DrainLimit: c.DrainLimitSeconds, StopTimeout: c.StopTimeoutSeconds, JobLabel: c.JobLabel, Report: c.Report,
			},
		}
		if c.IsProcess() {
			p.parts[c.Name].meta.Dirs = c.HostDirs()
		} else {
			p.images = addOnce(p.images, pinned(c.Image))
		}
		p.token = p.token || c.TokenFile != ""
	}
	for _, n := range r.Networks {
		if p.networks[n.Name] == "" { // nothing waits for it
			var provider string
			if n.After != "" {
				provider = p.parts[n.After].hash
			}
			p.networks[n.Name] = hash([]any{n, provider})
		}
	}
	return nil
}

func (p *plan) offlineLimit() time.Duration {
	if p.rel.OfflineLimitHours == 0 {
		return 168 * time.Hour
	}
	return time.Duration(p.rel.OfflineLimitHours) * time.Hour
}
