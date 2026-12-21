package server

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
	"github.com/bbockelm/htc-fleet/release"
)

type machineActivity struct {
	GPUs    bool          `json:"gpus"`
	Now     webNow        `json:"now"`
	Spans   []webSpan     `json:"spans"`
	Hours   []webBucket   `json:"hours"`
	Days    []webBucket   `json:"days"`
	Markers []webMarker   `json:"markers"`
	Jobs    []release.Job `json:"jobs"`
	Totals  webTotals     `json:"totals"`
	Change  *webChange    `json:"change"`
}

type activityList struct {
	Buckets  []webBucket          `json:"buckets"`
	Markers  []webMarker          `json:"markers"`
	Machines []webActivityMachine `json:"machines"`
}

func TestActivity(t *testing.T) { synctest.Test(t, testActivity) }

func testActivity(t *testing.T) {
	f := newFleet(t)
	h, other := f.joined(f.owner(), "one"), f.joined(f.signIn("pat", "members"), "two")
	id := h.Token.HostID
	joined := time.Now()
	time.Sleep(3 * time.Hour)
	if err := h.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	olive, stan, pat := f.owner(), f.staff(), f.signIn("pat", "members")
	end := time.Now().Add(-time.Minute)
	b := api.ActivityBatch{StreamID: "s", First: 1, Records: []api.ActivityRecord{
		{Interval: &api.ActivityInterval{Start: joined.Add(10 * time.Minute), End: joined.Add(70 * time.Minute), State: api.ActivityReady}},
		{Interval: &api.ActivityInterval{Start: joined.Add(70 * time.Minute), End: end, State: api.ActivityWorking, Why: "jobs have 4 cores"}},
		{Hour: &api.ActivityHour{Start: joined.Add(70 * time.Minute).Truncate(time.Hour), Source: "a", CPUCoreSeconds: 3600, JobsDone: 2, BytesIn: 1000},
			Jobs: ranJobs(joined)},
	}}
	if next, err := h.SendActivity(t.Context(), b); err != nil || next != 4 {
		t.Fatalf("next %d, %v", next, err)
	}
	b.Records = []api.ActivityRecord{{Interval: &api.ActivityInterval{Start: end, End: end.Add(time.Second), State: "off"}}}
	_, err := h.SendActivity(t.Context(), b)
	wantCode(t, err, 400, errInvalidRequest)
	// A batch is at most so long, and so is an interval.
	b.Records = make([]api.ActivityRecord, api.MaxActivityRecords+1)
	for i := range b.Records {
		b.Records[i].Interval = &api.ActivityInterval{Start: joined.Add(time.Duration(i) * time.Second), End: joined.Add(time.Duration(i+1) * time.Second),
			State: api.ActivityReady}
	}
	_, err = h.SendActivity(t.Context(), b)
	wantCode(t, err, 400, errInvalidRequest)
	b.Records = []api.ActivityRecord{{Interval: &api.ActivityInterval{Start: end.Add(-25 * time.Hour), End: end, State: api.ActivityReady}}}
	_, err = h.SendActivity(t.Context(), b)
	wantCode(t, err, 400, errInvalidRequest)

	checkMachineActivity(t, id, joined, olive, stan, pat)
	checkFleetActivity(t, id, other.Token.HostID, olive, stan, end.Sub(joined.Add(70*time.Minute)))
}

// ranJobs are two jobs that ran on a machine that joined then.
func ranJobs(joined time.Time) []release.Job {
	return []release.Job{
		{AP: "ap1.example.org", ID: "12.0", Project: "BioLab", Start: joined.Add(70 * time.Minute).UTC(), End: joined.Add(80 * time.Minute).UTC(),
			Ended: release.JobDone},
		{AP: "ap1.example.org", ID: "13.0", End: joined.Add(90 * time.Minute).UTC(), Ended: release.JobCut},
	}
}

// checkMachineJobs checks the jobs of a machine's page: the newest first,
// and nothing of them but these.
func checkMachineJobs(t *testing.T, body string, got []release.Job, joined time.Time) {
	t.Helper()
	var raw struct{ Jobs []map[string]any }
	if err := json.Unmarshal([]byte(body), &raw); err != nil || len(raw.Jobs) != 2 {
		t.Fatalf("%v: %s", err, body)
	}
	for _, j := range raw.Jobs {
		if keys := slices.Sorted(maps.Keys(j)); !slices.Equal(slices.DeleteFunc(keys, func(k string) bool {
			return slices.Contains([]string{"ap", "id", "project", "start", "end", "ended"}, k)
		}), nil) {
			t.Errorf("a job says more: %v", j)
		}
	}
	jobs := ranJobs(joined)
	if !reflect.DeepEqual(got, []release.Job{jobs[1], jobs[0]}) {
		t.Errorf("jobs %+v", got)
	}
}

func checkMachineActivity(t *testing.T, id string, joined time.Time, olive, stan, pat *browser) {
	t.Helper()
	path := "/machines/" + id + "/activity?period=24h"
	var mine machineActivity
	body := olive.expect(http.StatusOK, "GET", path, nil, &mine)
	checkMachineJobs(t, body, mine.Jobs, joined)
	if n := len(mine.Spans); n != 3 || mine.Spans[0].State != stateOff || mine.Spans[1].State != api.ActivityReady ||
		mine.Spans[2].State != api.ActivityWorking || !mine.Spans[2].End.Equal(time.Now()) {
		t.Errorf("spans %+v", mine.Spans)
	}
	if mine.Now.State != api.ActivityWorking || mine.Now.Why != "jobs have 4 cores" {
		t.Errorf("now %+v", mine.Now)
	}
	// Owners read no bytes of today.
	today := time.Now().Truncate(24 * time.Hour)
	if mine.Totals.CPUCoreSeconds != 3600 || mine.Totals.JobsDone != 2 || mine.Totals.BytesIn == nil || *mine.Totals.BytesIn != 0 ||
		mine.Totals.BytesTo == nil || !mine.Totals.BytesTo.Equal(today) ||
		mine.Totals.States[api.ActivityReady] != 3600 || mine.Totals.States[stateOff] < 590 {
		t.Errorf("totals %+v", mine.Totals)
	}
	if len(mine.Hours) != 24 || mine.Hours[23].BytesIn != nil || len(mine.Days) != 1 || mine.Days[0].BytesIn != nil {
		t.Errorf("hours %d %+v, days %+v", len(mine.Hours), mine.Hours[len(mine.Hours)-1], mine.Days)
	}
	var staff machineActivity
	stan.expect(http.StatusOK, "GET", path, nil, &staff)
	if b := staff.Hours[len(staff.Hours)-3].BytesIn; b == nil {
		t.Errorf("staff see no bytes by the hour: %+v", staff.Hours)
	}
	if b := staff.Totals.BytesIn; b == nil || *b != 1000 || staff.Totals.BytesTo != nil || len(staff.Days) != 1 || *staff.Days[0].BytesIn != 1000 {
		t.Errorf("staff totals %+v, days %+v", staff.Totals, staff.Days)
	}
	if !reflect.DeepEqual(staff.Jobs, mine.Jobs) {
		t.Errorf("staff see jobs %+v", staff.Jobs)
	}
	if status, _ := pat.request("GET", webPrefix+path, nil); status != http.StatusNotFound && status != http.StatusForbidden {
		t.Errorf("another person: %d", status)
	}
	if status, _ := olive.request("GET", webPrefix+"/machines/"+id+"/activity?period=week", nil); status != http.StatusBadRequest {
		t.Errorf("a strange period: %d", status)
	}

}

func checkFleetActivity(t *testing.T, id, other string, olive, stan *browser, worked time.Duration) {
	t.Helper()
	var list activityList
	olive.expect(http.StatusOK, "GET", "/machines/activity", nil, &list)
	if len(list.Machines) != 1 || list.Machines[0].ID != id || list.Machines[0].Now.State != api.ActivityWorking {
		t.Errorf("mine %+v", list.Machines)
	}
	if status, _ := olive.request("GET", webPrefix+"/fleet/activity", nil); status != http.StatusForbidden {
		t.Errorf("an owner read the fleet: %d", status)
	}
	stan.expect(http.StatusOK, "GET", "/fleet/activity?host="+id, nil, &list)
	if len(list.Machines) != 1 || len(list.Buckets) != 7*24 {
		t.Errorf("one machine: %d machines, %d buckets", len(list.Machines), len(list.Buckets))
	}
	stan.expect(http.StatusOK, "POST", "/fleet/activity", map[string]any{"period": "24h", "hosts": []string{id, other}}, &list)
	var working, off int64
	for _, b := range list.Buckets {
		working += b.States[api.ActivityWorking]
		off += b.States[stateOff]
	}
	if len(list.Machines) != 2 || working != int64(worked/time.Second) || off < 3*3600 {
		t.Errorf("two machines: %+v, working %d, off %d", list.Machines, working, off)
	}
	for _, m := range list.Machines {
		if m.ID == other && m.Now.State != stateOff {
			t.Errorf("the other is %+v", m.Now)
		}
	}
}

// The hours of an owner's machines are of those machines only.
func TestMyActivityHours(t *testing.T) { synctest.Test(t, testMyActivityHours) }

func testMyActivityHours(t *testing.T) {
	f := newFleet(t)
	olive, pat, hugo := f.owner(), f.signIn("pat", "members"), f.signIn("hugo", "members")
	a, b := f.joined(olive, "a"), f.joined(pat, "b")
	time.Sleep(time.Hour)
	for h, cores := range map[*testhost.Host]int64{a: 1, b: 4} {
		if err := h.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		end := time.Now()
		if _, err := h.SendActivity(t.Context(), api.ActivityBatch{StreamID: "s", First: 1, Records: []api.ActivityRecord{
			{Interval: &api.ActivityInterval{Start: end.Add(-time.Hour), End: end, State: api.ActivityWorking}},
			{Hour: &api.ActivityHour{Start: end.Add(-time.Hour).Truncate(time.Hour), Source: "a", CPUCoreSeconds: cores * 3600}},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	for p, cores := range map[*browser]int64{olive: 1, pat: 4, hugo: 0} {
		var list activityList
		p.expect(http.StatusOK, "GET", "/machines/activity", nil, &list)
		var got, working int64
		for _, b := range list.Buckets {
			got += b.CPUCoreSeconds
			working += b.States[api.ActivityWorking]
		}
		if n := len(list.Buckets); n != 7*24 || got != cores*3600 || list.Buckets[n-1].CPUCoreSeconds != got || working != min(cores, 1)*3600 {
			t.Errorf("%s: %d hours, %d core-seconds, %d working", p.who.Principal, n, got, working)
		}
	}
}

// Owners read the bytes that jobs moved only of whole days that are over,
// so that two reads do not tell what one job moved.
func TestActivityBytesByDay(t *testing.T) { synctest.Test(t, testActivityBytesByDay) }

func testActivityBytesByDay(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	id := h.Token.HostID
	time.Sleep(2 * time.Hour)
	if err := h.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	hour := time.Now().Truncate(time.Hour)
	send := func(first int64, at time.Time, in int64) {
		t.Helper()
		b := api.ActivityBatch{StreamID: "s", First: first, Records: []api.ActivityRecord{
			{Hour: &api.ActivityHour{Start: at, Source: "a", BytesIn: in, BytesOut: in / 10}}}}
		if _, err := h.SendActivity(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	send(1, hour, 5000)
	read := func(p *browser, path string) (machineActivity, activityList) {
		t.Helper()
		var m machineActivity
		var l activityList
		p.expect(http.StatusOK, "GET", "/machines/"+id+"/activity?period="+path, nil, &m)
		p.expect(http.StatusOK, "GET", "/machines/activity?period="+path, nil, &l)
		return m, l
	}
	before, beforeList := read(f.owner(), "7d")
	// A job moves data minutes later: the owner's pages do not change.
	time.Sleep(10 * time.Minute)
	send(2, hour, 7000)
	after, afterList := read(f.owner(), "7d")
	for _, m := range []machineActivity{before, after} {
		if m.Totals.BytesIn == nil || *m.Totals.BytesIn != 0 || m.Totals.BytesFrom == nil || m.Totals.BytesTo == nil {
			t.Errorf("today: totals %+v", m.Totals)
		}
		for _, d := range m.Days {
			if d.BytesIn != nil {
				t.Errorf("today: day %+v", d)
			}
		}
	}
	for _, l := range []activityList{beforeList, afterList} {
		if len(l.Machines) != 1 || l.Machines[0].Totals.BytesIn == nil || *l.Machines[0].Totals.BytesIn != 0 || l.Machines[0].Totals.BytesTo == nil {
			t.Errorf("today: machines %+v", l.Machines)
		}
	}
	// Staff read them as they come.
	staff, _ := read(f.staff(), "24h")
	if b := staff.Totals.BytesIn; b == nil || *b != 7000 {
		t.Errorf("staff: %+v", staff.Totals)
	}

	// Tomorrow, yesterday's are there, and not today's.
	time.Sleep(24 * time.Hour)
	if err := h.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	send(3, time.Now().Truncate(time.Hour), 300)
	mine, list := read(f.owner(), "24h")
	today := time.Now().Truncate(24 * time.Hour)
	if b := mine.Totals.BytesIn; b == nil || *b != 7000 || *mine.Totals.BytesOut != 700 || !mine.Totals.BytesTo.Equal(today) ||
		!mine.Totals.BytesFrom.Equal(today.Add(-24*time.Hour)) {
		t.Errorf("tomorrow: totals %+v", mine.Totals)
	}
	if len(mine.Days) != 2 || mine.Days[0].BytesIn == nil || *mine.Days[0].BytesIn != 7000 || mine.Days[1].BytesIn != nil {
		t.Errorf("tomorrow: days %+v", mine.Days)
	}
	if len(list.Machines) != 1 || *list.Machines[0].Totals.BytesIn != 7000 {
		t.Errorf("tomorrow: machines %+v", list.Machines)
	}
}

// A machine out of touch over a long weekend sends its hours late, and they
// count; those of days over more than five days are not taken.
func TestActivityLateHours(t *testing.T) { synctest.Test(t, testActivityLateHours) }

func testActivityLateHours(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	time.Sleep(8 * 24 * time.Hour)
	if err := h.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	today := time.Now().Truncate(24 * time.Hour)
	b := api.ActivityBatch{StreamID: "s", First: 1, Records: []api.ActivityRecord{
		{Hour: &api.ActivityHour{Start: today.Add(-5*24*time.Hour - time.Hour), Source: "a", CPUCoreSeconds: 1}},
		{Hour: &api.ActivityHour{Start: today.Add(-5 * 24 * time.Hour), Source: "a", CPUCoreSeconds: 10}},
		{Hour: &api.ActivityHour{Start: today.Add(-3 * 24 * time.Hour), Source: "a", CPUCoreSeconds: 100}},
	}}
	if _, err := h.SendActivity(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	var m machineActivity
	f.staff().expect(http.StatusOK, "GET", "/machines/"+h.Token.HostID+"/activity?period=7d", nil, &m)
	if m.Totals.CPUCoreSeconds != 110 {
		t.Errorf("core-seconds %d, want those of the last five days, 110", m.Totals.CPUCoreSeconds)
	}
}

// A batch is charged by its records, which compress to almost nothing.
func TestActivityCharged(t *testing.T) { synctest.Test(t, testActivityCharged) }

func testActivityCharged(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	at := time.Now().Truncate(time.Hour)
	b := api.ActivityBatch{StreamID: "s", First: 1, Records: make([]api.ActivityRecord, api.MaxActivityRecords)}
	for i := range b.Records {
		b.Records[i].Hour = &api.ActivityHour{Start: at} // no source: refused, and charged
	}
	for i := range 9 {
		_, err := h.SendActivity(t.Context(), b)
		if e, ok := err.(*testhost.Error); ok && e.Status == http.StatusTooManyRequests { //nolint:errorlint // the client returns it unwrapped
			if i < 4 {
				t.Errorf("slowed after %d batches", i)
			}
			return
		}
		wantCode(t, err, 400, errInvalidRequest)
	}
	t.Error("never slowed")
}

// The machine's page compares a period with the one before, and the lists of
// machines have their days where the page is.
func TestActivityDays(t *testing.T) { synctest.Test(t, testActivityDays) }

func testActivityDays(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	id := h.Token.HostID
	path := "/machines/" + id + "/activity?period=24h"
	joined := time.Now().Truncate(time.Hour)
	time.Sleep(51 * time.Hour)
	if err := h.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	end := time.Now().Truncate(time.Hour)
	olive, stan := f.owner(), f.staff()
	var m machineActivity
	olive.expect(http.StatusOK, "GET", path, nil, &m)
	if m.Change != nil {
		t.Errorf("nothing reported: %+v", m.Change)
	}
	m = machineActivity{}
	olive.expect(http.StatusOK, "GET", "/machines/"+id+"/activity?period=7d", nil, &m)
	if m.Change != nil {
		t.Errorf("a machine that is new: %+v", m.Change)
	}
	worked := func(from time.Time, hours int) api.ActivityRecord {
		return api.ActivityRecord{Interval: &api.ActivityInterval{Start: from, End: from.Add(time.Duration(hours) * time.Hour), State: api.ActivityWorking}}
	}
	if _, err := h.SendActivity(t.Context(), api.ActivityBatch{StreamID: "s", First: 1, Records: []api.ActivityRecord{
		worked(end.Add(-40*time.Hour), 2), worked(end.Add(-20*time.Hour), 3)}}); err != nil {
		t.Fatal(err)
	}
	m = machineActivity{}
	olive.expect(http.StatusOK, "GET", path, nil, &m)
	if m.Change == nil || m.Change.Working == nil || *m.Change.Working != 0.5 || m.Change.GPU != nil {
		t.Errorf("change %+v", m.Change)
	}

	var list activityList
	olive.expect(http.StatusOK, "GET", "/machines/activity?offset=-360", nil, &list)
	var asked struct{ Days map[string][]webBucket }
	stan.expect(http.StatusOK, "POST", "/fleet/activity/days", map[string]any{"hosts": []string{id}, "offset": -360}, &asked)
	for who, days := range map[string][]webBucket{"owner": list.Machines[0].Days, "staff": asked.Days[id]} {
		if len(days) != 8 {
			t.Fatalf("%s: %d days", who, len(days))
		}
		var working, off int64
		for i, d := range days {
			if d.Start.UTC().Hour() != 6 || i > 0 && d.Start.Sub(days[i-1].Start) != 24*time.Hour || d.BytesIn != nil {
				t.Errorf("%s: %+v", who, d)
			}
			working += d.States[api.ActivityWorking]
			off += d.States[stateOff]
		}
		// Off from when it joined, not before.
		if whole := int64(time.Since(joined) / time.Second); working != 5*3600 || off+working > whole || off+working < whole-3600 {
			t.Errorf("%s: working %d, off %d, of %d", who, working, off, whole)
		}
	}
	olive.expect(http.StatusBadRequest, "GET", "/machines/activity?offset=x", nil, nil)
	olive.expect(http.StatusForbidden, "POST", "/fleet/activity/days", map[string]any{"hosts": []string{id}}, nil)
	for _, bad := range []map[string]any{{}, {"hosts": make([]string, maxDayHosts+1)}, {"hosts": []string{id}, "offset": 5000}} {
		stan.expect(http.StatusBadRequest, "POST", "/fleet/activity/days", bad, nil)
	}
}

func TestActivityMarkers(t *testing.T) { synctest.Test(t, testActivityMarkers) }

func testActivityMarkers(t *testing.T) {
	f := newFleet(t)
	one, two := f.joined(f.owner(), "one"), f.joined(f.signIn("pat", "members"), "two")
	time.Sleep(20 * time.Minute)
	for _, h := range []*testhost.Host{one, two} {
		tr, err := testhost.OpenTrail(t.TempDir(), "h")
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			event, target, reason string
			details               map[string]any
		}{
			{"zygote.component.draining", "ep", "release chtc-spark 1.4; a job may finish", map[string]any{"Image": "x:1", "LimitSeconds": 60}},
			{"zygote.component.draining", "vpn", "the same", nil},
			{"zygote.release.proven", "sha256:1", "", map[string]any{"Name": "chtc-spark", "Version": "1.4", "Epoch": 3}},
			{"zygote.update.proven", "sha256:2", "", map[string]any{"Version": "0.9.4"}},
			{"zygote.owner.paused", "host", "", nil},
		} {
			e := audit.NewAppEvent(c.event, "agent")
			e.Time, e.Target, e.Outcome, e.Reason, e.Details = time.Now(), c.target, audit.OutcomeSuccess, c.reason, c.details
			tr.Note(e)
			time.Sleep(time.Second)
		}
		if err := errors.Join(h.Login(t.Context()), tr.Push(t.Context(), h), tr.Close()); err != nil {
			t.Fatal(err)
		}
	}
	var m machineActivity
	f.owner().expect(http.StatusOK, "GET", "/machines/"+one.Token.HostID+"/activity?period=24h", nil, &m)
	want := []webMarker{{Kind: "drain", Name: "ep", Reason: "release chtc-spark 1.4; a job may finish"}, {Kind: "drain", Name: "vpn", Reason: "the same"},
		{Kind: "update", Name: "chtc-spark 1.4"}, {Kind: "agent", Name: "0.9.4"}, {Kind: "pause"}}
	if len(m.Markers) != len(want) {
		t.Fatalf("%+v", m.Markers)
	}
	for i, got := range m.Markers {
		if got.At.IsZero() {
			t.Errorf("no time: %+v", got)
		}
		got.At = time.Time{}
		if got != want[i] {
			t.Errorf("got %+v, want %+v", got, want[i])
		}
	}
	// Owners read the marks of their own machines; somebody without
	// machines, none.
	for _, p := range []*browser{f.owner(), f.signIn("pat", "members"), f.signIn("hugo", "members")} {
		var list activityList
		p.expect(http.StatusOK, "GET", "/machines/activity", nil, &list)
		if mine := len(list.Machines); len(list.Markers) != 2*mine || mine > 0 && list.Markers[0].Hosts != 1 {
			t.Errorf("%s: %+v", p.who.Principal, list.Markers)
		}
	}
	for _, c := range []struct {
		ask  map[string]any
		n, m int
	}{{map[string]any{}, 2, 2}, {map[string]any{"hosts": []string{one.Token.HostID}, "summed": true}, 1, 0}} {
		var list activityList
		f.staff().expect(http.StatusOK, "POST", "/fleet/activity", c.ask, &list)
		if len(list.Markers) != 2 || list.Markers[0].Kind != "drain" || list.Markers[0].Hosts != c.n || list.Markers[0].Name != "" ||
			list.Markers[1].Name != "chtc-spark 1.4" || list.Markers[1].Hosts != c.n || len(list.Machines) != c.m {
			t.Errorf("%v: %+v, %d machines", c.ask, list.Markers, len(list.Machines))
		}
	}
}
