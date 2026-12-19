package isolation

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"

	"github.com/bbockelm/htc-fleet/internal/panics"
)

// fakeKernel keeps the last rules loaded, as the kernel keeps its table.
type fakeKernel struct {
	mu      sync.Mutex
	table   *Rules
	loads   int
	loadErr error
	hasErr  error
	lose    bool // a load leaves nothing, as if something deleted it at once
	panics  bool // a load panics
}

func (k *fakeKernel) Load(r *Rules) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.panics {
		panic("the kernel's answer made no sense")
	}
	if k.loadErr != nil {
		return k.loadErr
	}
	k.loads++
	if !k.lose {
		k.table = r
	}
	return nil
}

func (k *fakeKernel) Has(r *Rules) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.table != nil && reflect.DeepEqual(k.table, r), k.hasErr
}

func (k *fakeKernel) set(f func(*fakeKernel)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	f(k)
}

func (k *fakeKernel) count() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.loads
}

// inputs gives a spec whose gateway the test changes.
type inputs struct {
	mu      sync.Mutex
	gateway string
	err     error
	panics  bool
	calls   int
}

// element is s[i], for a panic of the runtime's own.
func element(s []Gateway, i int) Gateway { return s[i] }

func (in *inputs) spec(context.Context) (*Spec, error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.calls++
	if in.panics {
		_ = element(nil, 3) // index out of range
	}
	if in.err != nil {
		return nil, in.err
	}
	return &Spec{
		Zones:   []Zone{{Name: "jobs", Bridges: []string{"chtc-jobs0"}}},
		Network: Network{Gateways: []Gateway{{Interface: "eth0", Addr: netip.MustParseAddr(in.gateway)}}},
	}, nil
}

func (in *inputs) set(f func(*inputs)) {
	in.mu.Lock()
	defer in.mu.Unlock()
	f(in)
}

// run is a Keeper running in a bubble, with what it reported.
type run struct {
	k            *Keeper
	kernel       *fakeKernel
	in           *inputs
	changes      chan struct{} // the current subscription's
	subs         int           // how many subscriptions were made
	subErr       error         // what the next subscription fails with
	subPanic     bool          // the next subscription panics
	reportPanics bool          // Report panics
	stop         context.CancelFunc
	done         chan error

	mu      sync.Mutex
	reports []Status
	fails   []error
}

func start(t *testing.T, kernel *fakeKernel) *run {
	t.Helper()
	r := &run{kernel: kernel, in: &inputs{gateway: "192.0.2.1"}, done: make(chan error, 1)}
	r.k = NewKeeper(kernel, r.in.spec)
	r.k.Watch = func(context.Context) (Changes, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.subPanic {
			r.subPanic = false
			panic("no socket")
		}
		if r.subErr != nil {
			return nil, r.subErr
		}
		r.subs++
		r.changes = make(chan struct{}, 1)
		return &fakeSub{c: r.changes}, nil
	}
	r.k.Report = func(s Status) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.reportPanics {
			panic("cannot report")
		}
		r.reports = append(r.reports, s)
	}
	r.k.Fail = func(err error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.fails = append(r.fails, err)
	}
	ctx, stop := context.WithCancel(t.Context())
	r.stop = stop
	go func() { r.done <- r.k.Run(ctx) }()
	synctest.Wait()
	return r
}

func (r *run) end(t *testing.T) {
	t.Helper()
	r.stop()
	if err := <-r.done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run returned %v", err)
	}
}

func (r *run) counts() (reports, fails int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reports), len(r.fails)
}

func (r *run) last() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reports[len(r.reports)-1]
}

func (r *run) news() {
	r.mu.Lock()
	c := r.changes
	r.mu.Unlock()
	c <- struct{}{}
	synctest.Wait()
}

// fakeSub is a subscription whose channel the test closes.
type fakeSub struct{ c chan struct{} }

func (f *fakeSub) Changes() <-chan struct{} { return f.c }
func (f *fakeSub) Err() error               { return errors.New("recvmsg: EBADF") }
func (f *fakeSub) Close()                   {}

func TestKeeperLoadsAndFollows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		kernel := &fakeKernel{}
		r := start(t, kernel)
		defer r.end(t)
		if kernel.count() != 1 || !r.last().Loaded {
			t.Fatalf("the first pass: %d loads, %+v", kernel.count(), r.last())
		}

		// Nothing changed: a pass compares and reports, and loads nothing.
		r.news()
		if n, _ := r.counts(); kernel.count() != 1 || n != 2 || r.last().Loaded {
			t.Errorf("a pass without change: %d loads, %d reports", kernel.count(), n)
		}

		// A new gateway: loaded at once on news.
		r.in.set(func(in *inputs) { in.gateway = "192.0.2.2" })
		r.news()
		if kernel.count() != 2 || !r.last().Loaded || r.last().Rules.Gateways[0] != netip.MustParseAddr("192.0.2.2") {
			t.Errorf("a new gateway: %d loads, %+v", kernel.count(), r.last())
		}

		// Something else replaced the table: loaded again at the next tick.
		kernel.set(func(k *fakeKernel) { k.table = &Rules{} })
		time.Sleep(Check)
		synctest.Wait()
		if kernel.count() != 3 || !r.last().Loaded {
			t.Errorf("after a change in the kernel: %d loads", kernel.count())
		}

		// Poke asks for a pass.
		r.in.set(func(in *inputs) { in.gateway = "192.0.2.3" })
		r.k.Poke()
		synctest.Wait()
		if kernel.count() != 4 {
			t.Errorf("after Poke: %d loads", kernel.count())
		}
		if _, fails := r.counts(); fails != 0 {
			t.Errorf("%d failures", fails)
		}
	})
}

func TestKeeperKeepsWhatItFinds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		kernel := &fakeKernel{}
		r := start(t, kernel)
		r.end(t)
		// A later run, as after a restart, finds the rules in place.
		r = start(t, kernel)
		defer r.end(t)
		if kernel.count() != 1 || r.last().Loaded {
			t.Errorf("a later run loaded the same rules again: %d loads", kernel.count())
		}
	})
}

func TestKeeperFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		kernel := &fakeKernel{loadErr: errors.New("EPERM")}
		r := start(t, kernel)
		defer r.end(t)
		if reports, fails := r.counts(); reports != 0 || fails != 1 {
			t.Fatalf("a load that fails: %d reports, %d failures", reports, fails)
		}

		// After a failure, news waits for the next tick.
		r.news()
		if _, fails := r.counts(); fails != 1 {
			t.Errorf("news after a failure made a pass: %d failures", fails)
		}
		time.Sleep(Check)
		synctest.Wait()
		if _, fails := r.counts(); fails != 2 {
			t.Errorf("the tick after a failure: %d failures", fails)
		}

		// Rules that do not stay loaded are a failure.
		kernel.set(func(k *fakeKernel) { k.loadErr, k.lose = nil, true })
		time.Sleep(Check)
		synctest.Wait()
		r.mu.Lock()
		last := r.fails[len(r.fails)-1]
		r.mu.Unlock()
		if !strings.Contains(last.Error(), "does not list them") {
			t.Errorf("rules that do not stay: %v", last)
		}

		// So is a spec that cannot be made.
		kernel.set(func(k *fakeKernel) { k.lose = false })
		r.in.set(func(in *inputs) { in.err = errors.New("no routes") })
		time.Sleep(Check)
		synctest.Wait()
		r.mu.Lock()
		last = r.fails[len(r.fails)-1]
		r.mu.Unlock()
		if last.Error() != "no routes" {
			t.Errorf("inputs that fail: %v", last)
		}

		// And then it recovers.
		r.in.set(func(in *inputs) { in.err = nil })
		time.Sleep(Check)
		synctest.Wait()
		r.mu.Lock()
		recovered := len(r.reports) > 0 && r.reports[0].Loaded
		r.mu.Unlock()
		if !recovered || kernel.count() != 2 {
			t.Errorf("no recovery: %d loads", kernel.count())
		}
	})
}

func TestKeeperReadFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A table that cannot be read is loaded; one that cannot be read
		// once loaded is a failure.
		kernel := &fakeKernel{hasErr: errors.New("ENOENT")}
		r := start(t, kernel)
		defer r.end(t)
		if reports, fails := r.counts(); kernel.count() != 1 || reports != 0 || fails != 1 {
			t.Errorf("%d loads, %d reports, %d failures", kernel.count(), reports, fails)
		}
		kernel.set(func(k *fakeKernel) { k.hasErr = nil })
		time.Sleep(Check)
		synctest.Wait()
		if reports, _ := r.counts(); kernel.count() != 1 || reports != 1 {
			t.Errorf("once it can be read: %d loads, %d reports", kernel.count(), reports)
		}
	})
}

// TestKeeperWhenNewsStops: a subscription that stops withdraws the report,
// as the guard does when it cannot read its sockets, until the next tick
// subscribes again and looks.
func TestKeeperWhenNewsStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		kernel := &fakeKernel{}
		r := start(t, kernel)
		defer r.end(t)
		r.mu.Lock()
		close(r.changes)
		r.mu.Unlock()
		synctest.Wait()
		reports, fails := r.counts()
		if reports != 1 || fails != 1 {
			t.Fatalf("after news stopped: %d reports, %d failures", reports, fails)
		}
		r.mu.Lock()
		last := r.fails[0]
		r.mu.Unlock()
		if !strings.Contains(last.Error(), "no longer followed") || !strings.Contains(last.Error(), "EBADF") {
			t.Errorf("the failure: %v", last)
		}

		// A subscription that cannot be made is a failure too.
		r.mu.Lock()
		r.subErr = errors.New("EPERM")
		r.mu.Unlock()
		time.Sleep(Check)
		synctest.Wait()
		if reports, fails := r.counts(); reports != 1 || fails != 2 {
			t.Errorf("without a subscription: %d reports, %d failures", reports, fails)
		}

		r.mu.Lock()
		r.subErr = nil
		r.mu.Unlock()
		time.Sleep(Check)
		synctest.Wait()
		r.mu.Lock()
		subs := r.subs
		r.mu.Unlock()
		if reports, _ := r.counts(); reports != 2 || subs != 2 {
			t.Errorf("at the tick: %d reports, %d subscriptions", reports, subs)
		}
		r.news()
		if reports, _ := r.counts(); reports != 3 {
			t.Errorf("news on the new subscription made no pass: %d reports", reports)
		}
	})
}

// endingSub is a subscription whose context ends, and whose channel closes
// as a Watcher's does then, just before the Keeper waits on it: both are
// ready when it selects.
type endingSub struct {
	c    chan struct{}
	stop context.CancelFunc
	once sync.Once
}

func (e *endingSub) Changes() <-chan struct{} {
	e.once.Do(func() { e.stop(); close(e.c) })
	return e.c
}
func (e *endingSub) Err() error { return nil }
func (e *endingSub) Close()     {}

// TestKeeperStopsQuietly: news that stops because the Keeper is stopping is
// no failure.
func TestKeeperStopsQuietly(t *testing.T) {
	for range 64 { // the select picks either at random
		synctest.Test(t, func(t *testing.T) {
			k := NewKeeper(&fakeKernel{}, (&inputs{gateway: "192.0.2.1"}).spec)
			var fails []error
			k.Fail = func(err error) { fails = append(fails, err) }
			ctx, stop := context.WithCancel(t.Context())
			k.Watch = func(context.Context) (Changes, error) {
				return &endingSub{c: make(chan struct{}), stop: stop}, nil
			}
			if err := k.Run(ctx); !errors.Is(err, context.Canceled) {
				t.Errorf("Run returned %v", err)
			}
			if len(fails) != 0 {
				t.Fatalf("failures while stopping: %v", fails)
			}
		})
	}
}

func TestKeeperWithoutWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		kernel := &fakeKernel{}
		k := NewKeeper(kernel, (&inputs{gateway: "192.0.2.1"}).spec)
		reports := 0
		k.Report = func(Status) { reports++ }
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- k.Run(ctx) }()
		synctest.Wait()
		time.Sleep(Check)
		synctest.Wait()
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Run returned %v", err)
		}
		if reports != 2 {
			t.Errorf("%d reports, want one at the start and one at the tick", reports)
		}
	})
}

func TestKeeperNeedsNewKeeper(t *testing.T) {
	if err := (&Keeper{}).Run(t.Context()); err == nil {
		t.Error("a Keeper not made with NewKeeper ran")
	}
}

// lastFail is the last failure, which must be a panic.
func (r *run) lastPanic(t *testing.T) *panics.Error {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.fails) == 0 {
		t.Fatal("no failure")
	}
	last := r.fails[len(r.fails)-1]
	p := panics.As(last)
	if p == nil {
		t.Fatalf("not a panic: %v", last)
	}
	return p
}

func TestKeeperPanicsFailThePass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		kernel := &fakeKernel{}
		r := start(t, kernel)
		defer r.end(t)
		check := func(what, part string) {
			t.Helper()
			time.Sleep(Check)
			synctest.Wait()
			if p := r.lastPanic(t); p.What != "a pass of the isolation" || !strings.Contains(fmt.Sprint(p.Value), part) || p.Stack == "" {
				t.Errorf("%s: %+v", what, p)
			}
		}
		r.in.set(func(in *inputs) { in.panics = true })
		check("a panic in the inputs", "index out of range")
		r.in.set(func(in *inputs) { in.panics, in.gateway = false, "192.0.2.9" }) // to be loaded
		kernel.set(func(k *fakeKernel) { k.panics = true })
		check("a panic in the kernel", "made no sense")
		kernel.set(func(k *fakeKernel) { k.panics = false })
		r.mu.Lock()
		r.reportPanics = true
		r.mu.Unlock()
		check("a panic in the report", "cannot report")
		r.mu.Lock()
		r.reportPanics = false
		r.mu.Unlock()

		// Then it works again.
		before, fails := r.counts()
		time.Sleep(Check)
		synctest.Wait()
		if after, failsAfter := r.counts(); after != before+1 || failsAfter != fails {
			t.Errorf("after the panics: %d reports, %d failures", after-before, failsAfter-fails)
		}
	})
}

func TestKeeperSubscriptionThatPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		kernel := &fakeKernel{}
		r := start(t, kernel)
		defer r.end(t)
		r.mu.Lock()
		close(r.changes) // following stops
		r.subPanic = true
		r.mu.Unlock()
		synctest.Wait()
		time.Sleep(Check)
		synctest.Wait()
		if p := r.lastPanic(t); p.What != "following changes" {
			t.Errorf("got %+v", p)
		}
		time.Sleep(Check)
		synctest.Wait()
		r.mu.Lock()
		subs := r.subs
		r.mu.Unlock()
		if subs != 2 {
			t.Errorf("it did not subscribe again: %d subscriptions", subs)
		}
	})
}

func TestReceive(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	news := 0
	reads := []error{nil, unix.ENOBUFS, nil}
	read := func() ([]netlink.Message, error) {
		if len(reads) == 0 {
			return nil, errors.New("EBADF")
		}
		err := reads[0]
		reads = reads[1:]
		return []netlink.Message{{}}, err
	}
	err := receive(ctx, read, func([]netlink.Message) bool { return true }, func() { news++ })
	if err == nil || err.Error() != "EBADF" || news != 3 {
		t.Errorf("got %v after %d news", err, news)
	}

	// A panic is a failure.
	err = receive(ctx, func() ([]netlink.Message, error) { return []netlink.Message{{}}, nil },
		func([]netlink.Message) bool { panic("a message that makes no sense") }, func() {})
	if p := panics.As(err); p == nil || p.What != "following the kernel's notifications" {
		t.Errorf("got %v", err)
	}

	// After the end, nothing is a failure.
	cancel()
	if err := receive(ctx, func() ([]netlink.Message, error) { return nil, errors.New("closed") }, nil, nil); err != nil {
		t.Errorf("got %v", err)
	}
}
