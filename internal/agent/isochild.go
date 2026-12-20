package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/bbockelm/htc-fleet/internal/agent/isolatechild"
	"github.com/bbockelm/htc-fleet/internal/panics"
	"github.com/bbockelm/htc-fleet/release"
	"github.com/bbockelm/htc-fleet/version"
)

// isolationStop is how long the isolation has to stop once its process is to
// end.
const isolationStop = 5 * time.Second

// programVersion is what the agent and the process that keeps the isolation
// must both be.
func programVersion() string { return version.Version + " " + version.Commit }

// RunIsolation is htc-zygote isolate, the process that keeps the isolation of
// the releases for the agent that started it. It reads what to isolate from
// in and writes what it does to out, until in ends or ctx does. The rules
// stay in the kernel.
func RunIsolation(ctx context.Context, in io.Reader, out io.Writer) error {
	confined := isolatechild.Confine()
	return serveIsolation(ctx, in, out, nil, confined, isolationStop)
}

// serveIsolation keeps the isolation, as RunIsolation; setup, if set, changes
// the isolator first. confined is why the process could not be confined. Once
// it is to end, it waits for the isolator to stop, for at most limit unless
// that is zero.
func serveIsolation(ctx context.Context, in io.Reader, out io.Writer, setup func(*isolator), confined error, limit time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := isolatechild.NewWriter(out, isolatechild.MaxMessage)
	if err := w.Send(isolatechild.Message{Hello: &isolatechild.Hello{Program: programVersion()}}); err != nil {
		return err
	}
	log := slog.New(isolatechild.NewLogHandler(w))
	if confined != nil {
		log.Error("could not confine the process that keeps the isolation", "error", confined)
	}
	changed := make(chan struct{}, 1)
	i := newIsolator(log, func() { notify(changed) })
	if setup != nil {
		setup(i)
	}
	running := make(chan struct{})
	go func() {
		defer close(running)
		i.run(ctx)
	}()
	// These may be goroutines of the agent: a panic ends the isolation, which
	// the agent starts again, and nothing else.
	failed := make(chan error, 2)
	go func() {
		err := panics.Catch("telling the agent", func() error { return i.tell(ctx, w, changed) })
		failed <- err
	}()
	go func() {
		err := panics.Catch("taking what the agent wants", func() error {
			return i.take(isolatechild.NewReader(in, isolatechild.MaxWant))
		})
		failed <- err
	}()
	var err error
	select {
	case <-ctx.Done():
	case err = <-failed:
		if errors.Is(err, io.EOF) {
			err = nil
		}
	}
	i.panics.Log(log, err)
	cancel()
	var late <-chan time.Time
	if limit > 0 {
		t := time.NewTimer(limit)
		defer t.Stop()
		late = t.C
	}
	select {
	case <-running:
	case <-late:
		err = errors.Join(err, errors.New("the isolation did not stop in time"))
	}
	return err
}

// take sets what the agent wants, until its input ends or is not a Want.
func (i *isolator) take(r *isolatechild.Reader) error {
	for {
		w, err := r.Want()
		if err != nil {
			return err
		}
		want := isolatedFrom(w.Isolated)
		i.mu.Lock()
		i.order, i.table = w.Gen, w.Table
		i.mu.Unlock()
		i.set(want)
		i.wake()
	}
}

// tell sends a status when anything it says changes, and says that the
// process is alive every HeartbeatEvery, as long as the isolator's lock can
// be taken. It returns once ctx ends or the agent cannot be told.
func (i *isolator) tell(ctx context.Context, w *isolatechild.Writer, changed <-chan struct{}) error {
	t := time.NewTicker(isolatechild.HeartbeatEvery)
	defer t.Stop()
	for {
		var m isolatechild.Message
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
			m.Status = i.status()
			m.Status.Cut()
		case <-t.C:
			m.Alive = i.status() != nil
		}
		if err := w.Send(m); err != nil {
			return err
		}
	}
}

// looked1 notes that the lookup of a host has finished, which tells the
// agent that the isolator is not stuck.
func (i *isolator) looked1() {
	i.mu.Lock()
	i.finished++
	i.mu.Unlock()
	i.wake()
}

// status is what the agent is told.
func (i *isolator) status() *isolatechild.Status {
	i.mu.Lock()
	defer i.mu.Unlock()
	st := &isolatechild.Status{Gen: i.order, Passes: i.passes, Lookups: i.finished, Ready: i.ready, Table: i.table,
		Report: i.shown, Withdrawn: i.withdrawn}
	if i.want != nil || i.clear {
		st.Problem, st.Impossible = i.problem, i.impossible
	}
	return st
}

// wireOf is what the process that keeps the isolation is told of want.
func wireOf(want *isolated) *isolatechild.Isolated {
	if want == nil {
		return nil
	}
	out := &isolatechild.Isolated{Key: want.key, Supersede: want.supersede, OpenNets: want.openNets}
	for _, r := range want.releases {
		w := isolatechild.Release{Key: r.key, Isolation: r.rel.Isolation, Bridges: map[string]string{}}
		for n := range r.rel.Isolation.Zones {
			z := &r.rel.Isolation.Zones[n]
			if bridge := r.rel.Bridge(z); bridge != "" {
				w.Bridges[z.Network] = bridge
			}
		}
		out.Releases = append(out.Releases, w)
	}
	return out
}

// isolatedFrom is what wireOf gave: each release has its isolation, and a
// bridge network for each zone whose network it had.
func isolatedFrom(w *isolatechild.Isolated) *isolated {
	if w == nil {
		return nil
	}
	out := &isolated{key: w.Key, supersede: w.Supersede, openNets: w.OpenNets}
	for _, r := range w.Releases {
		rel := &release.Release{Isolation: r.Isolation}
		for _, network := range slices.Sorted(maps.Keys(r.Bridges)) {
			rel.Networks = append(rel.Networks, release.Network{Name: network, Driver: "bridge",
				Options: map[string]string{bridgeOption: r.Bridges[network]}})
		}
		out.releases = append(out.releases, isolatedRelease{key: r.Key, rel: rel})
	}
	return out
}

// bridgeOption is the Docker network option that names the bridge.
const bridgeOption = "com.docker.network.bridge.name"
