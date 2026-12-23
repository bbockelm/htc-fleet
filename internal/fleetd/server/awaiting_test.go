package server

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/internal/fleetd/testhost"
)

const approvalLifetime = time.Hour

func withApprovalLifetime(f *fleet) {
	f.cfg.Enrollment.ApprovalLifetime = config.Duration(approvalLifetime)
}

// stateAnswer is the answer to a long poll of a host's state.
type stateAnswer struct {
	st  *api.HostState
	err error
}

// waitForState starts a long poll of a host's state in a bubble, and returns
// once the service has it waiting.
func (f *fleet) waitForState(h *testhost.Host, state string) <-chan stateAnswer {
	f.t.Helper()
	out := make(chan stateAnswer, 1)
	go func() {
		st, err := h.State(f.t.Context(), state, api.MaxWaitSeconds)
		out <- stateAnswer{st, err}
	}()
	synctest.Wait()
	if n := f.waiting(h); n != 1 {
		f.t.Fatalf("%d requests wait", n)
	}
	return out
}

func getState(t *testing.T, c <-chan stateAnswer) stateAnswer {
	t.Helper()
	synctest.Wait()
	select {
	case a := <-c:
		return a
	default:
		t.Fatal("the long poll did not end")
		return stateAnswer{}
	}
}

// awaiting is a host that an outsider accepted, with its first token.
func (f *fleet) awaiting(name string) *testhost.Host {
	f.t.Helper()
	h := f.host(name)
	f.signIn("otto").claim(h)
	must(f.t, h.Poll(f.t.Context()))
	if h.Token.HostState != api.HostAwaiting || h.Token.HostID == "" {
		f.t.Fatalf("the token is for a host %+v", h.Token)
	}
	return h
}

// events returns the names of a host's entries in the audit log, oldest first.
func (f *fleet) events(id string) []string {
	var out []string
	for _, e := range f.audit(store.AuditFilter{HostID: id}) {
		out = append(out, e.Event)
	}
	slices.Reverse(out)
	return out
}

// The owner's acceptance completes the device grant. Until staff approve the
// host, it may learn where it stands and nothing else.
func TestAwaitingHostMay(t *testing.T) { synctest.Test(t, testAwaitingHostMay) }

func testAwaitingHostMay(t *testing.T) {
	f := newFleet(t, withPoolTokens, withApprovalLifetime)
	h := f.awaiting("garage")
	ctx := t.Context()
	must(t, h.Login(ctx)) // after a restart, say
	if h.Token.HostState != api.HostAwaiting {
		t.Errorf("%+v", h.Token)
	}
	st, err := h.State(ctx, "", 0)
	must(t, err)
	if want := (api.HostState{State: api.HostAwaiting, HostID: h.Token.HostID, Owner: "otto", ApprovalExpiresIn: int64(approvalLifetime / time.Second)}); *st != want {
		t.Errorf("%+v, want %+v", *st, want)
	}
	status, err := h.StatusFor(&api.Desired{})
	must(t, err)
	for _, c := range []struct {
		name string
		call func() error
	}{
		{"desired", func() error { _, err := h.Desired(ctx, "", 0); return err }},
		{"status", func() error { return h.Report(ctx, status) }},
		{"pool token", func() error { _, err := h.PoolToken(ctx); return err }},
		{"audit", func() error {
			_, err := h.SendAudit(ctx, api.AuditBatch{StreamID: "s", First: 1, Lines: []string{"{}"}})
			return err
		}},
		{"logs", func() error {
			_, err := h.SendLogs(ctx, api.LogBatch{StreamID: "s", Source: "agent", First: 1})
			return err
		}},
	} {
		if err := c.call(); testhost.Code(err) != api.ErrHostAwaiting {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	m, err := f.srv.store.Host(ctx, h.Token.HostID)
	must(t, err)
	if !m.SeenAt.IsZero() || m.Status != nil {
		t.Errorf("seen %v, status %+v", m.SeenAt, m.Status)
	}
	if tokens, err := f.srv.store.LivePoolTokens(ctx, m.ID); err != nil || len(tokens) != 0 {
		t.Errorf("%d pool tokens: %v", len(tokens), err)
	}
	// Nobody needs to answer the code again, nor can.
	f.signIn("otto").expect(409, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true}, nil)
	wantCode(t, h.Poll(ctx), 400, errInvalidGrant)
	// A host that asks again is answered at once.
	must(t, h.Enroll(ctx))
	must(t, h.Poll(ctx))
	if h.Token.HostState != api.HostAwaiting {
		t.Errorf("%+v", h.Token)
	}
	// The code that was used once is refused. That it waits is recorded once.
	if got := f.events(m.ID); !slices.Equal(got, []string{"fleet.machine.requested", "fleet.enrollment.awaiting", "fleet.assertion.refused"}) {
		t.Errorf("%q", got)
	}
}

// What becomes of a host that waits for staff, as it sees it while it waits
// and once it asks again.
func TestAwaitingHostEnds(t *testing.T) {
	for _, c := range []struct {
		name   string
		before time.Duration // until the long poll begins
		end    func(f *fleet, id string)
		// what a long poll gets, and then a host that signs in again
		state   string
		login   string
		events  []string
		desired bool
	}{
		{"approved", 0, func(f *fleet, id string) { f.staff().post("/approvals/"+id, map[string]any{"approve": true}) },
			api.HostActive, "", []string{"fleet.machine.approved", "fleet.enrollment.finished"}, true},
		{"denied", 0, func(f *fleet, id string) { f.staff().post("/approvals/"+id, map[string]any{"approve": false}) },
			api.HostRefused, errInvalidClient, []string{"fleet.machine.denied"}, false},
		// Before the service forgets it.
		{"lapsed", approvalLifetime - 30*time.Second, func(*fleet, string) { time.Sleep(30 * time.Second) },
			api.HostLapsed, errUnauthorizedClient, nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFleet(t, withApprovalLifetime)
				h := f.awaiting("garage")
				id := h.Token.HostID
				time.Sleep(c.before)
				must(t, h.Login(t.Context())) // the token it had has expired
				waiting := f.waitForState(h, api.HostAwaiting)
				c.end(f, id)
				a := getState(t, waiting)
				if a.err != nil || a.st == nil || a.st.State != c.state || a.st.HostID != id {
					t.Fatalf("%+v %v, want %s", a.st, a.err, c.state)
				}
				st, err := h.State(t.Context(), "", 0)
				switch {
				case c.desired:
					if err != nil || st.State != api.HostActive {
						t.Errorf("%+v %v", st, err)
					}
					// The token it has is good for everything now.
					f.desired(h)
				case c.name == "denied":
					wantCode(t, err, 401, errInvalidToken)
				default:
					if err != nil || st.State != c.state {
						t.Errorf("%+v %v", st, err)
					}
				}
				err = h.Login(t.Context())
				if c.login == "" {
					must(t, err)
				} else if testhost.Code(err) != c.login {
					t.Errorf("signing in again: %v, want %s", err, c.login)
				}
				got := f.events(id)
				if want := append([]string{"fleet.machine.requested", "fleet.enrollment.awaiting"}, c.events...); !slices.Equal(got, want) {
					t.Errorf("%q, want %q", got, want)
				}
			})
		})
	}
}

// Once the service has removed a host whose time ran out, it forgets it, and
// its token no longer works.
func TestAwaitingHostForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet(t, withApprovalLifetime)
		h := f.awaiting("garage")
		id := h.Token.HostID
		pass(approvalLifetime + 10*time.Minute) // the service prunes every five minutes
		if _, err := f.srv.store.Host(t.Context(), id); err == nil {
			t.Fatal("still there")
		}
		_, err := h.State(t.Context(), "", 0)
		wantCode(t, err, 401, errInvalidToken)
		wantCode(t, h.Login(t.Context()), 400, errUnauthorizedClient)
		if got := f.events(id); !slices.Equal(got, []string{"fleet.machine.requested", "fleet.enrollment.awaiting", "fleet.machine.lapsed"}) {
			t.Errorf("%q", got)
		}
	})
}

// A long poll that staff answer while it waits gets their answer at once, and
// one that ends without an answer says nothing changed.
func TestAwaitingLongPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet(t, withApprovalLifetime)
		h := f.awaiting("garage")
		start := time.Now()
		st, err := h.State(t.Context(), api.HostAwaiting, 3600)
		if st != nil || err != nil || time.Since(start) != api.MaxWaitSeconds*time.Second {
			t.Errorf("%+v %v after %v", st, err, time.Since(start))
		}
		_, err = h.State(t.Context(), api.HostAwaiting, -1)
		wantCode(t, err, 400, errInvalidRequest)
		// Changes that are not staff's answer do not end it.
		waiting := f.waitForState(h, api.HostAwaiting)
		f.srv.hub.changed(h.Token.HostID)
		synctest.Wait()
		if len(waiting) != 0 {
			t.Fatal("answered without a change")
		}
		f.staff().post("/approvals/"+h.Token.HostID, map[string]any{"approve": true})
		if a := getState(t, waiting); a.err != nil || a.st.State != api.HostActive {
			t.Errorf("%+v %v", a.st, a.err)
		}
	})
}

// The owner accepts a machine, which misses that before its code expires, and
// asks again. It is not shown another code: it signs in. One that asks for a
// code all the same gets one that is answered already, lasts no longer than
// any, and that nobody else can claim.
func TestAwaitingHostMissedItsCode(t *testing.T) { synctest.Test(t, testAwaitingHostMissedItsCode) }

func testAwaitingHostMissedItsCode(t *testing.T) {
	f := newFleet(t)
	h, otto := f.host("x"), f.signIn("otto")
	id := otto.claim(h)
	pass(16 * time.Minute)
	wantCode(t, h.Poll(t.Context()), 400, "expired_token")
	must(t, h.Login(t.Context()))
	if h.Token.HostState != api.HostAwaiting || h.Token.HostID != id {
		t.Errorf("%+v", h.Token)
	}

	must(t, h.Enroll(t.Context()))
	if h.Enrolled.ExpiresIn > 15*60 {
		t.Errorf("the code lasts %d seconds", h.Enrolled.ExpiresIn)
	}
	// Another person who may add machines, staff, and the owner.
	for _, c := range []struct {
		p       *browser
		machine string
	}{{f.owner(), ""}, {f.staff(), id}, {otto, id}} {
		var info webEnrollmentInfo
		c.p.get("/enrollments/"+h.Enrolled.UserCode, &info)
		if info.State != "awaiting" || info.MachineID != c.machine {
			t.Errorf("%s sees %+v", c.p.who.Name, info)
		}
		c.p.expect(409, "POST", "/enrollments/"+h.Enrolled.UserCode, map[string]any{"accept": true}, nil)
	}
	must(t, h.Poll(t.Context()))
	if h.Token.HostState != api.HostAwaiting || h.Token.HostID != id {
		t.Errorf("%+v", h.Token)
	}
	m, err := f.srv.store.Host(t.Context(), id)
	must(t, err)
	if m.Owner != otto.who.Principal {
		t.Errorf("owned by %s", m.Owner)
	}
}

// Staff cannot approve a host once their time has run out, also before the
// service removes it, and the host is no longer listed for them.
func TestApprovedTooLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet(t, withApprovalLifetime)
		h := f.awaiting("garage")
		id := h.Token.HostID
		stan := f.staff()
		listed := func() int {
			var out struct{ Machines []struct{ ID string } }
			stan.get("/approvals", &out)
			var info webSessionInfo
			stan.get("/session", &info)
			if info.Awaiting != len(out.Machines) {
				t.Errorf("%d waiting, and %d listed", info.Awaiting, len(out.Machines))
			}
			return len(out.Machines)
		}
		pass(approvalLifetime - time.Minute)
		if n := listed(); n != 1 {
			t.Fatalf("%d listed", n)
		}
		time.Sleep(time.Minute)
		if m, err := f.srv.store.Host(t.Context(), id); err != nil || m.State != store.StateAwaiting {
			t.Fatalf("%+v %v", m, err)
		}
		if n := listed(); n != 0 {
			t.Errorf("%d listed", n)
		}
		stan.expect(409, "POST", "/approvals/"+id, map[string]any{"approve": true}, nil)
		wantCode(t, h.Login(t.Context()), 400, errUnauthorizedClient)
		if got := f.events(id); slices.Contains(got, "fleet.machine.approved") {
			t.Errorf("%q", got)
		}
	})
}

// The owner withdraws a machine that waits for staff. It learns at once that
// it was removed, and staff can no longer approve it.
func TestOwnerWithdrawsAwaitingHost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet(t, withApprovalLifetime)
		h := f.awaiting("garage")
		id := h.Token.HostID
		waiting := f.waitForState(h, api.HostAwaiting)
		otto := f.signIn("otto")
		otto.post("/machines/"+id+"/revoke", map[string]any{})
		a := getState(t, waiting)
		wantCode(t, a.err, 403, api.ErrHostRevoked)
		_, err := h.State(t.Context(), "", 0)
		wantCode(t, err, 403, api.ErrHostRevoked)
		wantCode(t, h.Login(t.Context()), 403, api.ErrHostRevoked)
		f.staff().expect(409, "POST", "/approvals/"+id, map[string]any{"approve": true}, nil)
		got := f.events(id)
		if want := []string{"fleet.machine.requested", "fleet.enrollment.awaiting", "fleet.machine.revoked", "fleet.access.refused"}; !slices.Equal(got, want) {
			t.Errorf("%q, want %q", got, want)
		}
		if m := otto.machine(id); m.State.Key != "revoked" {
			t.Errorf("%+v", m.State)
		}
	})
}

// A host that waits may not ask where it stands without limit.
func TestAwaitingStateLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet(t, withApprovalLifetime)
		h := f.awaiting("garage")
		var err error
		for range 130 {
			if _, err = h.State(t.Context(), "", 0); err != nil {
				break
			}
		}
		wantCode(t, err, 429, errSlowDown)
	})
}
