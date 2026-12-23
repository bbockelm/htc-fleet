package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/htcondor/htc-fleet/internal/agent/isolatechild"
	"github.com/htcondor/htc-fleet/internal/isolation"
)

// isoGuard is the agent's side of the isolation. A process of its own, htc-zygote
// isolate, keeps it with an isolator; isoGuard tells the process what to
// isolate, starts it again when it fails, and keeps what it says for the
// engine. While the process is down, or a new one has not made a pass yet,
// the isolation is not in effect and the report is withdrawn; the rules in
// the kernel stay.
//
// It writes the report run/host/isolation after each pass that leaves the
// kernel with the rules, and deletes it when a pass does not:
//
//	Time = <seconds since boot>
//	BlockedNets = "<the IPv4 networks a zone never reaches, as isolation.Rules.BlockedText>"
//	Gateways = "<the host's IPv4 gateways>"
//	BlockedNets6 = "<the IPv6 networks, as isolation.Rules.BlockedText6>"
//	Gateways6 = "<the host's IPv6 gateways, as ADDRESS%INTERFACE>"
//
// Before it asks for any rules, it writes the marker, tableMarker; it deletes
// the marker once the process has deleted the table.
type isoGuard struct {
	log      *slog.Logger
	wake     func()               // the engine, when what it sees changes
	uptime   func() time.Duration // for the report's Time, as /proc/uptime
	report   string               // the report's path
	tmpDir   string
	marker   string
	stateDir string
	sup      *isolatechild.Supervisor

	mu      sync.Mutex
	want    *isolated // as the engine last said
	gen     uint64    // counts the changes of want
	decided bool      // the engine has said what it wants
	alive   bool      // a process has begun, and not failed since
	// down is why the last process failed, until one makes a pass.
	down string
	// unsent is why what is wanted is not sent: the marker could not be
	// written, or it is too long.
	unsent string
	passes uint64 // of the process, as it last said
	// As the process last said.
	ready      string
	problem    string
	impossible bool
	troubled   string    // the problem, as trouble last gave it
	since      time.Time // of troubled
}

func newIsoGuard(files *shared, log *slog.Logger, wake func()) *isoGuard {
	g := &isoGuard{
		log: log, wake: wake, uptime: sinceBoot,
		report: filepath.Join(files.run, "host", "isolation"), tmpDir: files.run,
		marker: tableMarker(files.state), stateDir: files.state,
	}
	g.sup = isolatechild.NewSupervisor(inProcess(nil), log)
	g.sup.Program = programVersion()
	g.sup.Want, g.sup.Hello, g.sup.Status, g.sup.Down = g.message, g.hello, g.status, g.failed
	return g
}

// run keeps the process running until ctx ends. The process then ends; the
// rules and the report stay.
func (g *isoGuard) run(ctx context.Context) { g.sup.Run(ctx) }

// set says what is to be isolated now; nil: nothing, and the table goes.
func (g *isoGuard) set(want *isolated) {
	g.mu.Lock()
	first := !g.decided
	g.decided = true
	if want.same(g.want) && !first {
		g.mu.Unlock()
		return
	}
	if g.want == nil && want != nil && g.alive {
		// The process runs; a failure of an earlier one is not this
		// isolation's.
		g.down = ""
	}
	g.want = want
	g.gen++
	g.settle()
	g.mu.Unlock()
	g.sup.Changed()
}

// inEffect says whether the kernel has rules made with the zones of the
// goal's plan, and if not, why.
func (g *isoGuard) inEffect(key string) (bool, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	// A process that was not told what is wanted may be ready with what it
	// was told before.
	if g.down == "" && g.unsent == "" && g.ready == key {
		return true, ""
	}
	if problem, _ := g.current(); problem != "" {
		return false, "the isolation of its networks is not in place: " + problem
	}
	return false, "waiting for the isolation of its networks"
}

// trouble is why the rules that are wanted are not in the kernel, or the
// table that is not wanted is, if so, and whether that is because this host
// cannot have them at all.
func (g *isoGuard) trouble() (problem string, impossible bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.current()
}

// troubledSince is when the problem began: no pass has left the kernel with
// the rules since.
func (g *isoGuard) troubledSince() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.since
}

// current is trouble's answer. g.mu is held.
func (g *isoGuard) current() (string, bool) {
	switch {
	case g.down != "" && (g.want != nil || g.marked()):
		return "the process that keeps the isolation " + g.down, false
	case g.unsent != "" && g.want != nil:
		return g.unsent, false
	}
	return g.problem, g.impossible
}

// settle notes when the problem began, and wakes the engine when it changes.
// g.mu is held.
func (g *isoGuard) settle() {
	problem, _ := g.current()
	if problem == g.troubled {
		return
	}
	if g.troubled == "" {
		g.since = time.Now()
	}
	g.troubled = problem
	g.wake()
}

// marked says whether the table may be in the kernel.
func (g *isoGuard) marked() bool {
	_, err := os.Stat(g.marker)
	return !errors.Is(err, os.ErrNotExist)
}

// message is the Supervisor's Want: what is wanted, once the engine has said.
// The marker is written before anything is.
func (g *isoGuard) message() (isolatechild.Want, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.decided {
		return isolatechild.Want{}, false
	}
	want := isolatechild.Want{Gen: g.gen, Isolated: wireOf(g.want), Table: true}
	if err := isolatechild.WantFits(want); err != nil {
		return g.refuse("what is to be isolated is too large: " + err.Error())
	}
	want.Table = g.marked()
	if g.want != nil && !want.Table {
		if err := writeFile(g.stateDir, g.marker, []byte("inet "+isolation.Table+"\n"), 0o600); err != nil {
			return g.refuse("could not note that the table is loaded: " + err.Error())
		}
		want.Table = true
	}
	g.unsent = ""
	g.settle()
	return want, true
}

// refuse notes why what is wanted is not sent; the process keeps what it
// has. g.mu is held.
func (g *isoGuard) refuse(problem string) (isolatechild.Want, bool) {
	if problem != g.unsent {
		g.log.Error("the isolation of the release's networks is not in place", "error", problem)
	}
	g.unsent = problem
	g.settle()
	return isolatechild.Want{}, false
}

// hello is the Supervisor's: a process has begun.
func (g *isoGuard) hello() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.alive, g.passes = true, 0
	if g.want == nil && !g.marked() {
		g.down = "" // there is nothing for it to do
		g.settle()
	}
}

// status is the Supervisor's: what the process says. Until a new process has
// made a pass, the failure of the last one stands.
func (g *isoGuard) status(st *isolatechild.Status) {
	var text string
	if r := st.Report; r != nil {
		text = fmt.Sprintf("Time = %.2f\nBlockedNets = %q\nGateways = %q\nBlockedNets6 = %q\nGateways6 = %q\n",
			g.uptime().Seconds(), r.BlockedNets, r.Gateways, r.BlockedNets6, r.Gateways6)
	}
	taken, pass := g.take(st)
	switch {
	case !taken:
	case st.Withdrawn:
		g.withdraw()
	case text != "" && pass:
		// Only then: the report's Time is that of a pass.
		if err := writeFile(g.tmpDir, g.report, []byte(text), 0o644); err != nil {
			g.log.Error("could not write the isolation report", "error", err)
		}
	}
}

// take keeps what the process says, and says whether it did, and whether the
// process has made a pass since it last said something.
func (g *isoGuard) take(st *isolatechild.Status) (taken, pass bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.down != "" && st.Passes == 0 {
		return false, false
	}
	pass = st.Passes != g.passes
	g.passes = st.Passes
	news := g.down != "" || g.ready != st.Ready
	g.down = ""
	g.ready, g.problem, g.impossible = st.Ready, st.Problem, st.Impossible
	if !st.Table && st.Gen == g.gen && g.want == nil && g.decided {
		if err := os.Remove(g.marker); err != nil && !errors.Is(err, os.ErrNotExist) {
			g.log.Error("could not delete the isolation table's marker", "error", err)
		}
	}
	g.settle()
	if news {
		g.wake()
	}
	return true, pass
}

// failed is the Supervisor's Down: the process has failed, and the isolation
// is not in effect until a new one makes a pass.
func (g *isoGuard) failed(why string) {
	g.withdraw()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.alive, g.down, g.ready = false, why, ""
	g.problem, g.impossible = "", false
	g.settle()
	g.wake()
}

func (g *isoGuard) withdraw() {
	if err := os.Remove(g.report); err != nil && !errors.Is(err, os.ErrNotExist) {
		g.log.Error("could not delete the isolation report", "error", err)
	}
}

// inProcess runs the isolation in a goroutine, through the same protocol as
// the process: where there is no process for it, and in tests. setup, if set,
// changes the isolator first.
func inProcess(setup func(*isolator)) isolatechild.Launch {
	return func(ctx context.Context) (*isolatechild.Child, error) {
		ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		done := make(chan struct{})
		var served error
		go func() {
			defer close(done)
			defer cancel()
			served = serveIsolation(ctx, inR, outW, setup, nil, 0)
			_ = outW.Close()
			_ = inR.Close()
		}()
		return &isolatechild.Child{
			In: inW, Out: outR, Done: done,
			Kill: func() {
				cancel()
				_ = inR.CloseWithError(errKilled)
				_ = outW.CloseWithError(errKilled)
			},
			Err: func() error {
				<-done
				return served
			},
		}, nil
	}
}

var errKilled = errors.New("killed")
