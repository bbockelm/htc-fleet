package store

import (
	"errors"
	"testing"
	"time"

	"authelia.com/provider/oauth2"

	"github.com/bbockelm/htc-fleet/api"
)

// accessToken stores an access token of a client under a signature.
func accessToken(t *testing.T, s *Store, id, signature string) {
	t.Helper()
	c, err := s.OAuth().GetClient(t.Context(), id)
	noErr(t, err)
	r := oauth2.NewRequest()
	r.ID, r.Client, r.Session = "request "+signature, c, &oauth2.DefaultSession{}
	r.Session.SetExpiresAt(oauth2.AccessToken, time.Now().Add(time.Hour))
	noErr(t, s.OAuth().CreateAccessTokenSession(t.Context(), signature, r))
}

// A host that its owner accepted, and that waits for staff, has its key and
// its tokens until staff answer or the time for that runs out. It is not seen
// before they approve it, and joins once they have.
func TestAwaitingHost(t *testing.T) {
	const lifetime = 14 * 24 * time.Hour
	for _, c := range []struct {
		name string
		end  func(x *timed, h *Host)
		// what is left of the host, its key, its tokens and its request
		host, key, tokens bool
		event             Event
		refused           bool
	}{
		{"approved", func(x *timed, h *Host) { noErr(x.t, x.ApproveHost(x.t.Context(), stan, h.ID, lifetime)) }, true, true, true, MachineApproved, false},
		{"denied", func(x *timed, h *Host) { noErr(x.t, x.Deny(x.t.Context(), stan, h.ID)) }, false, false, false, MachineDenied, true},
		{"lapsed", func(x *timed, _ *Host) {
			x.at = x.at.Add(lifetime + time.Minute)
			noErr(x.t, x.Prune(x.t.Context(), Lifetimes{Approval: lifetime, Session: time.Hour, SessionIdle: time.Hour, RoutineAudit: 1000 * time.Hour}))
		}, false, false, false, MachineLapsed, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := openTimed(t)
			ctx := t.Context()
			id := client(t, x.Store)
			_, sig := x.ask(id, api.Machine{Hostname: "garage"})
			h, err := x.Claim(ctx, Actor{Principal: "otto", Name: "Otto"}, &Enrollment{ClientID: id, Signature: sig, Machine: api.Machine{Hostname: "garage"}},
				"garage", "p", false)
			noErr(t, err)
			if h.State != StateAwaiting {
				t.Fatalf("state %s", h.State)
			}
			// The library sees the owner's approval, and hands out tokens.
			o := x.OAuth()
			noErr(t, o.DecideDeviceCodeSession(ctx, sig, func() oauth2.DeviceAuthorizeRequester {
				r, err := o.GetDeviceCodeSession(ctx, sig, nil)
				noErr(t, err)
				ApproveRequest(r)
				return r
			}()))
			if r, err := o.GetDeviceCodeSession(ctx, sig, nil); err != nil || r.GetStatus() != oauth2.DeviceAuthorizeStatusApproved {
				t.Fatalf("the request is %v: %v", r.GetStatus(), err)
			}
			accessToken(t, x.Store, id, "token")
			noErr(t, x.Joined(ctx, h, "192.0.2.7"))
			// It is recorded once, however often it gets credentials.
			noErr(t, x.Waiting(ctx, h, "192.0.2.7"))
			noErr(t, x.Waiting(ctx, h, "192.0.2.7"))
			x.at = x.at.Add(time.Minute)
			noErr(t, x.Seen(ctx, h, "192.0.2.7"))
			if got, err := x.Host(ctx, h.ID); err != nil || !got.SeenAt.IsZero() {
				t.Fatalf("seen before staff approved it: %v %v", got.SeenAt, err)
			}
			if n := len(x.audited(EnrollmentAwaiting)); n != 1 {
				t.Errorf("%d entries that it waits", n)
			}

			c.end(x, h)
			if got := len(x.audited(c.event)); got != 1 {
				t.Errorf("%d entries of %s", got, c.event.Name)
			}
			_, err = x.Host(ctx, h.ID)
			if c.host != (err == nil) {
				t.Errorf("host: %v", err)
			}
			_, err = o.GetClient(ctx, id)
			if c.key != (err == nil) || err != nil && !errors.Is(err, oauth2.ErrNotFound) {
				t.Errorf("key: %v", err)
			}
			_, err = o.GetAccessTokenSession(ctx, "token", nil)
			if c.tokens != (err == nil) {
				t.Errorf("token: %v", err)
			}
			if r, err := o.GetDeviceCodeSession(ctx, sig, nil); c.host && (err != nil || r.GetStatus() != oauth2.DeviceAuthorizeStatusApproved) ||
				!c.host && err == nil && r.GetStatus() != oauth2.DeviceAuthorizeStatusDenied {
				t.Errorf("the request: %v", err)
			}
			if contact, err := x.ContactOf(ctx, id); err != nil || contact.Refused.IsZero() != !c.refused {
				t.Errorf("refusal %+v %v", contact, err)
			}
			if !c.host {
				return
			}
			// It joins at its next contact, once.
			h.State = StateActive
			for range 2 {
				x.at = x.at.Add(time.Minute)
				noErr(t, x.Seen(ctx, h, "192.0.2.7"))
				if h, err = x.Host(ctx, h.ID); err != nil || h.SeenAt.IsZero() {
					t.Fatalf("not seen: %v", err)
				}
			}
			if n := len(x.audited(EnrollmentFinished)); n != 1 {
				t.Errorf("joined %d times", n)
			}
		})
	}
}

// Only a host that waits for staff is recorded as waiting.
func TestWaitingNeedsAwaitingHost(t *testing.T) {
	x := openTimed(t)
	id := x.host("lab")
	h, err := x.Host(t.Context(), id)
	noErr(t, err)
	if err := x.Waiting(t.Context(), h, ""); !errors.Is(err, ErrState) {
		t.Errorf("%v", err)
	}
}

// claimAwaiting has a person who may not add machines claim one, which then
// waits for staff.
func (x *timed) claimAwaiting(hostname string) *Host {
	x.t.Helper()
	id := client(x.t, x.Store)
	_, sig := x.ask(id, api.Machine{Hostname: hostname})
	h, err := x.Claim(x.t.Context(), Actor{Principal: "otto", Name: "Otto"}, &Enrollment{ClientID: id, Signature: sig, Machine: api.Machine{Hostname: hostname}},
		hostname, "p", false)
	noErr(x.t, err)
	if h.State != StateAwaiting {
		x.t.Fatalf("state %s", h.State)
	}
	return h
}

// Staff may approve a host only while their time lasts, and its owner may
// withdraw it meanwhile. A host whose time has run out is no longer listed,
// also before the service removes it.
func TestAwaitingHostDecisions(t *testing.T) {
	const lifetime = 24 * time.Hour
	approve := func(x *timed, h *Host) error { return x.ApproveHost(x.t.Context(), stan, h.ID, lifetime) }
	withdraw := func(x *timed, h *Host) error {
		return x.Revoke(x.t.Context(), Actor{Principal: "otto", Name: "Otto"}, h.ID)
	}
	deny := func(x *timed, h *Host) error { return x.Deny(x.t.Context(), stan, h.ID) }
	for _, c := range []struct {
		name   string
		after  time.Duration
		decide func(*timed, *Host) error
		listed bool   // before the decision
		err    error  // of the decision
		state  string // afterwards; empty if the host is gone
		event  Event
		detail string
	}{
		{"approved in time", lifetime - time.Minute, approve, true, nil, StateActive, MachineApproved, "Otto had confirmed its code."},
		{"approved as time runs out", lifetime, approve, false, ErrState, StateAwaiting, Event{}, ""},
		{"approved too late", lifetime + time.Minute, approve, false, ErrState, StateAwaiting, Event{}, ""},
		{"withdrawn by its owner", time.Hour, withdraw, true, nil, StateRevoked, MachineRevoked, "It had yet to be approved."},
		{"withdrawn after the time ran out", lifetime + time.Minute, withdraw, false, nil, StateRevoked, MachineRevoked, "It had yet to be approved."},
		{"denied after the time ran out", lifetime + time.Minute, deny, false, nil, "", MachineDenied, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := openTimed(t)
			ctx := t.Context()
			h := x.claimAwaiting("garage")
			x.at = x.at.Add(c.after)
			hosts, err := x.HostsAwaiting(ctx, lifetime)
			noErr(t, err)
			if listed := len(hosts) == 1 && hosts[0].ID == h.ID; listed != c.listed || len(hosts) > 1 {
				t.Errorf("listed: %v", hosts)
			}
			if err := c.decide(x, h); !errors.Is(err, c.err) {
				t.Fatalf("%v, want %v", err, c.err)
			}
			got, err := x.Host(ctx, h.ID)
			switch {
			case c.state == "" && !errors.Is(err, ErrNotFound):
				t.Errorf("still there: %v", err)
			case c.state != "" && (err != nil || got.State != c.state):
				t.Errorf("state %+v: %v", got, err)
			}
			if hosts, err = x.HostsAwaiting(ctx, lifetime); err != nil || len(hosts) != 0 {
				t.Errorf("listed afterwards: %v %v", hosts, err)
			}
			if c.event.Name == "" {
				return
			}
			entries := x.audited(c.event)
			if len(entries) != 1 || c.detail != "" && entries[0].Detail != c.detail {
				t.Errorf("%+v", entries)
			}
		})
	}
}
