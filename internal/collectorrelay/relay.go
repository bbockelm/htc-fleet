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
)

// The families of ads.
const (
	FamilyMaster = "MASTER"
	FamilyStartd = "STARTD"
)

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
}

// Relay forwards ads. Register its commands on a CEDAR server and Run it.
type Relay struct {
	opts Options
	log  *slog.Logger
	ups  []*upstream

	mu    sync.Mutex
	state State
	dirty chan struct{}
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
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	r := &Relay{opts: opts, log: opts.Log, dirty: make(chan struct{}, 1)}
	now := time.Now()
	r.state = State{Started: now, Updated: now, Received: map[string]time.Time{}}
	for _, addr := range opts.Upstreams {
		r.ups = append(r.ups, &upstream{addr: addr, wake: make(chan struct{}, 1), backoff: map[string]*backoff{}})
		r.state.Upstreams = append(r.state.Upstreams, UpstreamState{Address: addr, Ads: map[string]AdState{}})
	}
	return r, nil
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

// Run forwards until ctx ends, and keeps the state file.
func (r *Relay) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	for _, u := range r.ups {
		wg.Go(func() { r.forwardLoop(ctx, u) })
	}
	r.writeLoop(ctx)
	wg.Wait()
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
		for _, u := range r.ups {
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

// finish tells a sender that waits how its command went.
func (o *op) finish(err error) {
	if o.done != nil {
		o.done <- err
	}
}

// upstream is one collector and the commands that wait for it.
type upstream struct {
	addr    string
	wake    chan struct{}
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

// done takes o off the queue if it went, or if its sender waits: such a
// sender has its answer. A family that failed waits RetryMin, twice that
// after the next failure, and so on up to RetryMax.
func (u *upstream) done(o *op, err error, opts *Options, now time.Time) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err == nil || o.done != nil {
		u.pending = slices.DeleteFunc(u.pending, func(p *op) bool { return p == o })
	}
	if err == nil {
		delete(u.backoff, o.k.family)
		return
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
}

// forwardLoop forwards u's commands until ctx ends.
func (r *Relay) forwardLoop(ctx context.Context, u *upstream) {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	for ctx.Err() == nil {
		o, wait := u.next(time.Now())
		if o == nil {
			var tick <-chan time.Time
			if wait > 0 {
				timer.Reset(wait)
				tick = timer.C
			}
			select {
			case <-ctx.Done():
			case <-u.wake:
			case <-tick:
			}
			timer.Stop()
			continue
		}
		err := r.forward(ctx, u.addr, o)
		if ctx.Err() != nil {
			o.finish(ctx.Err())
			return
		}
		u.done(o, err, &r.opts, time.Now())
		o.finish(err)
		r.record(u.addr, o, err)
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

// record records how forwarding o to addr went.
func (r *Relay) record(addr string, o *op, err error) {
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
			s.LastError = clip(err.Error(), maxErrorText)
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
// Heartbeat, until ctx ends.
func (r *Relay) writeLoop(ctx context.Context) {
	if r.opts.StateFile == "" {
		<-ctx.Done()
		return
	}
	tick := time.NewTicker(r.opts.Heartbeat)
	defer tick.Stop()
	for {
		s := r.Snapshot()
		s.Updated = time.Now()
		if err := writeState(r.opts.StateFile, s); err != nil {
			r.log.Error("writing the state file failed", "file", r.opts.StateFile, "error", err)
		}
		select {
		case <-ctx.Done():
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
