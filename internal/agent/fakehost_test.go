package agent

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/internal/isolation"
)

// fakeHost is the host's nftables, routes, name servers and lookups for the
// isolator. Its state is guarded by the fake Docker's lock, so that its loads
// are in the log of changes, in order.
type fakeHost struct {
	docker *fakeDocker
	rules  *isolation.Rules // what the kernel has
	loads  []fakeLoad
	noLoad string                  // why rules cannot be loaded
	names  map[string][]netip.Addr // what lookups give
	looked map[string]int          // lookups made, by name
}

// fakeLoad is one load, and the components that ran during it, as
// "name image".
type fakeLoad struct {
	rules   *isolation.Rules
	running []string
}

func newFakeHost(d *fakeDocker) *fakeHost {
	return &fakeHost{docker: d, names: map[string][]netip.Addr{}, looked: map[string]int{}}
}

// use makes the isolator use h.
func (h *fakeHost) use(i *isolator) {
	i.kernel, i.follow = h, nil
	began := time.Now()
	i.uptime = func() time.Duration { return time.Since(began) }
	i.network = func() (isolation.Network, error) {
		return isolation.Network{Gateways: []netip.Addr{netip.MustParseAddr("192.168.1.1")}}, nil
	}
	i.resolvers = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("192.168.1.1")} }
	i.lookup = func(_ context.Context, name string) []netip.Addr {
		h.docker.mu.Lock()
		defer h.docker.mu.Unlock()
		h.looked[name]++
		return slices.Clone(h.names[name])
	}
}

func (h *fakeHost) Load(r *isolation.Rules) error {
	h.docker.mu.Lock()
	defer h.docker.mu.Unlock()
	if h.noLoad != "" {
		return errors.New(h.noLoad)
	}
	var running []string
	for _, c := range h.docker.containers {
		if c.Running() {
			running = append(running, c.Labels[labelComponent]+" "+c.Image)
		}
	}
	slices.Sort(running)
	h.rules = r
	h.loads = append(h.loads, fakeLoad{rules: r, running: running})
	h.docker.log = append(h.docker.log, "nft load "+strings.Join(r.Bridges, ","))
	return nil
}

func (h *fakeHost) Has(r *isolation.Rules) (bool, error) {
	h.docker.mu.Lock()
	defer h.docker.mu.Unlock()
	return h.rules != nil && reflect.DeepEqual(h.rules, r), nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
