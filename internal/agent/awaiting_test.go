package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/api"
)

// lapsedNote is what the owner is told if staff's time ran out.
const lapsedNote = "staff did not approve this machine in time. To ask again: sudo htc-zygote enroll"

// approvalLife is how long staff have in these tests.
const approvalLife = 6 * time.Hour

// awaitingWorld is a newcomer whose owner's approval waits for staff.
func awaitingWorld(t *testing.T, f func(*testing.T, *world)) {
	t.Helper()
	newcomer(t, func(t *testing.T, w *world) {
		w.fleet.StaffDecide(true)
		w.fleet.ApprovalLife = approvalLife
		w.want(sample("1"))
		f(t, w)
	})
}

// enrollFor enrolls until it is over, or for at most a day.
func (w *world) enrollFor(show func(EnrollEvent)) {
	ctx, cancel := context.WithTimeout(w.t.Context(), 24*time.Hour)
	defer cancel()
	w.agent.enroll(ctx, show)
}

// The owner's approval completes the enrollment, and then the machine waits for
// staff as long as they take, with no code to show again. It runs nothing and
// sends nothing meanwhile.
func TestEnrollAwaitsStaff(t *testing.T) {
	for _, c := range []struct {
		name    string
		after   time.Duration // from the owner's approval
		offline bool          // when staff decide
		end     func(w *world)
		last    EnrollEvent
		ended   string
	}{
		{"approved", 3 * time.Hour, false, func(w *world) { w.fleet.Approve() }, EnrollEvent{Done: true}, ""},
		{"turned down", 3 * time.Hour, false, func(w *world) { w.fleet.Deny() },
			EnrollEvent{Fail: "staff turned this machine down"}, api.HostRefused},
		{"lapsed", approvalLife, false, func(w *world) { w.fleet.Lapse() },
			EnrollEvent{Fail: lapsedNote}, api.HostLapsed},
		// The machine cannot ask at the moment, and finds later that the
		// service has forgotten it, which may be passing trouble. Only the
		// end of staff's time tells.
		{"turned down while out of reach", 3 * time.Hour, true, func(w *world) { w.fleet.Deny() },
			EnrollEvent{Fail: lapsedNote}, api.HostLapsed},
		{"lapsed while out of reach", approvalLife, true, func(w *world) { w.fleet.Lapse() },
			EnrollEvent{Fail: lapsedNote}, api.HostLapsed},
	} {
		t.Run(c.name, func(t *testing.T) {
			awaitingWorld(t, func(t *testing.T, w *world) {
				w.start(0)
				var events []EnrollEvent
				var accepted time.Time
				w.enrollFor(func(ev EnrollEvent) {
					events = append(events, ev)
					switch {
					case ev.Code != nil:
						time.AfterFunc(time.Minute, func() {
							accepted = time.Now()
							if err := w.fleet.Decide(ev.Code.UserCode, true); err != nil {
								t.Error(err)
							}
						})
					case ev.Awaiting != nil:
						if c.offline {
							time.AfterFunc(c.after-10*time.Minute, func() { w.setOffline(true) })
							time.AfterFunc(c.after+10*time.Minute, func() { w.setOffline(false) })
						}
						time.AfterFunc(c.after, func() { c.end(w) })
					}
				})
				if len(events) != 3 || events[0].Code == nil || events[1].Awaiting == nil || events[2] != c.last {
					t.Fatalf("%+v", events)
				}
				if a := events[1].Awaiting; a.Owner != "Olive Owner" || a.Until.Sub(accepted.Add(approvalLife)).Abs() > 10*time.Second {
					t.Errorf("%+v, accepted at %v", a, accepted)
				}
				if n := w.fleet.Requests("device"); n != 1 {
					t.Errorf("%d codes", n)
				}
				if n := w.fleet.Requests("held back"); n != 0 {
					t.Errorf("asked %d times for what it may not have", n)
				}
				o := w.agent.overview()
				if c.ended == "" {
					w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
					if !o.Enrolled || o.Awaiting != nil {
						t.Errorf("%+v", o)
					}
					return
				}
				if o.Enrolled || o.Awaiting == nil || o.Awaiting.Ended != c.ended {
					t.Errorf("%+v", o)
				}
				time.Sleep(time.Hour)
				w.docker.mu.Lock()
				defer w.docker.mu.Unlock()
				if w.runs("ep", "1") || w.fleet.Status() != nil {
					t.Error("it ran or reported")
				}
			})
		})
	}
}

// A machine that waits keeps doing so when the agent starts again, and only
// asks where it stands.
func TestAwaitingAfterRestart(t *testing.T) {
	awaitingWorld(t, func(t *testing.T, w *world) {
		w.start(0)
		w.enrollFor(func(ev EnrollEvent) {
			if ev.Code != nil {
				_ = w.fleet.Decide(ev.Code.UserCode, true)
			}
			if ev.Awaiting != nil {
				w.stop() // ends the enrollment too
			}
		})
		<-w.gone
		w.stop = nil
		w.start(0)
		time.Sleep(2 * time.Hour)
		if o := w.agent.overview(); o.Enrolled || o.Awaiting == nil || o.Awaiting.Owner != "Olive Owner" {
			t.Fatalf("%+v", o)
		}
		// It waits with long polls, and no more.
		if n := w.fleet.Requests("state"); n < 100 || n > 130 {
			t.Errorf("%d requests in two hours", n)
		}
		if n := w.fleet.Requests("device"); n != 1 {
			t.Errorf("%d codes", n)
		}
		if n := w.fleet.Requests("held back"); n != 0 {
			t.Errorf("asked %d times for what it may not have", n)
		}
		w.fleet.Approve()
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		// The audit trail goes to the service now.
		w.until("the trail", 10*time.Minute, func() bool {
			names := strings.Join(w.fleet.Received().Audit, "\n")
			return strings.Contains(names, auditAwaiting) && strings.Contains(names, auditEnrolled)
		})
	})
}

// The owner approves the machine after the person at it gave up waiting for
// that. The agent finds out by itself.
func TestAwaitingNobodyWatched(t *testing.T) {
	awaitingWorld(t, func(t *testing.T, w *world) {
		w.start(0)
		ctx, cancel := context.WithCancel(t.Context())
		w.agent.enroll(ctx, func(ev EnrollEvent) {
			if ev.Code != nil {
				time.AfterFunc(time.Minute, func() { _ = w.fleet.Decide(ev.Code.UserCode, true) })
				cancel()
			}
		})
		w.until("the wait", 15*time.Minute, func() bool { o := w.agent.overview(); return o.Awaiting != nil && o.Awaiting.Owner != "" })
		// Another terminal sees where it stands.
		var events []EnrollEvent
		go w.enrollFor(func(ev EnrollEvent) { events = append(events, ev) })
		time.Sleep(time.Minute)
		w.fleet.Approve()
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		time.Sleep(time.Minute)
		if len(events) != 2 || events[0].Awaiting == nil || !events[1].Done {
			t.Errorf("%+v", events)
		}
		if n := w.fleet.Requests("held back"); n != 0 {
			t.Errorf("asked %d times for what it may not have", n)
		}
	})
}

// The owner accepts the machine while it cannot reach the service, until its
// code has expired. It is not shown another code: it was accepted.
func TestAcceptedWhileOutOfReach(t *testing.T) {
	awaitingWorld(t, func(t *testing.T, w *world) {
		w.start(0)
		var events []EnrollEvent
		w.enrollFor(func(ev EnrollEvent) {
			events = append(events, ev)
			switch {
			case ev.Code != nil:
				w.setOffline(true)
				time.AfterFunc(time.Minute, func() { _ = w.fleet.Decide(ev.Code.UserCode, true) })
				time.AfterFunc(w.fleet.CodeLife+5*time.Minute, func() { w.setOffline(false) })
			case ev.Awaiting != nil:
				time.AfterFunc(time.Hour, w.fleet.Approve)
			}
		})
		codes, accepted := 0, 0
		for _, ev := range events {
			switch {
			case ev.Code != nil:
				codes++
			case ev.Awaiting != nil:
				accepted++
			case strings.Contains(ev.Note, "expired"):
				t.Errorf("told %q", ev.Note)
			}
		}
		if codes != 1 || accepted != 1 || !events[len(events)-1].Done {
			t.Errorf("%+v", events)
		}
		if n := w.fleet.Requests("device"); n != 1 {
			t.Errorf("%d codes", n)
		}
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

// The service has lost a machine that it knew, and its owner enrolls it again,
// now as somebody whose machines staff must approve. The service's answer
// wins over what the machine remembers: it waits for staff, runs nothing
// meanwhile, and asks no more than any machine that waits.
func TestEnrolledAgainAwaitsStaff(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(sample("1"))
		w.start(0)
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		// It asks for what is next, and waits for that past the time that
		// it waits for staff.
		time.Sleep(10 * time.Second)
		w.fleet.LoseHosts(true)
		w.fleet.StaffDecide(true)
		var events []EnrollEvent
		var meanwhile Overview
		var state, tokens int
		w.enrollFor(func(ev EnrollEvent) {
			events = append(events, ev)
			switch {
			case ev.Code != nil:
				if err := w.fleet.Decide(ev.Code.UserCode, true); err != nil {
					t.Error(err)
				}
			case ev.Awaiting != nil:
				state, tokens = w.fleet.Requests("state"), w.fleet.Requests("token")
				time.AfterFunc(time.Hour, func() {
					meanwhile = w.agent.overview()
					state, tokens = w.fleet.Requests("state")-state, w.fleet.Requests("token")-tokens
					w.fleet.Approve()
				})
			}
		})
		if len(events) != 3 || events[0].Code == nil || events[1].Awaiting == nil || !events[2].Done {
			t.Fatalf("%+v", events)
		}
		if meanwhile.Enrolled || meanwhile.Awaiting == nil || meanwhile.Awaiting.Owner != "Olive Owner" || meanwhile.Idle == "" {
			t.Errorf("while it waited: %+v", meanwhile)
		}
		if state < 50 || state > 70 || tokens > 8 { // tokens last ten minutes here
			t.Errorf("%d long polls and %d tokens in an hour", state, tokens)
		}
		if n := w.fleet.Requests("held back"); n != 0 {
			t.Errorf("asked %d times for what it may not have", n)
		}
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		// It began to wait once, and joined at first and once staff approved
		// it: the answer to what it asked before did not end the wait.
		count := func(event string) int {
			return strings.Count(strings.Join(w.fleet.Received().Audit, "\n"), `.`+event+`"`)
		}
		w.until("the trail", 10*time.Minute, func() bool { return count(auditEnrolled) >= 2 })
		time.Sleep(10 * time.Minute)
		if a, e := count(auditAwaiting), count(auditEnrolled); a != 1 || e != 2 {
			t.Errorf("began to wait %d times, and joined %d times", a, e)
		}
	})
}

// The service acts for a while as if it did not know the machine. That is not
// staff's answer, so the machine goes on waiting.
func TestAwaitingThroughTrouble(t *testing.T) {
	awaitingWorld(t, func(t *testing.T, w *world) {
		w.start(0)
		var events []EnrollEvent
		w.enrollFor(func(ev EnrollEvent) {
			events = append(events, ev)
			switch {
			case ev.Code != nil:
				_ = w.fleet.Decide(ev.Code.UserCode, true)
			case ev.Awaiting != nil:
				w.fleet.Unknown(true)
				time.AfterFunc(2*time.Hour, func() {
					if o := w.agent.overview(); o.Awaiting == nil || o.Awaiting.Ended != "" || o.ServiceProblem == "" {
						t.Errorf("%+v", o)
					}
					w.fleet.Unknown(false)
					time.AfterFunc(time.Hour, w.fleet.Approve)
				})
			}
		})
		if len(events) != 3 || !events[2].Done {
			t.Fatalf("%+v", events)
		}
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

// Once a machine knows that staff did not approve it, it asks nothing more, so
// it cannot start to run without its owner knowing; also after a restart.
// Enrolling it again starts over.
func TestNotApprovedStaysOut(t *testing.T) {
	awaitingWorld(t, func(t *testing.T, w *world) {
		pub, err := PublicKey(w.cfg)
		if err != nil {
			t.Fatal(err)
		}
		w.start(0)
		var last EnrollEvent
		w.enrollFor(func(ev EnrollEvent) {
			last = ev
			switch {
			case ev.Code != nil:
				_ = w.fleet.Decide(ev.Code.UserCode, true)
			case ev.Awaiting != nil:
				time.AfterFunc(time.Hour, w.fleet.Lapse)
			}
		})
		if last.Fail != lapsedNote {
			t.Fatalf("%+v", last)
		}
		// An old service would let it in all the same.
		w.fleet.Register(pub)
		tokens := w.fleet.Requests("token")
		time.Sleep(2 * time.Hour)
		w.end()
		w.start(0)
		time.Sleep(2 * time.Hour)
		if n := w.fleet.Requests("token") - tokens; n != 0 {
			t.Errorf("%d token requests", n)
		}
		if o := w.agent.overview(); o.Enrolled || o.Awaiting == nil || o.Awaiting.Ended != api.HostLapsed {
			t.Errorf("%+v", o)
		}
		w.docker.mu.Lock()
		ran := w.runs("ep", "1")
		w.docker.mu.Unlock()
		if ran || w.fleet.Status() != nil {
			t.Error("it ran or reported")
		}

		// Its owner asks again, and the service lets it in.
		var events []EnrollEvent
		w.enrollFor(func(ev EnrollEvent) { events = append(events, ev) })
		if len(events) != 1 || !events[0].Done {
			t.Fatalf("%+v", events)
		}
		w.until("version 1", 5*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

// The name of the owner comes from the service, and is shown in a terminal:
// what would control the terminal is left out.
func TestAwaitingOwnerPrintable(t *testing.T) {
	awaitingWorld(t, func(t *testing.T, w *world) {
		w.fleet.Owner = "Olive\x1b]0;pwned\x07 Owner\r\n"
		w.start(0)
		var owner string
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w.agent.enroll(ctx, func(ev EnrollEvent) {
			switch {
			case ev.Code != nil:
				_ = w.fleet.Decide(ev.Code.UserCode, true)
			case ev.Awaiting != nil:
				owner = ev.Awaiting.Owner
				cancel()
			}
		})
		if want := "Olive ]0;pwned  Owner  "; owner != want {
			t.Errorf("%q, want %q", owner, want)
		}
		if o := w.agent.overview(); o.Awaiting == nil || o.Awaiting.Owner != owner {
			t.Errorf("%+v", o.Awaiting)
		}
	})
}
