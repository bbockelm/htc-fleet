package store

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
)

// busy gives a host, which has cores, n hours from from in which jobs ran
// throughout and used one core.
func (x *timed) busy(id string, from time.Time, n int) {
	x.t.Helper()
	if _, err := x.db.ExecContext(x.t.Context(), `UPDATE hosts SET machine = '{"cpus":4,"gpu":"A","gpus":1,"product":"Box"}' WHERE id = ?`, id); err != nil {
		x.t.Fatal(err)
	}
	var records []api.ActivityRecord
	for i := range n {
		at := from.Add(time.Duration(i) * time.Hour)
		records = append(records, span(at, 60, "working", ""), hourRec(at, "a", counts{3600, 360, 1, 0, 10, 0}))
	}
	x.take(id, from.String(), 1, records...)
}

func TestHostSums(t *testing.T) {
	x := openTimed(t)
	t0 := x.at
	one, two := x.host("a"), x.host("b")
	x.at = t0.Add(60 * time.Hour)
	x.busy(one, t0, 60)
	x.busy(two, t0.Add(30*time.Hour), 1)
	for _, c := range []struct{ from, to, want int }{
		{0, 60, 60}, {0, 48, 48}, {5, 60, 55}, {5, 50, 45}, {24, 48, 24}, {3, 9, 6}, {20, 26, 6}, {48, 60, 12}, {7, 7, 0},
	} {
		got, err := x.HostSums(t.Context(), []string{one}, t0.Add(time.Duration(c.from)*time.Hour), t0.Add(time.Duration(c.to)*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		n := got[one]
		if c.want == 0 {
			if len(got) != 0 {
				t.Errorf("hours %d to %d: %+v, want none", c.from, c.to, n)
			}
			continue
		}
		if len(got) != 1 || n.CPUCoreSeconds != int64(c.want)*3600 || n.JobsDone != int64(c.want) || n.States["working"] != time.Duration(c.want)*time.Hour {
			t.Errorf("hours %d to %d: %+v, want %d hours", c.from, c.to, n, c.want)
		}
	}
	if got, err := x.HostSums(t.Context(), nil, t0, x.at); err != nil || len(got) != 2 || got[two].JobsDone != 1 {
		t.Errorf("all: %+v, %v", got, err)
	}
}

func TestHostDays(t *testing.T) {
	x := openTimed(t)
	t0 := x.at
	one, two := x.host("a"), x.host("b")
	x.at = t0.Add(60 * time.Hour)
	x.busy(one, t0, 60)
	// Six hours behind UTC, the day begins at 6:00.
	got, err := x.HostDays(t.Context(), []string{one, two}, t0.Add(2*time.Hour), x.at, -6*time.Hour)
	if err != nil || len(got) != 1 {
		t.Fatalf("%+v, %v", got, err)
	}
	var hours []float64
	for i, d := range got[one] {
		if want := t0.Add(time.Duration(i*24-18) * time.Hour); !d.Start.Equal(want) {
			t.Errorf("day %d starts %v, want %v", i, d.Start, want)
		}
		hours = append(hours, d.States["working"].Hours())
	}
	if len(hours) != 4 || hours[0] != 4 || hours[1] != 24 || hours[2] != 24 || hours[3] != 6 {
		t.Errorf("hours %v", hours)
	}
}

func TestSpanSums(t *testing.T) {
	x := openTimed(t)
	t0 := x.at
	id := x.host("a")
	x.at = t0.Add(100*time.Hour + 30*time.Minute)
	x.busy(id, t0, 100)
	// The last hour is half over, and jobs ran in all of it so far.
	x.take(id, "now", 1, span(t0.Add(100*time.Hour), 30, "working", ""))
	at := func(h float64) time.Time { return t0.Add(time.Duration(h * float64(time.Hour))) }
	cases := []struct{ from, to, want float64 }{
		{0, 100.5, 100.5}, {0, 24, 24}, {1.5, 1.75, 0.25}, {1.5, 3.25, 1.75}, {1, 3, 2}, {20.5, 80.25, 59.75}, {23.5, 24.5, 1},
		{24, 72, 48}, {30, 30, 0}, {100.25, 100.5, 0.25}, {-50, 3, 3}, {99, 100.5, 1.5},
	}
	var spans []CountingSpan
	for _, c := range cases {
		spans = append(spans, CountingSpan{HostID: id, From: at(c.from), To: at(c.to)})
	}
	spans = append(spans, CountingSpan{HostID: "another", From: t0, To: x.at})
	check := func(name string, kept time.Time) {
		t.Helper()
		got, err := x.SpanSums(t.Context(), spans, kept)
		if err != nil || len(got) != len(spans) {
			t.Fatalf("%s: %d, %v", name, len(got), err)
		}
		for i, c := range cases {
			if h := got[i].WorkingSeconds / 3600; math.Abs(h-c.want) > 0.001 {
				t.Errorf("%s: hours %v to %v: %v, want %v", name, c.from, c.to, h, c.want)
			}
			// A job ends in each of the 100 whole hours, and of an hour in
			// part, its part counts.
			if j, want := got[i].JobsDone, max(0, min(c.to, 100)-max(c.from, 0)); math.Abs(j-want) > 0.001 {
				t.Errorf("%s: jobs %v to %v: %v, want %v", name, c.from, c.to, j, want)
			}
		}
		if got[len(cases)].Any() {
			t.Errorf("%s: a machine without activity has %+v", name, got[len(cases)])
		}
	}
	check("all hours kept", time.Time{})
	// Without the hours of the first two days, their parts are those of
	// the days.
	if _, err := x.db.ExecContext(t.Context(), `DELETE FROM activity_hourly WHERE hour_ms < ?`, millis(at(30))); err != nil {
		t.Fatal(err)
	}
	cases[10].want = 3 // the days before the machine have nothing
	check("hours dropped", at(30))
}

func TestGroupHours(t *testing.T) {
	x := openTimed(t)
	t0 := x.at
	id := x.host("a")
	x.at = t0.Add(100*time.Hour + 30*time.Minute)
	x.busy(id, t0, 100)
	x.take(id, "now", 1, span(t0.Add(100*time.Hour), 30, "working", ""))
	at := func(h float64) time.Time { return t0.Add(time.Duration(h * float64(time.Hour))) }
	spans := []CountingSpan{
		{HostID: id, From: at(1.5), To: at(3.25)}, {HostID: id, From: at(2), To: at(4)}, {HostID: "another", From: t0, To: x.at},
		{HostID: id, From: at(100), To: x.at}, {HostID: id, From: at(7), To: at(7)},
	}
	got, err := x.GroupHours(t.Context(), spans, []int{0, 1, 0, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	var s []string
	for _, g := range got {
		s = append(s, fmt.Sprintf("%d@%g:%g", g.Group, g.Hour.Sub(t0).Hours(), g.WorkingSeconds/3600))
	}
	// A span to now has all of the hour that it is in.
	if want := "0@1:0.5 0@2:1 1@2:1 0@3:0.25 1@3:1 2@100:0.5"; strings.Join(s, " ") != want {
		t.Errorf("got %s, want %s", strings.Join(s, " "), want)
	}
	if _, err := x.GroupHours(t.Context(), spans, []int{0}); err == nil {
		t.Error("groups that do not match the spans")
	}
	if got, err := x.GroupHours(t.Context(), nil, nil); err != nil || len(got) != 0 {
		t.Errorf("no spans: %+v, %v", got, err)
	}
}

func TestOwnerSums(t *testing.T) {
	x := openTimed(t)
	t0 := x.at
	olive, pat := Actor{Principal: "olive", Name: "Olive"}, Actor{Principal: "pat", Name: "Pat"}
	one, two, three := x.ownedHost(olive, "a"), x.ownedHost(olive, "b"), x.ownedHost(pat, "c")
	x.at = t0.Add(30 * time.Hour)
	x.busy(one, t0, 30)
	x.busy(two, t0, 2)
	x.busy(three, t0, 5)
	got, err := x.OwnerSums(t.Context())
	if err != nil || len(got) != 2 || got["olive"].WorkingSeconds != 32*3600 || got["olive"].GPUSeconds != 32*360 || got["pat"].CPUCoreSeconds != 5*3600 ||
		got["olive"].JobsDone != 32 || got["pat"].JobsDone != 5 {
		t.Errorf("%+v, %v", got, err)
	}
	if err := x.Revoke(t.Context(), olive, two); err != nil {
		t.Fatal(err)
	}
	lenders, err := x.Lenders(t.Context())
	if err != nil || len(lenders) != 2 {
		t.Fatalf("%+v, %v", lenders, err)
	}
	for _, l := range lenders {
		if l.Product != "Box" || !l.GPU || l.TeamID != "" || l.Owner == "" || l.OwnerName == "" {
			t.Errorf("%+v", l)
		}
	}
	if got, err := x.OwnerSums(t.Context()); err != nil || got["olive"].WorkingSeconds != 32*3600 {
		t.Errorf("after a machine left: %+v, %v", got, err)
	}
}

func TestFleetMarkers(t *testing.T) {
	x := openTimed(t)
	t0 := x.at
	x.at = t0.Add(30 * time.Hour)
	send := func(id string, minutes int, name, target string) {
		e := event(name, "agent", "success", t0.Add(time.Duration(minutes)*time.Minute))
		e.Target = target
		stream, lines := records(t, e.Time, e)
		if _, err := x.TakeTrail(t.Context(), id, stream, 1, lines, plenty, asIs); err != nil {
			t.Fatal(err)
		}
	}
	one, two := x.host("a"), x.host("b")
	send(one, 10, "zygote.release.proven", "new")
	send(one, 20, "zygote.release.proven", "new")
	send(two, 30, "zygote.release.proven", "new")
	send(two, 40, "zygote.release.proven", "other")
	send(two, 400, "zygote.release.proven", "new")
	send(two, 50, "zygote.component.started", "new")
	show := func(hosts ...string) string {
		got, err := x.FleetMarkers(t.Context(), hosts, MarkerEvents, t0, x.at, 3*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, m := range got {
			out = append(out, m.At.Sub(t0).String()+" "+m.Target+" "+strings.Repeat("*", m.Hosts))
		}
		return strings.Join(out, ", ")
	}
	if got, want := show(), "10m0s new **, 40m0s other *, 6h40m0s new *"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if got, want := show(one), "10m0s new *"; got != want {
		t.Errorf("one: got %s, want %s", got, want)
	}
	if markers, err := x.Markers(t.Context(), one, t0, x.at); err != nil || len(markers) != 2 || markers[0].Target != "new" {
		t.Errorf("%+v, %v", markers, err)
	}
}
