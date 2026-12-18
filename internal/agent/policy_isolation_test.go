package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/release"
)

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
