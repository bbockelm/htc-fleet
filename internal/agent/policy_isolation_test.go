package agent

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/release"
)

// zoned is a rendered release with one isolated network and a component on it.
func zoned(nets ...string) *release.Release {
	reach := []release.Reach{{Resolvers: true}, {Host: "cm.test", Ports: []string{"9618/tcp"}}}
	for _, n := range nets {
		reach = append(reach, release.Reach{Nets: n})
	}
	return &release.Release{
		Networks: []release.Network{
			{Name: "ep", Driver: "bridge", Options: map[string]string{"com.docker.network.bridge.name": "htc-ep0"}},
		},
		Components: []release.Component{{Name: "c", Image: image("x"), Network: "ep"}},
		Isolation:  &release.Isolation{Zones: []release.Zone{{Name: "ep", Network: "ep", Reach: reach}}},
	}
}

func TestIsolationPolicy(t *testing.T) {
	open := []string{"10.1.2.0/24", "192.168.0.0/16"}
	for name, c := range map[string]struct {
		policy IsolationPolicy
		change func(*release.Release)
		reason string // empty if it is allowed
	}{
		"not required, none":     {IsolationPolicy{}, func(r *release.Release) { r.Isolation = nil }, ""},
		"not required, zoned":    {IsolationPolicy{}, func(*release.Release) {}, ""},
		"not required, unzoned":  {IsolationPolicy{}, func(r *release.Release) { r.Isolation.Zones = nil }, ""},
		"not required, bridge":   {IsolationPolicy{}, func(r *release.Release) { r.Components[0].Network = "bridge" }, ""},
		"required, zoned":        {IsolationPolicy{Required: true}, func(*release.Release) {}, ""},
		"required, empty nets":   {IsolationPolicy{Required: true}, func(r *release.Release) { *r = *zoned("") }, ""},
		"required, none":         {IsolationPolicy{Required: true}, func(r *release.Release) { r.Isolation = nil }, "has no isolation"},
		"required, unzoned":      {IsolationPolicy{Required: true}, func(r *release.Release) { r.Isolation.Zones = nil }, "network ep is in no isolation zone"},
		"required, bridge":       {IsolationPolicy{Required: true}, func(r *release.Release) { r.Components[0].Network = "bridge" }, "c: Docker's bridge network"},
		"required, host network": {IsolationPolicy{Required: true}, func(r *release.Release) { r.Components[0].Network = "host" }, "c: the machine's own network"},
		"required, none network": {IsolationPolicy{Required: true}, func(r *release.Release) { r.Components[0].Network = "none" }, ""},
		"required, unzoned bridge": {IsolationPolicy{Required: true}, func(r *release.Release) {
			r.Networks = append(r.Networks, release.Network{Name: "jobs", Driver: "bridge"})
		}, "network jobs is in no isolation zone"},
		"required, provided driver": {IsolationPolicy{Required: true}, func(r *release.Release) {
			r.Networks = append(r.Networks, release.Network{Name: "vpn", Driver: "htc", After: "c"})
		}, "network vpn is in no isolation zone"},
		"required, macvlan": {IsolationPolicy{Required: true}, func(r *release.Release) {
			r.Networks = append(r.Networks, release.Network{Name: "lan", Driver: "macvlan"})
		}, "network lan is in no isolation zone"},
		"nets, nothing open":  {IsolationPolicy{}, func(r *release.Release) { *r = *zoned("10.1.2.0/24") }, "opening 10.1.2.0/24 is not allowed"},
		"nets inside":         {IsolationPolicy{OpenNets: open}, func(r *release.Release) { *r = *zoned("10.1.2.0/25,192.168.4.4,10.1.2.0/24") }, ""},
		"nets wider":          {IsolationPolicy{OpenNets: open}, func(r *release.Release) { *r = *zoned("10.1.0.0/16") }, "opening 10.1.0.0/16"},
		"nets beside":         {IsolationPolicy{OpenNets: open}, func(r *release.Release) { *r = *zoned("10.1.3.0/24") }, "opening 10.1.3.0/24"},
		"nets one of two":     {IsolationPolicy{OpenNets: open}, func(r *release.Release) { *r = *zoned("192.168.1.0/24", "172.16.0.0/12") }, "opening 172.16.0.0/12"},
		"nets with host bits": {IsolationPolicy{OpenNets: open}, func(r *release.Release) { *r = *zoned("10.1.3.7/16") }, "opening 10.1.0.0/16"},
		"nets everything":     {IsolationPolicy{OpenNets: open}, func(r *release.Release) { *r = *zoned("0.0.0.0/0") }, "opening 0.0.0.0/0"},
		"nets in a later zone": {IsolationPolicy{OpenNets: open}, func(r *release.Release) {
			r.Networks = append(r.Networks, release.Network{Name: "jobs", Driver: "bridge"})
			r.Isolation.Zones = append(r.Isolation.Zones, release.Zone{Name: "jobs", Network: "jobs", Reach: []release.Reach{{Nets: "8.8.8.8"}}})
		}, "zone jobs: opening 8.8.8.8/32"},
		"required and nets": {IsolationPolicy{Required: true}, func(r *release.Release) {
			*r = *zoned("10.0.0.0/8")
			r.Isolation.Zones = nil
		}, "network ep is in no isolation zone"},
	} {
		r := zoned()
		c.change(r)
		p := Policy{Images: []string{"reg.test/"}, HostNetwork: true, NetworkDrivers: []string{"macvlan"}, Isolation: c.policy}
		err := p.check(r)
		if (err == nil) != (c.reason == "") || err != nil && !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestIsolationPolicySettings(t *testing.T) {
	read := func(text string) (*Policy, error) {
		var p Policy
		dec := json.NewDecoder(bytes.NewReader([]byte(text)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			return nil, err
		}
		return &p, p.validate()
	}
	p, err := read(`{"images": [], "isolation": {"required": true, "open_nets": ["10.1.2.0/24", "192.0.2.7/32"]}}`)
	if err != nil || !p.Isolation.Required || len(p.Isolation.OpenNets) != 2 {
		t.Errorf("%+v, %v", p, err)
	}
	if p, err := read(`{"images": []}`); err != nil || p.Isolation.Required || p.Isolation.OpenNets != nil {
		t.Errorf("without isolation: %+v, %v", p, err)
	}
	for _, text := range []string{
		`{"isolation": {"requires": true}}`,
		`{"isolation": {"required": "yes"}}`,
		`{"isolation": {"open_nets": "10.0.0.0/8"}}`,
		`{"isolation": {"open_nets": ["10.1.2.3/24"]}}`,
		`{"isolation": {"open_nets": ["10.1.2.3"]}}`,
		`{"isolation": {"open_nets": ["fd00::/8"]}}`,
		`{"isolation": {"open_nets": ["10.0.0.0/8 "]}}`,
	} {
		if _, err := read(text); err == nil {
			t.Errorf("%s: accepted", text)
		}
	}
	def, err := DefaultPolicy()
	if err != nil || def.Isolation.Required {
		t.Errorf("the default policy requires isolation, or is unreadable: %v", err)
	}
}

func TestIsolationRefused(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		running(w)
		g := w.fleet.Status().Generation
		r := sample("2")
		r.Networks = append(r.Networks, release.Network{Name: "ep", Driver: "bridge", Options: map[string]string{"com.docker.network.bridge.name": "htc-ep0"}})
		r.Components[1].Network = "ep"
		r.Isolation = &release.Isolation{Zones: []release.Zone{{Name: "ep", Network: "ep", Reach: []release.Reach{{Resolvers: true}}}}}
		w.want(r)
		w.until("a refusal", 5*time.Minute, func() bool {
			st := w.fleet.Status()
			return w.runs("ep", "1") && strings.Contains(st.Refused, "does not support yet") && st.Generation == g
		})
	})
}

func TestIsolationRequired(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.cfg.Allow.Isolation.Required = true
		w.want(sample("1"))
		w.start(0)
		w.until("a refusal", 5*time.Minute, func() bool {
			st := w.fleet.Status()
			return st != nil && strings.Contains(st.Refused, "has no isolation, which this machine requires")
		})
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if len(w.docker.log) != 0 {
			t.Errorf("did %v", w.docker.log)
		}
	})
}
