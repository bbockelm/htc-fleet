package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/internal/agent/isolatechild"
	"github.com/htcondor/htc-fleet/internal/isolation"
)

// fakeHost is the host's nftables, routes, name servers and lookups for the
// isolator. Its state is guarded by the fake Docker's lock, so that its loads
// are in the log of changes, in order.
type fakeHost struct {
	docker *fakeDocker
	rules  *isolation.Rules // what the kernel has
	loads  []fakeLoad
	noLoad string // why rules cannot be loaded
	// noLoadErr, if set, is the error of every load.
	noLoadErr error
	// holdRemove, if set, holds every deletion until it is closed.
	holdRemove chan struct{}
	// removes are the deletions of the table, and the components that ran
	// during each, as in loads.
	removes  [][]string
	noRemove string                   // why the table cannot be deleted
	names    map[string][]netip.Addr  // what lookups give
	looked   map[string]int           // lookups made, by name
	slow     map[string]time.Duration // how long a lookup of a name takes
	// panics makes loads and deletions panic; panicLookups is how many
	// lookups are to.
	panics       bool
	panicLookups int
	// news, if set before the agent starts, is what the isolator follows.
	news isolation.Changes
	// noStart, if set, is why the process that keeps the isolation cannot
	// be started; child is the last one started.
	noStart string
	child   *isolatechild.Child
	out     *hangingReader // the last one's output
	started int
	// holdLoad, if set, holds every look at the table until it is closed.
	holdLoad chan struct{}
}

// launch starts the process that keeps the isolation, in a goroutine that
// uses h.
func (h *fakeHost) launch(ctx context.Context) (*isolatechild.Child, error) {
	h.docker.mu.Lock()
	defer h.docker.mu.Unlock()
	if h.noStart != "" {
		return nil, errors.New(h.noStart)
	}
	if h.child != nil {
		select {
		case <-h.child.Done:
		default:
			h.docker.problems = append(h.docker.problems, "two processes keep the isolation at once")
		}
	}
	c, err := inProcess(h.use)(ctx)
	h.out = &hangingReader{r: c.Out, hung: make(chan struct{}), ended: c.Done}
	c.Out = h.out
	h.child = c
	h.started++
	return c, err
}

// hang makes the process that keeps the isolation say nothing more.
// h.docker.mu is held.
func (h *fakeHost) hang() { close(h.out.hung) }

// hangingReader is what the process says, until it hangs.
type hangingReader struct {
	r     io.Reader
	hung  chan struct{}
	ended <-chan struct{}
}

func (h *hangingReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	select {
	case <-h.hung:
		<-h.ended
		return 0, io.EOF
	default:
		return n, err
	}
}

// crash ends the process that keeps the isolation at once. h.docker.mu is
// held.
func (h *fakeHost) crash() {
	if h.child != nil {
		h.child.Kill()
	}
}

// fakeLoad is one load, and the components that ran during it, as
// "name image", or "name image on bridge" for one on a bridge that its
// network names.
type fakeLoad struct {
	rules   *isolation.Rules
	running []string
}

func newFakeHost(d *fakeDocker) *fakeHost {
	return &fakeHost{docker: d, names: map[string][]netip.Addr{}, looked: map[string]int{}, slow: map[string]time.Duration{}}
}

// use makes the isolator use h.
func (h *fakeHost) use(i *isolator) {
	i.kernel, i.follow = h, nil
	if h.news != nil {
		i.follow = func(context.Context) (isolation.Changes, error) { return h.news, nil }
	}
	i.network = func() (isolation.Network, error) {
		return isolation.Network{
			Gateways:  []isolation.Gateway{{Interface: "eth0", Addr: netip.MustParseAddr("192.168.1.1")}},
			Gateways6: []isolation.Gateway{{Interface: "eth0", Addr: netip.MustParseAddr("fe80::1")}},
		}, nil
	}
	i.resolvers = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("192.168.1.1")} }
	i.lookup = func(_ context.Context, name string) []netip.Addr {
		h.docker.mu.Lock()
		slow := h.slow[name]
		h.docker.mu.Unlock()
		time.Sleep(slow) // on the clock of the fake world
		h.docker.mu.Lock()
		defer h.docker.mu.Unlock()
		if h.panicLookups > 0 {
			h.panicLookups--
			panic("the fake resolver panics")
		}
		h.looked[name]++
		return slices.Clone(h.names[name])
	}
}

func (h *fakeHost) Load(r *isolation.Rules) error {
	h.docker.mu.Lock()
	defer h.docker.mu.Unlock()
	if h.panics {
		panic("the fake kernel panics")
	}
	if h.noLoadErr != nil {
		return h.noLoadErr
	}
	if h.noLoad != "" {
		return errors.New(h.noLoad)
	}
	h.rules = r
	h.loads = append(h.loads, fakeLoad{rules: r, running: h.running()})
	h.docker.log = append(h.docker.log, "nft load "+strings.Join(r.Bridges, ","))
	return nil
}

// running lists the containers that run, as in fakeLoad. h.docker.mu is
// held.
func (h *fakeHost) running() []string {
	var running []string
	for _, c := range h.docker.containers {
		if c.Running() {
			r := c.Labels[labelComponent] + " " + c.Image
			if c.bridge != "" {
				r += " on " + c.bridge
			}
			running = append(running, r)
		}
	}
	slices.Sort(running)
	return running
}

func (h *fakeHost) Remove(supersede []string) error {
	h.docker.mu.Lock()
	hold := h.holdRemove
	h.docker.mu.Unlock()
	if hold != nil {
		<-hold
	}
	h.docker.mu.Lock()
	defer h.docker.mu.Unlock()
	if h.panics {
		panic("the fake kernel panics")
	}
	if len(supersede) != 0 {
		h.docker.problems = append(h.docker.problems, "removed other tables too: "+strings.Join(supersede, ", "))
	}
	if h.noRemove != "" {
		return errors.New(h.noRemove)
	}
	h.rules = nil
	h.removes = append(h.removes, h.running())
	h.docker.log = append(h.docker.log, "nft remove")
	return nil
}

func (h *fakeHost) Has(r *isolation.Rules) (bool, error) {
	h.docker.mu.Lock()
	hold := h.holdLoad
	h.docker.mu.Unlock()
	if hold != nil {
		<-hold
	}
	h.docker.mu.Lock()
	defer h.docker.mu.Unlock()
	return h.rules != nil && reflect.DeepEqual(h.rules, r), nil
}

// uncovered lists the loads and deletions of the table during which a
// container ran on one of the isolated bridges, and the table left that bridge
// out. isolated are the bridges of the zones of the test's isolated releases;
// what runs on any other bridge, or on none, is not the table's. h.docker.mu
// is held.
func (h *fakeHost) uncovered(isolated ...string) []string {
	var out []string
	check := func(what string, have, running []string) {
		for _, r := range running {
			_, bridge, on := strings.Cut(r, " on ")
			if on && slices.Contains(isolated, bridge) && !slices.Contains(have, bridge) {
				out = append(out, fmt.Sprintf("%s without %s while %s ran", what, bridge, r))
			}
		}
	}
	for n, l := range h.loads {
		check(fmt.Sprintf("load %d", n+1), l.rules.Bridges, l.running)
	}
	for n, running := range h.removes {
		check(fmt.Sprintf("deletion %d", n+1), nil, running)
	}
	return out
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
