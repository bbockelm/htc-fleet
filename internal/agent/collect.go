package agent

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/htcondor/htc-fleet/internal/docker"
	"github.com/htcondor/htc-fleet/internal/panics"
)

const (
	agentSource = "agent" // this program's own log
	maxLogText  = 8 << 10
	// A source may write this much at once, and this much in a second for
	// ever. What is more is dropped, until a quarter of the burst is there
	// again.
	logBurst = 1 << 20
	logRate  = 16 << 10
	// quietAfter is how long a source must be silent before the number of
	// lines dropped is written down without waiting for the next line.
	quietAfter = 10 * time.Second
	// lastWords is how long a container that has ended is kept for the rest of
	// its output to be read.
	lastWords = 3 * time.Second
	// lossPause is the least time between two records of lost lines for the
	// same reason.
	lossPause = time.Hour
)

// collector reads the logs of this program and of the components into the
// spool. It never sees what jobs write. A nil collector does nothing.
type collector struct {
	docker  dockerAPI
	spool   *spool
	secrets *secrets
	trail   *trail
	log     *slog.Logger // does not lead here again
	wake    func()       // there is something to send
	losses  tally
	ownLost atomic.Int64

	own    chan ownLine
	ctx    context.Context //nolint:containedctx // ends with Run, not with a call
	cancel context.CancelFunc
	wg     sync.WaitGroup

	panics panics.Limiter

	mu        sync.Mutex
	followers map[string]*follower // by container
	gates     map[string]*gate     // by source
	present   map[string]bool      // components that have a container
	trouble   string
	windows   bool // the log of the Windows service comes here too
}

type ownLine struct {
	at   time.Time
	text string
}

type follower struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
	ended  time.Time
}

// gate limits the rate of one source. It goes by the time that lines carry, so
// that reading old ones is the same as having read them when they were new.
type gate struct {
	left    float64
	last    time.Time
	shut    bool
	dropped int64
	at      time.Time // of the last line dropped
	noticed time.Time // when that was, here
	from    string    // the container
}

// pass reports whether a line may go on.
func (g *gate) pass(at time.Time, size int) bool {
	if d := at.Sub(g.last); d > 0 {
		if g.last.IsZero() {
			d = time.Hour
		}
		g.left, g.last = min(logBurst, g.left+d.Seconds()*logRate), at
	} else {
		g.last = at // the clock was set back
	}
	if g.left < float64(size) {
		g.shut = true
	} else if g.left >= logBurst/4 {
		g.shut = false
	}
	if g.shut {
		return false
	}
	g.left -= float64(size)
	return true
}

// loss counts lines that are gone for one reason.
type loss struct {
	source, why string
	lines       int64
	told        time.Time
}

func newCollector(cfg *Config, d dockerAPI, hidden *secrets, t *trail, log *slog.Logger, wake func()) (*collector, error) {
	c := &collector{
		docker: d, secrets: hidden, trail: t, log: log, wake: wake, own: make(chan ownLine, 1000),
		followers: map[string]*follower{}, gates: map[string]*gate{}, losses: tally{list: map[string]*loss{}},
		windows: cfg.wslDir != "",
	}
	var err error
	c.spool, err = openSpool(cfg, func(source string, lines int64) { c.losses.add(source, "no room was left to keep them", lines) })
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.start("keeping the agent's log", c.keepOwn)
	if c.windows && err == nil {
		c.start("reading the Windows log", func() { c.readWindows(cfg.wslDir, cfg.runDir) })
	}
	return c, err
}

// start runs work until it returns. If it panics it starts again: the lines
// that it reads wait meanwhile, or are counted as lost.
func (c *collector) start(what string, work func()) {
	c.wg.Go(func() {
		for c.ctx.Err() == nil {
			err := panics.Catch(what, func() error {
				work()
				return nil
			})
			if err == nil {
				return
			}
			c.panics.Log(c.log, err)
			sleep(c.ctx, quietAfter)
		}
	})
}

// close stops reading. What was read is on disk.
func (c *collector) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.cancel()
	c.mu.Unlock()
	c.wg.Wait()
	c.mu.Lock()
	for source := range c.gates {
		c.admit(source)
	}
	c.mu.Unlock()
	c.losses.tell(c.trail, true)
	if err := c.spool.close(); err != nil {
		c.log.Error("could not save the logs", "error", err)
	}
}

// Write takes one record of this program's own log. It does not wait.
func (c *collector) Write(p []byte) (int, error) {
	line := ownLine{time.Now(), string(bytes.TrimRight(p, "\n"))}
	select {
	case c.own <- line:
	default:
		c.ownLost.Add(1)
	}
	return len(p), nil
}

// keepOwn stores this program's own lines, and looks after what needs to be
// done now and then.
func (c *collector) keepOwn() {
	tick := time.NewTicker(quietAfter)
	defer tick.Stop()
	for {
		select {
		case line := <-c.own:
			c.take(agentSource, "", docker.LogLine{Time: line.at, Text: line.text})
		case <-tick.C:
			c.tidy()
			if lost := c.ownLost.Swap(0); lost > 0 {
				c.losses.add(agentSource, "there were too many", lost)
			}
			c.losses.tell(c.trail, false)
		case <-c.ctx.Done():
			for {
				select {
				case line := <-c.own:
					c.take(agentSource, "", docker.LogLine{Time: line.at, Text: line.text})
				default:
					return
				}
			}
		}
	}
}

// tidy writes down the lines that quiet sources dropped, and deletes the logs
// of components that are gone.
func (c *collector) tidy() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for source, g := range c.gates {
		if time.Since(g.noticed) >= quietAfter {
			c.admit(source)
		}
	}
	keep := func(name string) bool {
		return name == agentSource || name == windowsSource && c.windows || c.present[name]
	}
	if err := c.spool.forget(keep); err != nil {
		c.log.Error("could not delete old logs", "error", err)
	}
}

// take puts a line into the spool, unless its source writes too much.
func (c *collector) take(source, container string, l docker.LogLine) {
	text := cut(c.secrets.hide(strings.ToValidUTF8(l.Text, "�")), maxLogText)
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.gates[source]
	if g == nil {
		g = &gate{}
		c.gates[source] = g
	}
	if !g.pass(l.Time, len(text)+64) {
		g.dropped++
		g.at, g.noticed, g.from = l.Time, time.Now(), container
		return
	}
	c.admit(source)
	c.store(source, storedLine{Container: container, Time: l.Time, Text: text})
}

// admit writes down how many lines of a source were dropped. c.mu is held.
func (c *collector) admit(source string) {
	g := c.gates[source]
	if g.dropped == 0 {
		return
	}
	n := g.dropped
	g.dropped = 0
	c.store(source, storedLine{Container: g.from, Time: g.at,
		Text: fmt.Sprintf("[htc-zygote: %d lines were dropped here, because there were too many]", n)})
	c.losses.add(source, "there were too many", n)
}

// store keeps a line. c.mu is held.
func (c *collector) store(source string, l storedLine) {
	problem := ""
	if err := c.spool.add(source, l); err != nil {
		problem = err.Error()
		c.losses.add(source, "they could not be saved", 1)
	} else {
		c.wake()
	}
	if problem != c.trouble {
		c.trouble = problem
		if problem != "" {
			c.log.Error("logs cannot be saved", "error", problem)
		}
	}
}

// tally counts lost lines until they are recorded.
type tally struct {
	mu    sync.Mutex
	list  map[string]*loss
	order []*loss // as they first came
	// event is recorded, with their number as unit: auditLogsLost and Lines if
	// empty.
	event, unit string
}

func (t *tally) add(source, why string, lines int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	l := t.list[source+why]
	if l == nil {
		l = &loss{source: source, why: why}
		t.list[source+why] = l
		t.order = append(t.order, l)
	}
	l.lines += lines
}

// tell records the losses in the audit trail, in the order they first came:
// each kind at once, and then no more than once an hour, unless this is the end.
func (t *tally) tell(trail *trail, end bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.order {
		if l.lines == 0 || !end && !l.told.IsZero() && time.Since(l.told) < lossPause {
			continue
		}
		trail.record(cmp.Or(t.event, auditLogsLost), audit.AppEvent{Subject: l.source, Error: l.why, Details: map[string]any{cmp.Or(t.unit, "Lines"): l.lines}})
		l.lines, l.told = 0, time.Now()
	}
}

// watch reads the logs of these containers from now on, until each ends.
func (c *collector) watch(boxes []*box) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return
	}
	here := map[string]bool{}
	c.present = map[string]bool{}
	for _, b := range boxes {
		here[b.ID], c.present[b.name] = true, true
		if b.State != "created" {
			c.follow(b)
		}
	}
	for id, f := range c.followers {
		if !here[id] && f.over() {
			delete(c.followers, id)
		}
	}
}

func (f *follower) over() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

// follow returns the follower of a container, and starts one if there is none
// or the last one lost its connection. c.mu is held.
func (c *collector) follow(b *box) *follower {
	f := c.followers[b.ID]
	if f != nil && (!f.over() || f.err == nil && !b.Running() || time.Since(f.ended) < 5*time.Second) {
		return f
	}
	ctx, cancel := context.WithCancel(c.ctx)
	f = &follower{cancel: cancel, done: make(chan struct{})}
	c.followers[b.ID] = f
	c.wg.Go(func() {
		defer cancel()
		defer close(f.done)
		// A panic loses the connection, as an error does.
		err := panics.Catch("reading a log", func() error {
			return c.docker.Follow(ctx, b.ID, c.spool.resume(b.name, b.ID), func(l docker.LogLine) { c.take(b.name, b.ID, l) })
		})
		c.panics.Log(c.log, err)
		if err != nil && !docker.IsNotFound(err) && ctx.Err() == nil {
			f.err = err
			c.log.Warn("lost the connection to a log", "component", b.name, "error", err)
		}
		f.ended = time.Now()
	})
	return f
}

// finish waits a moment until everything that a stopped container wrote has
// been read. It is about to be removed, and its log with it.
func (c *collector) finish(ctx context.Context, b *box) {
	if c == nil || b.State == "created" {
		return
	}
	f := func() *follower {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.ctx.Err() != nil {
			return nil
		}
		return c.follow(b)
	}()
	if f == nil {
		return
	}
	limit := time.NewTimer(lastWords)
	defer limit.Stop()
	select {
	case <-f.done:
	case <-limit.C:
	case <-ctx.Done():
	}
	f.cancel()
}
