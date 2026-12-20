package store

import (
	"errors"
	"math"
	"testing"
	"time"
)

// The sums of all time that are kept are those that are read afresh, as days
// end, as machines send what they did late, and as people are forgotten.
func TestAllTime(t *testing.T) {
	x := openTimed(t)
	t0 := x.at
	olive, pat := Actor{Principal: "olive", Name: "Olive"}, Actor{Principal: "pat", Name: "Pat"}
	one, two, three := x.ownedHost(olive, "a"), x.ownedHost(olive, "b"), x.ownedHost(pat, "c")
	at := func(d time.Duration) time.Time { return t0.Add(d + 123456789) } // not on a millisecond, as time.Now is
	x.at = at(30*time.Hour + 10*time.Minute)
	x.busy(one, t0, 30)
	x.busy(three, t0, 5)
	hour := func(h float64) time.Time { return t0.Add(time.Duration(h * float64(time.Hour))) }
	spans := func() []CountingSpan {
		return []CountingSpan{
			{HostID: one, TeamID: "t", From: t0, To: x.at},
			{HostID: one, TeamID: "u", From: hour(-10), To: hour(2.5)},
			{HostID: two, TeamID: "t", InstitutionID: "i", From: hour(10.25), To: x.at},
			{HostID: three, TeamID: "u", From: t0, To: hour(20)},
			{HostID: one, TeamID: "v", From: hour(100).Add(30 * time.Second), To: x.at},
		}
	}
	near := func(a, b Contribution) bool {
		return math.Abs(a.WorkingSeconds-b.WorkingSeconds) < 0.01 && math.Abs(a.ReadySeconds-b.ReadySeconds) < 0.01 &&
			math.Abs(a.CPUCoreSeconds-b.CPUCoreSeconds) < 0.01 && math.Abs(a.GPUSeconds-b.GPUSeconds) < 0.01 &&
			math.Abs(a.JobsDone-b.JobsDone) < 0.01
	}
	owners := func() map[string]Contribution {
		//nolint:gosec // columns of this package
		rows, err := x.read.QueryContext(t.Context(), `SELECT owner, `+contributed("")+` FROM activity_daily WHERE owner != '' GROUP BY owner`)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]Contribution{}
		for rows.Next() {
			var o string
			var c Contribution
			if err := c.scan(rows, &o); err != nil {
				t.Fatal(err)
			}
			out[o] = c
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		return out
	}
	check := func(name string) {
		t.Helper()
		sp := spans()
		want, err := x.SpanSums(t.Context(), sp, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			got, err := x.SpanTotals(t.Context(), sp, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			for i := range sp {
				if !near(got[i], want[i]) {
					t.Errorf("%s: span %d: %+v, want %+v", name, i, got[i], want[i])
				}
			}
			people, err := x.OwnerSums(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			wantPeople := owners()
			if len(people) != len(wantPeople) {
				t.Errorf("%s: %+v, want %+v", name, people, wantPeople)
			}
			for o, w := range wantPeople {
				if !near(people[o], w) {
					t.Errorf("%s: %s: %+v, want %+v", name, o, people[o], w)
				}
			}
		}
	}
	check("first")
	x.at = at(80 * time.Hour)
	x.busy(two, hour(70), 9)
	check("days over")
	// Late, to days that are over.
	x.take(two, "late", 1, span(hour(12), 60, "working", ""), span(hour(13), 30, "ready", ""))
	x.take(one, "now", 1, span(hour(79), 30, "working", ""))
	check("late")
	// Pat is forgotten once the machine is gone.
	if _, err := x.db.ExecContext(t.Context(), `DELETE FROM hosts WHERE id = ?`, three); err != nil {
		t.Fatal(err)
	}
	if _, err := x.db.ExecContext(t.Context(), `INSERT INTO people (principal, name, email, eppn, first_at, last_at) VALUES ('pat', 'Pat', '', '', 0, 0)
		ON CONFLICT (principal) DO UPDATE SET last_at = 0`); err != nil {
		t.Fatal(err)
	}
	if err := x.Prune(t.Context(), Lifetimes{SessionIdle: time.Hour, Session: time.Hour, Approval: time.Hour, RoutineAudit: time.Hour,
		Trail: time.Hour, People: time.Hour, Login: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if _, ok := owners()["pat"]; ok {
		t.Fatal("pat is not forgotten")
	}
	check("forgotten")
	// Within the minute after a day ends, it is not over yet.
	x.at = at(96*time.Hour + 30*time.Second)
	x.take(one, "now", 2, span(hour(95.75), 15, "working", ""))
	check("as the day ends")
	x.at = at(96*time.Hour + 2*time.Minute)
	check("the day over")
	// A span that starts within the hour that is not over.
	x.at = at(100*time.Hour + 10*time.Minute)
	x.take(one, "now", 3, span(hour(100), 10, "ready", ""))
	check("within the hour")
}
