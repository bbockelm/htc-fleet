package server

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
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
		{Hour: &api.ActivityHour{Start: joined.Add(70 * time.Minute).Truncate(time.Hour), CPUCoreSeconds: 3600, JobsDone: 2, BytesIn: 1000}},
	}}
	if next, err := h.SendActivity(t.Context(), b); err != nil || next != 4 {
		t.Fatalf("next %d, %v", next, err)
	}
	b.Records = []api.ActivityRecord{{Interval: &api.ActivityInterval{Start: end, End: end.Add(time.Second), State: "off"}}}
	_, err := h.SendActivity(t.Context(), b)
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
	if mine.Totals.CPUCoreSeconds != 3600 || mine.Totals.JobsDone != 2 || mine.Totals.BytesIn == nil || *mine.Totals.BytesIn != 1000 ||
		mine.Totals.States[api.ActivityReady] != 3600 || mine.Totals.States[stateOff] < 590 {
		t.Errorf("totals %+v", mine.Totals)
	}
	if len(mine.Hours) != 24 || mine.Hours[23].BytesIn != nil || len(mine.Days) != 1 || *mine.Days[0].BytesIn != 1000 {
		t.Errorf("hours %d %+v, days %+v", len(mine.Hours), mine.Hours[len(mine.Hours)-1], mine.Days)
	}
	var staff machineActivity
	stan.expect(http.StatusOK, "GET", path, nil, &staff)
	if b := staff.Hours[len(staff.Hours)-3].BytesIn; b == nil {
		t.Errorf("staff see no bytes by the hour: %+v", staff.Hours)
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
