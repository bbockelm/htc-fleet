package server

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
)

type machineActivity struct {
	GPUs    bool        `json:"gpus"`
	Now     webNow      `json:"now"`
	Spans   []webSpan   `json:"spans"`
	Hours   []webBucket `json:"hours"`
	Days    []webBucket `json:"days"`
	Markers []webMarker `json:"markers"`
	Totals  webTotals   `json:"totals"`
}

type activityList struct {
	Buckets  []webBucket          `json:"buckets"`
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
		{Hour: &api.ActivityHour{Start: joined.Add(70 * time.Minute).Truncate(time.Hour), Source: "a", CPUCoreSeconds: 3600, JobsDone: 2, BytesIn: 1000}},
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

	checkMachineActivity(t, id, olive, stan, pat)
	checkFleetActivity(t, id, other.Token.HostID, olive, stan, end.Sub(joined.Add(70*time.Minute)))
}

func checkMachineActivity(t *testing.T, id string, olive, stan, pat *browser) {
	t.Helper()
	path := "/machines/" + id + "/activity?period=24h"
	var mine machineActivity
	olive.expect(http.StatusOK, "GET", path, nil, &mine)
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
