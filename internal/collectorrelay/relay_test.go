package collectorrelay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/addresses"
	"github.com/htcondor/cedar/ccb"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
	"github.com/htcondor/cedar/stream"

	"github.com/bbockelm/htc-fleet/internal/collectorrelay/relaystate"
)

// fsSec is a policy of FS authentication, which works between two ends on
// one host, with encryption. Each end has its own sessions, as in two
// processes.
func fsSec() *security.SecurityConfig {
	return &security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthFS},
		Authentication: security.SecurityRequired,
		Encryption:     security.SecurityRequired,
		Integrity:      security.SecurityRequired,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		RemoteVersion:  fmt.Sprintf("$CondorVersion: %s 2026-12-01 BuildID: test $", ccb.StreamingMinVersion),
		SessionCache:   security.NewSessionCache(),
	}
}

// serve serves srv on a new loopback listener until the test ends. While
// down is true, it closes every connection at once.
func serve(t *testing.T, srv *cedarserver.Server, down *atomic.Bool) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if down != nil && down.Load() {
				_ = conn.Close()
				continue
			}
			go func() { _ = srv.ServeConn(context.Background(), conn) }()
		}
	}()
	return ln.Addr().String()
}

// got is a command that the fake collector received.
type got struct {
	cmd int
	ads []string
}

// fakeCollector receives updates and invalidations as a collector does.
type fakeCollector struct {
	addr string
	down atomic.Bool
	ch   chan got
}

func newFakeCollector(t *testing.T) *fakeCollector {
	t.Helper()
	return newFakeCollectorWith(t, fsSec())
}

// newFakeCollectorWith is newFakeCollector with the given security.
func newFakeCollectorWith(t *testing.T, sec *security.SecurityConfig) *fakeCollector {
	t.Helper()
	c := &fakeCollector{ch: make(chan got, 100)}
	srv := cedarserver.New(sec)
	for cmd, k := range accepted {
		srv.Handle(cmd, func(ctx context.Context, conn *cedarserver.Conn) error {
			conn.KeepAlive()
			msg := conn.Message
			if msg == nil {
				msg = message.NewMessageFromStream(conn.Stream)
			}
			g := got{cmd: cmd}
			for {
				end, err := msg.PeekEndOfMessage(ctx)
				if err != nil || end {
					break
				}
				text, err := msg.GetClassAdRaw(ctx)
				if err != nil {
					return err
				}
				g.ads = append(g.ads, text)
			}
			c.ch <- g
			if k.ack {
				reply := message.NewMessageForStream(conn.Stream)
				if err := reply.PutInt32(ctx, 1); err != nil {
					return err
				}
				return reply.FinishMessage(ctx)
			}
			return nil
		})
	}
	c.addr = serve(t, srv, &c.down)
	return c
}

// next returns the next command that the collector received.
func (c *fakeCollector) next(t *testing.T) got {
	t.Helper()
	select {
	case g := <-c.ch:
		return g
	case <-time.After(20 * time.Second):
		t.Fatal("the collector received nothing")
		return got{}
	}
}

// startRelay starts a relay that forwards to collectors with opts, and serves
// it. It returns the relay and its address.
func startRelay(t *testing.T, opts Options, dc DialConfig) (*Relay, string) {
	t.Helper()
	r, addr, stop := runRelay(t, opts, dc)
	t.Cleanup(stop)
	return r, addr
}

// runRelay is startRelay, and stop, which tells the relay to stop and waits
// until it has.
func runRelay(t *testing.T, opts Options, dc DialConfig) (r *Relay, addr string, stop func()) {
	t.Helper()
	if dc.Security == nil {
		dc.Security = func(context.Context, int, string) (*security.SecurityConfig, error) { return fsSec(), nil }
	}
	opts.Dial = dc.Dial
	opts.RetryMin = cmpOr(opts.RetryMin, 10*time.Millisecond)
	opts.RetryMax = cmpOr(opts.RetryMax, 50*time.Millisecond)
	opts.Linger = cmpOr(opts.Linger, 10*time.Millisecond)
	opts.Drain = cmpOr(opts.Drain, 50*time.Millisecond)
	r, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := cedarserver.New(fsSec())
	r.Register(srv)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = r.Run(ctx)
	}()
	var once sync.Once
	return r, serve(t, srv, nil), func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}

// localDaemon is a local daemon's connection to the relay.
type localDaemon struct {
	t     *testing.T
	st    *stream.Stream
	first bool
}

// connect authenticates to the relay for cmd, as a daemon does.
func connect(t *testing.T, addr string, cmd int) *localDaemon {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	st := stream.NewStream(conn)
	sec := fsSec()
	sec.Command = cmd
	if _, err := security.NewAuthenticator(sec, st).ClientHandshake(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &localDaemon{t: t, st: st, first: true}
}

// send sends cmd and ads as a daemon does: the first command's ads alone in
// a message after the handshake, each later one with its command.
func (d *localDaemon) send(cmd int, ads ...*classad.ClassAd) {
	d.t.Helper()
	ctx := d.t.Context()
	msg := message.NewMessageForStream(d.st)
	if !d.first {
		if err := msg.PutInt(ctx, cmd); err != nil {
			d.t.Fatal(err)
		}
	}
	d.first = false
	for _, ad := range ads {
		if err := msg.PutClassAdWithOptions(ctx, ad, &message.PutClassAdConfig{Options: message.PutClassAdIncludePrivate}); err != nil {
			d.t.Fatal(err)
		}
	}
	if err := msg.FinishMessage(ctx); err != nil {
		d.t.Fatal(err)
	}
}

func ad(myType string, attrs ...string) *classad.ClassAd {
	a := classad.New()
	a.InsertAttrString("MyType", myType)
	for i := 0; i+1 < len(attrs); i += 2 {
		a.InsertAttrString(attrs[i], attrs[i+1])
	}
	return a
}

// slotAds are a slot's public and private ads.
func slotAds(name, state string) (*classad.ClassAd, *classad.ClassAd) {
	return ad("Machine", "Name", name, "State", state, "MyAddress", "<127.0.0.1:9618>"),
		ad("Machine", "Name", name, "Capability", "<127.0.0.1:9618>#1#2#secret-"+name, "ClaimId", "<127.0.0.1:9618>#1#2#secret-"+name)
}

func has(text, attr, value string) bool {
	ad, err := classad.ParseOld(text)
	if err != nil {
		return false
	}
	v, ok := ad.EvaluateAttrString(attr)
	return ok && v == value
}

func TestForwardsPublicAndPrivateTogether(t *testing.T) {
	c := newFakeCollector(t)
	_, addr := startRelay(t, Options{Upstreams: []string{c.addr}}, DialConfig{})
	d := connect(t, addr, commands.UPDATE_STARTD_AD)

	pub, pvt := slotAds("slot1@mac", "Unclaimed")
	d.send(commands.UPDATE_STARTD_AD, pub, pvt)
	g := c.next(t)
	if g.cmd != commands.UPDATE_STARTD_AD || len(g.ads) != 2 {
		t.Fatalf("got command %d with %d ads, want UPDATE_STARTD_AD with the public and the private ad", g.cmd, len(g.ads))
	}
	if !has(g.ads[0], "Name", "slot1@mac") || !has(g.ads[0], "State", "Unclaimed") || !has(g.ads[0], "MyType", "Machine") {
		t.Errorf("public ad = %q", g.ads[0])
	}
	if !has(g.ads[1], "ClaimId", "<127.0.0.1:9618>#1#2#secret-slot1@mac") || !has(g.ads[1], "Capability", "<127.0.0.1:9618>#1#2#secret-slot1@mac") {
		t.Errorf("private ad = %q, want its claim id", g.ads[1])
	}

	// Later commands on the same connection, as a daemon sends them.
	daemonAd := ad("StartDaemon", "Name", "mac")
	d.send(commands.UPDATE_STARTD_AD, daemonAd)
	if g := c.next(t); g.cmd != commands.UPDATE_STARTD_AD || len(g.ads) != 1 || !has(g.ads[0], "MyType", "StartDaemon") {
		t.Errorf("got %+v, want the startd's own ad alone", g)
	}
	d.send(commands.UPDATE_MASTER_AD, ad("DaemonMaster", "Name", "mac"))
	if g := c.next(t); g.cmd != commands.UPDATE_MASTER_AD || len(g.ads) != 1 || !has(g.ads[0], "Name", "mac") {
		t.Errorf("got %+v, want the master's ad", g)
	}
}

func TestForwardsInvalidations(t *testing.T) {
	c := newFakeCollector(t)
	_, addr := startRelay(t, Options{Upstreams: []string{c.addr}}, DialConfig{})
	d := connect(t, addr, commands.INVALIDATE_STARTD_ADS)
	inv := ad("Query", "Name", "slot1@mac", "TargetType", "Machine")
	inv.InsertExpr("Requirements", mustExpr(t, `TARGET.Name == "slot1@mac"`))
	d.send(commands.INVALIDATE_STARTD_ADS, inv)
	g := c.next(t)
	if g.cmd != commands.INVALIDATE_STARTD_ADS || len(g.ads) != 1 || !has(g.ads[0], "Name", "slot1@mac") || !strings.Contains(g.ads[0], `TARGET.Name == "slot1@mac"`) {
		t.Errorf("got %+v, want the invalidation as it was sent", g)
	}
}

func mustExpr(t *testing.T, s string) *classad.Expr {
	t.Helper()
	e, err := classad.ParseExpr(s)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestAcknowledgesOnceTheCollectorHasTheAd(t *testing.T) {
	c := newFakeCollector(t)
	_, addr := startRelay(t, Options{Upstreams: []string{c.addr}}, DialConfig{})
	d := connect(t, addr, commands.UPDATE_STARTD_AD_WITH_ACK)
	pub, pvt := slotAds("slot1@mac", "Unclaimed")
	d.send(commands.UPDATE_STARTD_AD_WITH_ACK, pub, pvt)
	ack, err := message.NewMessageFromStream(d.st).GetInt32(t.Context())
	if err != nil || ack != 1 {
		t.Fatalf("ack = %d, %v", ack, err)
	}
	if g := c.next(t); g.cmd != commands.UPDATE_STARTD_AD_WITH_ACK || len(g.ads) != 2 {
		t.Errorf("got %+v, want UPDATE_STARTD_AD_WITH_ACK with both ads", g)
	}
}

// eventually waits until cond holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not after 20 seconds", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSendsAgainOnceTheCollectorIsBack(t *testing.T) {
	c := newFakeCollector(t)
	c.down.Store(true)
	state := filepath.Join(t.TempDir(), "relay.json")
	r, addr := startRelay(t, Options{Upstreams: []string{c.addr}, StateFile: state}, DialConfig{})
	d := connect(t, addr, commands.UPDATE_STARTD_AD)

	pub, pvt := slotAds("slot1@mac", "Unclaimed")
	d.send(commands.UPDATE_STARTD_AD, pub, pvt)
	eventually(t, "the failures are recorded", func() bool {
		s, err := relaystate.ReadState(state)
		return err == nil && len(s.Upstreams) == 1 && s.Upstreams[0].Ads[FamilyStartd].Failures >= 2
	})
	s, err := relaystate.ReadState(state)
	if err != nil {
		t.Fatal(err)
	}
	st := s.Upstreams[0].Ads[FamilyStartd]
	if s.Upstreams[0].Address != c.addr || st.FailingSince.IsZero() || !st.LastSuccess.IsZero() ||
		!strings.Contains(st.LastError, c.addr) || s.Received[FamilyStartd].IsZero() {
		t.Errorf("state while the collector is down = %+v", s)
	}

	// Meanwhile the slot changes; the newer ad takes the place of the one
	// that waits.
	pub, pvt = slotAds("slot1@mac", "Claimed")
	d.send(commands.UPDATE_STARTD_AD, pub, pvt)
	c.down.Store(false)
	for {
		g := c.next(t)
		if len(g.ads) == 2 && has(g.ads[0], "State", "Claimed") {
			if !has(g.ads[1], "ClaimId", "<127.0.0.1:9618>#1#2#secret-slot1@mac") {
				t.Errorf("private ad = %q", g.ads[1])
			}
			break
		}
	}
	eventually(t, "the success is recorded", func() bool {
		s, err := relaystate.ReadState(state)
		return err == nil && s.Upstreams[0].Ads[FamilyStartd].Failures == 0
	})
	s, _ = relaystate.ReadState(state)
	if st := s.Upstreams[0].Ads[FamilyStartd]; st.LastSuccess.IsZero() || st.LastError != "" || !st.FailingSince.IsZero() {
		t.Errorf("state once the collector is back = %+v", st)
	}
	if snap := r.Snapshot(); !snap.Started.Equal(s.Started) {
		t.Errorf("started %v in the file, %v in the relay", s.Started, snap.Started)
	}
}

func TestQueue(t *testing.T) {
	u := &upstream{wake: make(chan struct{}, 1), backoff: map[string]*backoff{}}
	log := discard()
	upd := func(name, state string) *op {
		pub, pvt := slotAds(name, state)
		return newOp(commands.UPDATE_STARTD_AD, accepted[commands.UPDATE_STARTD_AD], []rawAd{raw(pub), raw(pvt)})
	}
	a1, b1, a2 := upd("slot1@mac", "Unclaimed"), upd("slot2@mac", "Unclaimed"), upd("slot1@mac", "Claimed")
	m := newOp(commands.UPDATE_MASTER_AD, accepted[commands.UPDATE_MASTER_AD], []rawAd{raw(ad("DaemonMaster", "Name", "mac"))})
	for _, o := range []*op{a1, b1, m, a2} {
		u.add(o, log)
	}
	if !slices.Equal(u.pending, []*op{b1, m, a2}) {
		t.Errorf("the newer ad of slot1 takes the older's place: %v", u.pending)
	}
	inv := newOp(commands.INVALIDATE_STARTD_ADS, accepted[commands.INVALIDATE_STARTD_ADS], []rawAd{raw(ad("Query", "Name", "slot2@mac"))})
	u.add(inv, log)
	if !slices.Equal(u.pending, []*op{m, a2, inv}) {
		t.Errorf("an invalidation drops the ads it names that wait: %v", u.pending)
	}

	// A family that failed waits; the others go on.
	opts := Options{RetryMin: time.Second, RetryMax: 3 * time.Second}
	now := time.Now()
	u.done(m, errors.New("refused"), &opts, now)
	if o, _ := u.next(now); o != a2 {
		t.Errorf("next = %v, want the startd's ad while the master's waits", o)
	}
	u.done(a2, nil, &opts, now)
	u.done(inv, nil, &opts, now)
	if o, wait := u.next(now); o != nil || wait != time.Second {
		t.Errorf("next = %v, %v; want nothing for a second", o, wait)
	}
	if o, _ := u.next(now.Add(time.Second)); o != m {
		t.Errorf("next = %v, want the master's ad again", o)
	}
	for range 3 {
		u.done(m, errors.New("refused"), &opts, now)
	}
	if _, wait := u.next(now); wait != 3*time.Second {
		t.Errorf("wait = %v, want RetryMax", wait)
	}
}

// Told to stop, the relay still forwards what waits, and what comes within
// Linger: a startd that stops with it sends its invalidations then.
func TestDrainsWhenItStops(t *testing.T) {
	c := newFakeCollector(t)
	c.down.Store(true)
	state := filepath.Join(t.TempDir(), "relay.json")
	// After a failure the update waits an hour, which stopping cuts short.
	r, addr, stop := runRelay(t, Options{Upstreams: []string{c.addr}, StateFile: state, RetryMin: time.Hour,
		Linger: time.Second, Drain: 20 * time.Second}, DialConfig{})
	d := connect(t, addr, commands.UPDATE_STARTD_AD)
	pub, pvt := slotAds("slot1@mac", "Unclaimed")
	d.send(commands.UPDATE_STARTD_AD, pub, pvt)
	eventually(t, "the failure", func() bool { return r.Snapshot().Upstreams[0].Ads[FamilyStartd].Failures > 0 })
	c.down.Store(false)

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		stop()
	}()
	if g := c.next(t); g.cmd != commands.UPDATE_STARTD_AD || len(g.ads) != 2 {
		t.Errorf("got %+v, want the update that waited", g)
	}
	d.send(commands.INVALIDATE_STARTD_ADS, ad("Query", "Name", "slot1@mac"))
	if g := c.next(t); g.cmd != commands.INVALIDATE_STARTD_ADS {
		t.Errorf("got %+v, want the invalidation sent after the stop", g)
	}
	<-stopped
	s, err := relaystate.ReadState(state)
	if err != nil || s.Upstreams[0].Ads[FamilyStartd].LastSuccess.IsZero() {
		t.Errorf("the last state file = %+v, %v", s, err)
	}
}

// Drain bounds how long a relay that is told to stop takes.
func TestDrainEnds(t *testing.T) {
	c := newFakeCollector(t)
	c.down.Store(true)
	r, addr, stop := runRelay(t, Options{Upstreams: []string{c.addr}, RetryMin: time.Hour, Drain: 50 * time.Millisecond}, DialConfig{})
	d := connect(t, addr, commands.UPDATE_MASTER_AD)
	d.send(commands.UPDATE_MASTER_AD, ad("DaemonMaster", "Name", "mac"))
	eventually(t, "the failure", func() bool { return r.Snapshot().Upstreams[0].Ads[FamilyMaster].Failures > 0 })
	stop()
}

// An acknowledged update that failed is not tried again, and leaves only its
// error behind.
func TestAFailedAcknowledgedUpdateIsDropped(t *testing.T) {
	c := newFakeCollector(t)
	c.down.Store(true)
	r, addr := startRelay(t, Options{Upstreams: []string{c.addr}}, DialConfig{})
	d := connect(t, addr, commands.UPDATE_STARTD_AD_WITH_ACK)
	pub, pvt := slotAds("slot1@mac", "Unclaimed")
	d.send(commands.UPDATE_STARTD_AD_WITH_ACK, pub, pvt)
	if _, err := message.NewMessageFromStream(d.st).GetInt32(t.Context()); err == nil {
		t.Error("acknowledged an update that the collector does not have")
	}
	eventually(t, "the error", func() bool { return r.Snapshot().Upstreams[0].Ads[FamilyStartd].LastError != "" })
	if s := r.Snapshot().Upstreams[0].Ads[FamilyStartd]; s.Failures != 0 || !s.FailingSince.IsZero() {
		t.Errorf("state = %+v, want no failures counted", s)
	}
	if n := len(r.upstreams()[0].pending); n != 0 {
		t.Errorf("%d commands wait", n)
	}
}

// A sender is told once, however often its command is finished.
func TestFinishOnce(t *testing.T) {
	o := newOp(commands.UPDATE_STARTD_AD_WITH_ACK, accepted[commands.UPDATE_STARTD_AD_WITH_ACK], []rawAd{raw(ad("Machine", "Name", "slot1@mac"))})
	o.done = make(chan error, 1)
	first := errors.New("dropped")
	o.finish(first)
	o.finish(nil) // would block on the full channel
	if err := <-o.done; !errors.Is(err, first) {
		t.Errorf("got %v, want the first", err)
	}
}

func TestSetUpstreams(t *testing.T) {
	a, b := newFakeCollector(t), newFakeCollector(t)
	r, addr := startRelay(t, Options{Upstreams: []string{a.addr}}, DialConfig{})
	d := connect(t, addr, commands.UPDATE_MASTER_AD)
	d.send(commands.UPDATE_MASTER_AD, ad("DaemonMaster", "Name", "mac"))
	a.next(t)
	r.SetUpstreams([]string{b.addr, b.addr})
	d.send(commands.UPDATE_MASTER_AD, ad("DaemonMaster", "Name", "mac"))
	if g := b.next(t); g.cmd != commands.UPDATE_MASTER_AD {
		t.Errorf("the new collector got %+v", g)
	}
	select {
	case g := <-a.ch:
		t.Errorf("the old collector got %+v", g)
	default:
	}
	if s := r.Snapshot(); len(s.Upstreams) != 1 || s.Upstreams[0].Address != b.addr {
		t.Errorf("state lists %+v", s.Upstreams)
	}
}

func raw(a *classad.ClassAd) rawAd {
	var out rawAd
	for _, name := range a.GetAttributes() {
		e, _ := a.Lookup(name)
		out = append(out, name+" = "+e.String())
	}
	return out
}

func TestRefusesSecretsInTheClear(t *testing.T) {
	plain := func(context.Context, int, string) (*security.SecurityConfig, error) {
		s := fsSec()
		s.Encryption = security.SecurityOptional
		s.Integrity = security.SecurityOptional
		return s, nil
	}
	srv := cedarserver.New(func() *security.SecurityConfig {
		s := fsSec()
		s.Encryption, s.Integrity, s.CryptoMethods = security.SecurityNever, security.SecurityNever, nil
		return s
	}())
	srv.Handle(commands.UPDATE_STARTD_AD, func(context.Context, *cedarserver.Conn) error { return nil })
	addr := serve(t, srv, nil)
	r, err := New(Options{Upstreams: []string{addr}, Dial: DialConfig{Security: plain}.Dial, Log: discard()})
	if err != nil {
		t.Fatal(err)
	}
	pub, pvt := slotAds("slot1@mac", "Claimed")
	o := newOp(commands.UPDATE_STARTD_AD, accepted[commands.UPDATE_STARTD_AD], []rawAd{raw(pub), raw(pvt)})
	if err := r.forward(t.Context(), addr, o); err == nil || !strings.Contains(err.Error(), "not encrypted") {
		t.Errorf("forward = %v, want a refusal to send the claim id in the clear", err)
	}
}

// claimSec is fsSec with CLAIMTOBE, which a spliced connection can carry:
// FS binds its proof to the address that the client dialed, the broker's.
func claimSec() *security.SecurityConfig {
	sec := fsSec()
	sec.AuthMethods = []security.AuthMethod{security.AuthClaimToBe}
	return sec
}

func TestForwardsThroughTheBroker(t *testing.T) {
	c := newFakeCollectorWith(t, claimSec())
	var asked []string
	var mu sync.Mutex
	broker := cedarserver.New(fsSec())
	broker.Handle(ccb.CommandProxyConnect, func(ctx context.Context, conn *cedarserver.Conn) error {
		req, err := ccb.ReadControlAd(ctx, conn.Stream)
		if err != nil {
			return err
		}
		target := ccb.AdString(req, ccb.AttrMyAddress)
		mu.Lock()
		asked = append(asked, target)
		mu.Unlock()
		info, err := addresses.ParseSinful(target)
		if err != nil {
			return err
		}
		out, err := (&net.Dialer{}).DialContext(ctx, "tcp", info.PrimaryAddr)
		if err != nil {
			return ccb.WriteControlAd(ctx, conn.Stream, ccb.NewAd(map[string]any{ccb.AttrResult: false, "ErrorString": err.Error()}))
		}
		if err := ccb.WriteControlAd(ctx, conn.Stream, ccb.NewAd(map[string]any{ccb.AttrResult: true})); err != nil {
			return err
		}
		in := conn.Stream.GetConnection()
		go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
		_, _ = io.Copy(in, out)
		_ = in.Close()
		return cedarserver.KeepOpen()
	}, "DAEMON")
	brokerAddr := serve(t, broker, nil)

	dc := DialConfig{
		Brokers:        []string{"<" + brokerAddr + ">"},
		BrokerSecurity: func(context.Context) (*security.SecurityConfig, error) { return fsSec(), nil },
		Security:       func(context.Context, int, string) (*security.SecurityConfig, error) { return claimSec(), nil },
		Direct:         func(string) bool { return false },
	}
	_, addr := startRelay(t, Options{Upstreams: []string{c.addr}}, dc)
	d := connect(t, addr, commands.UPDATE_STARTD_AD)
	pub, pvt := slotAds("slot1@mac", "Unclaimed")
	d.send(commands.UPDATE_STARTD_AD, pub, pvt)
	g := c.next(t)
	if len(g.ads) != 2 || !has(g.ads[1], "ClaimId", "<127.0.0.1:9618>#1#2#secret-slot1@mac") {
		t.Errorf("got %+v through the broker", g)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(asked, []string{"<" + c.addr + ">"}) {
		t.Errorf("the broker was asked for %q", asked)
	}
}

func TestDialErrors(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	dc := DialConfig{Security: func(context.Context, int, string) (*security.SecurityConfig, error) { return fsSec(), nil }}
	if _, err := dc.Dial(t.Context(), addr, commands.UPDATE_STARTD_AD); err == nil || err.Error() != "cannot reach "+addr+": connect: connection refused" {
		t.Errorf("Dial = %v", err)
	}

	srv := cedarserver.New(fsSec())
	srv.Handle(commands.UPDATE_MASTER_AD, func(context.Context, *cedarserver.Conn) error { return nil }, "ADVERTISE_MASTER")
	srv.Authorizer = func(string, string, string) bool { return false }
	addr = serve(t, srv, nil)
	if _, err := dc.Dial(t.Context(), addr, commands.UPDATE_MASTER_AD); err == nil || !strings.Contains(err.Error(), addr+" did not accept UPDATE_MASTER_AD") {
		t.Errorf("Dial = %v", err)
	}
}

func TestAddresses(t *testing.T) {
	if got := SplitAddresses("cm.example.org, cm2.example.org:9619 <10.0.0.1:9618?sock=collector>"); !slices.Equal(got,
		[]string{"cm.example.org:9618", "cm2.example.org:9619", "<10.0.0.1:9618?sock=collector>"}) {
		t.Errorf("SplitAddresses = %q", got)
	}
	for addr, want := range map[string]string{"cm.example.org": "<cm.example.org:9618>", "[::1]:9620": "<[::1]:9620>", "<1.2.3.4:5?sock=c>": "<1.2.3.4:5?sock=c>"} {
		if got := Sinful(addr); got != want {
			t.Errorf("Sinful(%q) = %q, want %q", addr, got, want)
		}
	}
	for addr, want := range map[string]bool{"127.0.0.1:9618": true, "<127.0.0.1:9618?sock=collector_relay>": true, "localhost": true, "cm.example.org": false, "192.0.2.1:9618": false, "[::1]:9618": true} {
		if got := OnThisHost(addr); got != want {
			t.Errorf("OnThisHost(%q) = %v", addr, got)
		}
	}
}

func TestLocalAdvertisers(t *testing.T) {
	az := LocalAdvertisers(func(string, string, string) bool { return true })
	for _, tc := range []struct {
		perm, peer string
		want       bool
	}{
		{"ADVERTISE_STARTD", "127.0.0.1:4000", true},
		{"ADVERTISE_MASTER", "[::1]:4000", true},
		{"ADVERTISE_STARTD", "192.0.2.1:4000", false},
		{"ADVERTISE_MASTER", "192.0.2.1:4000", false},
		{"DAEMON", "192.0.2.1:4000", true},
	} {
		if got := az(tc.perm, tc.peer, "condor@mac"); got != tc.want {
			t.Errorf("%s from %s = %v", tc.perm, tc.peer, got)
		}
	}
	if LocalAdvertisers(func(string, string, string) bool { return false })("ADVERTISE_STARTD", "127.0.0.1:1", "x") {
		t.Error("the policy still decides for a local peer")
	}
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestMain(m *testing.M) {
	// CEDAR tells of every handshake.
	if os.Getenv("RELAY_LOG") == "" {
		slog.SetDefault(discard())
	}
	os.Exit(m.Run())
}

func TestResolved(t *testing.T) {
	for in, want := range map[string]string{
		"localhost:9620":                  "<127.0.0.1:9620>",
		"localhost":                       "<127.0.0.1:9618>",
		"<localhost:9620?sock=collector>": "<127.0.0.1:9620?sock=collector>",
		"<192.0.2.1:9618?sock=collector>": "<192.0.2.1:9618?sock=collector>",
		"[2001:db8::1]:9618":              "<[2001:db8::1]:9618>",
	} {
		if got, err := resolved(t.Context(), in); err != nil || got != want {
			t.Errorf("resolved(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := resolved(t.Context(), "no-such-host.invalid"); err == nil {
		t.Error("resolved a name that has no address")
	}
}
