// Package collectorrelay forwards the ads of an execution point's own
// condor_master and condor_startd to the pool's collectors, and records in a
// state file whether that works.
//
// The daemons advertise to the relay instead of the collector. It takes
// UPDATE_MASTER_AD, UPDATE_STARTD_AD, UPDATE_STARTD_AD_WITH_ACK,
// INVALIDATE_MASTER_ADS and INVALIDATE_STARTD_ADS, and passes each on at once
// as it came: a startd's public ad and its private ad, which holds the claim
// id, go on together in one message. It answers no queries.
//
// An ad that cannot be forwarded waits, and a newer ad of the same type and
// name takes its place; an invalidation drops the ads it names that wait.
// Each family of ads (the master's, the startd's) is tried again on its own,
// later each time it fails.
//
// When it is told to stop, the relay still forwards for Drain: what waits,
// and what comes in that time, such as the invalidations of a startd that
// stops with it, is tried once.
package collectorrelay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	cedarserver "github.com/htcondor/cedar/server"
	"github.com/htcondor/cedar/stream"

	"github.com/bbockelm/htc-fleet/internal/collectorrelay/relaystate"
)

// The families of ads.
const (
	FamilyMaster = relaystate.FamilyMaster
	FamilyStartd = relaystate.FamilyStartd
)

// State is what the relay says of its work, in its state file.
type State = relaystate.State

// UpstreamState is how forwarding to one collector goes.
type UpstreamState = relaystate.UpstreamState

// AdState is how forwarding one family of ads to one collector goes.
type AdState = relaystate.AdState

// command is what the relay does with a command it accepts.
type command struct {
	name       string
	family     string
	perm       string // the authorization level, as at a collector
	private    bool   // a private ad may follow the public one
	invalidate bool
	ack        bool // the sender waits for an acknowledgment
}

var accepted = map[int]command{
	commands.UPDATE_MASTER_AD:          {name: "UPDATE_MASTER_AD", family: FamilyMaster, perm: "ADVERTISE_MASTER"},
	commands.INVALIDATE_MASTER_ADS:     {name: "INVALIDATE_MASTER_ADS", family: FamilyMaster, perm: "ADVERTISE_MASTER", invalidate: true},
	commands.UPDATE_STARTD_AD:          {name: "UPDATE_STARTD_AD", family: FamilyStartd, perm: "ADVERTISE_STARTD", private: true},
	commands.UPDATE_STARTD_AD_WITH_ACK: {name: "UPDATE_STARTD_AD_WITH_ACK", family: FamilyStartd, perm: "ADVERTISE_STARTD", private: true, ack: true},
	commands.INVALIDATE_STARTD_ADS:     {name: "INVALIDATE_STARTD_ADS", family: FamilyStartd, perm: "ADVERTISE_STARTD", invalidate: true},
}

// commandName is cmd's name.
func commandName(cmd int) string {
	if k, ok := accepted[cmd]; ok {
		return k.name
	}
	if name := commands.GetCommandName(cmd); name != "" {
		return name
	}
	return fmt.Sprintf("command %d", cmd)
}

// Dialer connects to the collector at address and authenticates for
// command. The stream it returns is the caller's to close.
type Dialer func(ctx context.Context, address string, command int) (*stream.Stream, error)

// Options configures a Relay.
type Options struct {
	// Upstreams are the collectors' addresses. Required.
	Upstreams []string
	// Dial reaches a collector. Required.
	Dial Dialer
	// StateFile is where the relay writes its State; empty for nowhere.
	StateFile string
	Log       *slog.Logger
	// RetryMin and RetryMax bound how long a family of ads waits after a
	// failure: twice as long after each, from RetryMin. Defaults 5s and 2m.
	RetryMin, RetryMax time.Duration
	// Timeout bounds forwarding one command. Default 30s.
	Timeout time.Duration
	// AckTimeout bounds how long a sender of UPDATE_STARTD_AD_WITH_ACK waits.
	// Default 4s: the startd gives up after 5.
	AckTimeout time.Duration
	// Heartbeat is how often the state file is written when nothing
	// changes. Default 1m.
	Heartbeat time.Duration
	// Linger is how long after Run's context ends the relay still waits for
	// commands to forward, and Drain how long it still forwards. Defaults 2s
	// and 5s; Drain is at least Linger.
	Linger, Drain time.Duration
}

// Relay forwards ads. Register its commands on a CEDAR server and Run it.
type Relay struct {
	opts  Options
	log   *slog.Logger
	dirty chan struct{}

	mu    sync.Mutex
	ups   []*upstream // as state.Upstreams
	state State
	run   *running // nil until Run
}

// running is a Run of the relay.
type running struct {
	ctx  context.Context // ends when the relay is told to stop
	send context.Context // ends Drain later
	wg   sync.WaitGroup
}

// maxPending is the most commands that wait for one collector. Beyond it the
// oldest are dropped.
const maxPending = 1000

// New returns a Relay.
func New(opts Options) (*Relay, error) {
	if len(opts.Upstreams) == 0 {
		return nil, errors.New("collector relay: no collector to forward to")
	}
	if opts.Dial == nil {
		return nil, errors.New("collector relay: no dialer")
	}
	opts.RetryMin = cmpOr(opts.RetryMin, 5*time.Second)
	opts.RetryMax = max(cmpOr(opts.RetryMax, 2*time.Minute), opts.RetryMin)
	opts.Timeout = cmpOr(opts.Timeout, 30*time.Second)
	opts.AckTimeout = cmpOr(opts.AckTimeout, 4*time.Second)
	opts.Heartbeat = cmpOr(opts.Heartbeat, time.Minute)
	opts.Linger = cmpOr(opts.Linger, 2*time.Second)
	opts.Drain = max(cmpOr(opts.Drain, 5*time.Second), opts.Linger)
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	r := &Relay{opts: opts, log: opts.Log, dirty: make(chan struct{}, 1)}
	now := time.Now()
	r.state = State{Started: now, Updated: now, Received: map[string]time.Time{}}
	r.SetUpstreams(opts.Upstreams)
	return r, nil
}

// SetUpstreams changes the collectors that the relay forwards to. What waits
// for a collector that is no longer one is dropped; a new one gets the ads
// that come after. It does nothing once the relay has been told to stop.
func (r *Relay) SetUpstreams(addrs []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.run != nil && r.run.ctx.Err() != nil {
		return
	}
	var ups []*upstream
	var states []UpstreamState
	for _, addr := range addrs {
		if slices.ContainsFunc(ups, func(u *upstream) bool { return u.addr == addr }) {
			continue
		}
		if i := slices.IndexFunc(r.ups, func(u *upstream) bool { return u.addr == addr }); i >= 0 {
			ups, states = append(ups, r.ups[i]), append(states, r.state.Upstreams[i])
			continue
		}
		u := &upstream{addr: addr, wake: make(chan struct{}, 1), backoff: map[string]*backoff{}}
		if r.run != nil {
			r.start(u)
		}
		ups, states = append(ups, u), append(states, UpstreamState{Address: addr, Ads: map[string]AdState{}})
	}
	for _, u := range r.ups {
		if !slices.Contains(ups, u) && u.cancel != nil {
			u.cancel()
		}
	}
	r.ups, r.state.Upstreams = ups, states
	r.changed()
}

// upstreams returns the collectors that the relay forwards to.
func (r *Relay) upstreams() []*upstream {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.ups)
}

// start starts forwarding to u. r.mu is held.
func (r *Relay) start(u *upstream) {
	run := r.run
	u.send, u.cancel = context.WithCancel(run.send)
	run.wg.Go(func() { r.forwardLoop(run, u) })
}

func cmpOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Register adds the relay's commands to srv, each at the authorization level
// that a collector gives it.
func (r *Relay) Register(srv *cedarserver.Server) {
	for cmd, k := range accepted {
		srv.Handle(cmd, r.handler(cmd, k), k.perm)
	}
}

// Perms returns the authorization levels of the relay's commands.
func Perms() []string {
	var out []string
	for _, k := range accepted {
		if !slices.Contains(out, k.perm) {
			out = append(out, k.perm)
		}
	}
	slices.Sort(out)
	return out
}

// Run forwards until ctx ends and then for Drain, and keeps the state file.
// It runs once.
func (r *Relay) Run(ctx context.Context) error {
	send, cancelSend := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelSend()
	stopDrain := context.AfterFunc(ctx, func() { time.AfterFunc(r.opts.Drain, cancelSend) })
	defer stopDrain()
	run := &running{ctx: ctx, send: send}
	r.mu.Lock()
	if r.run != nil {
		r.mu.Unlock()
		return errors.New("collector relay: Run more than once")
	}
	r.run = run
	for _, u := range r.ups {
		r.start(u)
	}
	r.mu.Unlock()

	quit := make(chan struct{})
	written := make(chan struct{})
	go func() {
		defer close(written)
		r.writeLoop(quit)
	}()
	<-ctx.Done()
	run.wg.Wait()
	close(quit)
	<-written
	return ctx.Err()
}

// handler reads one command's ads and queues them for every collector.
func (r *Relay) handler(cmd int, k command) cedarserver.HandlerFunc {
	return func(ctx context.Context, c *cedarserver.Conn) error {
		// A daemon sends its updates down one connection, each a command
		// and its ads in one message.
		c.KeepAlive()
		msg := c.Message
		if msg == nil {
			msg = message.NewMessageFromStream(c.Stream)
		}
		ad, err := readAd(ctx, msg)
		if err != nil {
			return fmt.Errorf("%s: %w", commandName(cmd), err)
		}
		ads := []rawAd{ad}
		if k.private {
			end, err := msg.PeekEndOfMessage(ctx)
			if err != nil {
				return fmt.Errorf("%s: %w", commandName(cmd), err)
			}
			if !end {
				pvt, err := readAd(ctx, msg)
				if err != nil {
					return fmt.Errorf("%s: private ad: %w", commandName(cmd), err)
				}
				ads = append(ads, pvt)
			}
		}
		r.received(k.family)

		var dones []chan error
		for _, u := range r.upstreams() {
			o := newOp(cmd, k, ads)
			if k.ack {
				o.done = make(chan error, 1)
				dones = append(dones, o.done)
			}
			u.add(o, r.log)
		}
		if !k.ack {
			return nil
		}
		// The sender takes the acknowledgment as the collector's: it comes
		// once every collector has the ad.
		wait, cancel := context.WithTimeout(ctx, r.opts.AckTimeout)
		defer cancel()
		for _, done := range dones {
			select {
			case err := <-done:
				if err != nil {
					return fmt.Errorf("%s: %w", commandName(cmd), err)
				}
			case <-wait.Done():
				return fmt.Errorf("%s: no acknowledgment from the collector in %s", commandName(cmd), r.opts.AckTimeout)
			}
		}
		reply := message.NewMessageForStream(c.Stream)
		if err := reply.PutInt32(ctx, 1); err != nil {
			return err
		}
		return reply.FinishMessage(ctx)
	}
}

// op is a command that waits to be forwarded to one collector.
type op struct {
	cmd    int
	k      command
	ads    []rawAd
	key    string     // an update's MyType and Name
	name   string     // its Name, or the Name that an invalidation names; "" for none
	done   chan error // for a sender that waits; nil otherwise
	once   sync.Once
	queued time.Time
}

func newOp(cmd int, k command, ads []rawAd) *op {
	o := &op{cmd: cmd, k: k, ads: ads, queued: time.Now()}
	o.name = ads[0].attr("Name")
	if !k.invalidate {
		myType := ads[0].attr("MyType")
		o.key = strings.ToLower(myType) + "\x00" + o.name
	}
	return o
}

// finish tells a sender that waits how its command went, the first time.
func (o *op) finish(err error) {
	if o.done != nil {
		o.once.Do(func() { o.done <- err })
	}
}

// upstream is one collector and the commands that wait for it.
type upstream struct {
	addr   string
	wake   chan struct{}
	send   context.Context // ends when the relay stops forwarding to it
	cancel context.CancelFunc

	mu      sync.Mutex
	pending []*op
	backoff map[string]*backoff // by family
}

// backoff is how long a family of ads waits after failures.
type backoff struct {
	failures int
	until    time.Time
}

// add queues o. An update replaces the update of the same ad that waits; an
// invalidation drops the updates that it names.
func (u *upstream) add(o *op, log *slog.Logger) {
	u.mu.Lock()
	var dropped []*op
	u.pending = slices.DeleteFunc(u.pending, func(p *op) bool {
		if p.k.family != o.k.family || p.k.invalidate || p.done != nil {
			return false
		}
		drop := (!o.k.invalidate && p.key == o.key) || (o.k.invalidate && (o.name == "" || p.name == o.name))
		if drop {
			dropped = append(dropped, p)
		}
		return drop
	})
	u.pending = append(u.pending, o)
	if n := len(u.pending) - maxPending; n > 0 {
		dropped = append(dropped, u.pending[:n]...)
		u.pending = slices.Delete(u.pending, 0, n)
		log.Warn("too many commands wait for the collector; dropping the oldest", "collector", u.addr, "dropped", n)
	}
	u.mu.Unlock()
	for _, p := range dropped {
		p.finish(errors.New("a newer command took its place"))
	}
	select {
	case u.wake <- struct{}{}:
	default:
	}
}

// next returns the first command whose family may be tried at now, or how
// long until one may; zero if none waits.
func (u *upstream) next(now time.Time) (*op, time.Duration) {
	u.mu.Lock()
	defer u.mu.Unlock()
	var wait time.Duration
	for _, o := range u.pending {
		b := u.backoff[o.k.family]
		if b == nil || !now.Before(b.until) {
			return o, 0
		}
		if d := b.until.Sub(now); wait == 0 || d < wait {
			wait = d
		}
	}
	return nil, wait
}

// first returns the first command that waits, or nil.
func (u *upstream) first() *op {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.pending) == 0 {
		return nil
	}
	return u.pending[0]
}

// takeAll empties the queue and returns what was in it.
func (u *upstream) takeAll() []*op {
	u.mu.Lock()
	defer u.mu.Unlock()
	all := u.pending
	u.pending = nil
	return all
}

// drop takes o off the queue, and reports whether a command of its family
// still waits.
func (u *upstream) drop(o *op) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.pending = slices.DeleteFunc(u.pending, func(p *op) bool { return p == o })
	return u.waiting(o.k.family)
}

// waiting reports whether a command of family waits. u.mu is held.
func (u *upstream) waiting(family string) bool {
	return slices.ContainsFunc(u.pending, func(p *op) bool { return p.k.family == family })
}

// done takes o off the queue if it went, or if its sender waits: such a
// sender has its answer. A family that failed waits RetryMin, twice that
// after the next failure, and so on up to RetryMax. It reports whether a
// command of o's family still waits.
func (u *upstream) done(o *op, err error, opts *Options, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err == nil || o.done != nil {
		u.pending = slices.DeleteFunc(u.pending, func(p *op) bool { return p == o })
	}
	if err == nil {
		delete(u.backoff, o.k.family)
		return u.waiting(o.k.family)
	}
	b := u.backoff[o.k.family]
	if b == nil {
		b = &backoff{}
		u.backoff[o.k.family] = b
	}
	b.failures++
	wait := opts.RetryMin
	for i := 1; i < b.failures && wait < opts.RetryMax; i++ {
		wait *= 2
	}
	b.until = now.Add(min(wait, opts.RetryMax))
	return u.waiting(o.k.family)
}

// forwardLoop forwards u's commands until the relay is told to stop or stops
// forwarding to u, and then drains u's queue.
func (r *Relay) forwardLoop(run *running, u *upstream) {
	defer func() {
		for _, o := range u.takeAll() {
			o.finish(errors.New("the collector relay stopped"))
		}
	}()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	for run.ctx.Err() == nil && u.send.Err() == nil {
		o, wait := u.next(time.Now())
		if o == nil {
			var tick <-chan time.Time
			if wait > 0 {
				timer.Reset(wait)
				tick = timer.C
			}
			select {
			case <-run.ctx.Done():
			case <-u.send.Done():
			case <-u.wake:
			case <-tick:
			}
			timer.Stop()
			continue
		}
		err := r.forward(u.send, u.addr, o)
		if u.send.Err() != nil {
			return // no longer a collector of the relay's
		}
		waiting := u.done(o, err, &r.opts, time.Now())
		o.finish(err)
		r.record(u.addr, o, err, waiting)
	}
	if u.send.Err() == nil {
		r.drain(u)
	}
}

// drain tries once each command that waits for u, and each that comes within
// Linger, until Drain ends.
func (r *Relay) drain(u *upstream) {
	linger := time.NewTimer(r.opts.Linger)
	defer linger.Stop()
	for u.send.Err() == nil {
		o := u.first()
		if o == nil {
			select {
			case <-u.wake:
				continue
			case <-linger.C:
			case <-u.send.Done():
			}
			return
		}
		err := r.forward(u.send, u.addr, o)
		waiting := u.drop(o)
		o.finish(err)
		r.record(u.addr, o, err, waiting)
	}
}

// forward sends o to the collector at addr over a connection of its own.
func (r *Relay) forward(ctx context.Context, addr string, o *op) error {
	ctx, cancel := context.WithTimeout(ctx, r.opts.Timeout)
	defer cancel()
	name := commandName(o.cmd)
	st, err := r.opts.Dial(ctx, addr, o.cmd)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	if !st.IsEncrypted() && slices.ContainsFunc(o.ads, rawAd.private) {
		return fmt.Errorf("%s: the connection to %s is not encrypted, and the ads hold secrets", name, addr)
	}
	msg := message.NewMessageForStream(st)
	for _, ad := range o.ads {
		if err := ad.put(ctx, msg); err != nil {
			return fmt.Errorf("%s to %s: %w", name, addr, err)
		}
	}
	if err := msg.FinishMessage(ctx); err != nil {
		return fmt.Errorf("%s to %s: %w", name, addr, err)
	}
	if o.k.ack {
		v, err := message.NewMessageFromStream(st).GetInt32(ctx)
		if err != nil {
			return fmt.Errorf("%s to %s: no acknowledgment: %w", name, addr, err)
		}
		if v == 0 {
			return fmt.Errorf("%s to %s: the collector did not take the ad", name, addr)
		}
	}
	return nil
}

// received records that a daemon sent an ad.
func (r *Relay) received(family string) {
	r.mu.Lock()
	r.state.Received[family] = time.Now()
	r.mu.Unlock()
	r.changed()
}

// record records how forwarding o to addr went. A failure counts while a
// command of o's family still waits: one that is given up, as an
// acknowledged update is, leaves its error alone.
func (r *Relay) record(addr string, o *op, err error, waiting bool) {
	now := time.Now()
	var since time.Time
	r.mu.Lock()
	for i := range r.state.Upstreams {
		us := &r.state.Upstreams[i]
		if us.Address != addr {
			continue
		}
		s := us.Ads[o.k.family]
		s.LastAttempt = now
		if err == nil {
			since = s.FailingSince
			s.LastSuccess, s.LastError, s.Failures, s.FailingSince = now, "", 0, time.Time{}
		} else {
			if s.Failures == 0 {
				s.FailingSince = now
			}
			s.Failures++
			s.LastError = clip(err.Error(), relaystate.MaxErrorText)
			if !waiting {
				s.Failures, s.FailingSince = 0, time.Time{}
			}
		}
		us.Ads[o.k.family] = s
	}
	r.mu.Unlock()
	switch {
	case err != nil:
		r.log.Warn("forwarding to the collector failed", "collector", addr, "command", commandName(o.cmd), "error", err)
	case !since.IsZero():
		r.log.Info("the collector takes the ads again", "collector", addr, "command", commandName(o.cmd), "failing_since", since)
	default:
		r.log.Debug("forwarded to the collector", "collector", addr, "command", commandName(o.cmd), "name", o.name)
	}
	r.changed()
}

func (r *Relay) changed() {
	select {
	case r.dirty <- struct{}{}:
	default:
	}
}

// Snapshot returns the relay's state.
func (r *Relay) Snapshot() State {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.state
	s.Received = make(map[string]time.Time, len(r.state.Received))
	for k, v := range r.state.Received {
		s.Received[k] = v
	}
	s.Upstreams = make([]UpstreamState, len(r.state.Upstreams))
	for i, us := range r.state.Upstreams {
		ads := make(map[string]AdState, len(us.Ads))
		for k, v := range us.Ads {
			ads[k] = v
		}
		s.Upstreams[i] = UpstreamState{Address: us.Address, Ads: ads}
	}
	return s
}

// writeLoop writes the state file when the state changes, and every
// Heartbeat, until quit is closed, and then once more.
func (r *Relay) writeLoop(quit <-chan struct{}) {
	if r.opts.StateFile == "" {
		<-quit
		return
	}
	relaystate.RemoveTemps(r.opts.StateFile, r.log)
	tick := time.NewTicker(r.opts.Heartbeat)
	defer tick.Stop()
	for {
		s := r.Snapshot()
		s.Updated = time.Now()
		if err := relaystate.Write(r.opts.StateFile, s); err != nil {
			r.log.Error("writing the state file failed", "file", r.opts.StateFile, "error", err)
		}
		select {
		case <-quit:
			s := r.Snapshot()
			s.Updated = time.Now()
			if err := relaystate.Write(r.opts.StateFile, s); err != nil {
				r.log.Error("writing the state file failed", "file", r.opts.StateFile, "error", err)
			}
			return
		case <-r.dirty:
		case <-tick.C:
		}
	}
}

// clip cuts s to at most n bytes and "...".
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}
