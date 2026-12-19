package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

const (
	activityPerMinute, activityBurst = 1 << 20, 4 << 20
	// activityRecordCost is what each record of a batch is charged on top
	// of the bytes of the body, which compress well: the work is by record.
	activityRecordCost = 256
	// activityLate is how long before today the hours a machine sends may
	// be of: what owners read of a day changes only for two days.
	activityLate = 48 * time.Hour

	// stateOff is the state of a time that no record of the machine covers.
	stateOff = "off"
	// joinGap is the longest gap between two intervals that is not shown as
	// off: the machine sent them at different times.
	joinGap = 2 * time.Minute
	// nowWithin is how recent a machine's last interval must be to say what
	// it does now.
	nowWithin = 5 * time.Minute
	// maxFleetHosts is how many machines a fleet request may name.
	maxFleetHosts = 10_000
)

// periods are the lengths of time that the pages show.
var periods = map[string]time.Duration{"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour}

// apiActivity takes records of what a host did.
func (s *Server) apiActivity(w http.ResponseWriter, r *http.Request, q *request) {
	var b api.ActivityBatch
	end, ok := s.readBatch(w, r, q.host.ID, s.activityIntake, &b)
	defer end()
	if !ok {
		return
	}
	s.activityIntake.share.take(q.host.ID, len(b.Records)*activityRecordCost)
	switch {
	case b.StreamID == "" || len(b.StreamID) > 128 || cleanText(b.StreamID, 128) != b.StreamID:
		apiError(w, http.StatusBadRequest, errInvalidRequest, "stream_id is not usable")
		return
	case b.First < 1:
		apiError(w, http.StatusBadRequest, errInvalidRequest, "first must be 1 or more")
		return
	case len(b.Records) > api.MaxActivityRecords:
		apiError(w, http.StatusBadRequest, errInvalidRequest, "a batch has at most "+strconv.Itoa(api.MaxActivityRecords)+" records")
		return
	}
	next, err := s.store.TakeActivity(r.Context(), q.host.ID, b.StreamID, b.First, b.Records, s.activityLimits(), cleanText)
	switch {
	case errors.Is(err, store.ErrRevoked):
		revoked(w)
	case errors.Is(err, store.ErrActivityBatch):
		apiError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
	case err != nil:
		s.apiFail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, api.Ack{Next: next})
	}
}

// activityLimits are those of the configuration, or its defaults where it
// has none.
func (s *Server) activityLimits() store.ActivityLimits {
	a := s.cfg.Activity
	if a.Keep <= 0 {
		a.Keep = config.Duration(90 * 24 * time.Hour)
	}
	if a.PerMachineMB <= 0 {
		a.PerMachineMB = 10
	}
	return store.ActivityLimits{Keep: a.Keep.D(), PerHost: int64(a.PerMachineMB) << 20, Late: activityLate}
}

// webSpan is a time in one state.
type webSpan struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	State string    `json:"state"`
	Why   string    `json:"why,omitempty"`
}

// webTotals add up what machines did. States are seconds, by state; off is
// time within the period that no record covers.
type webTotals struct {
	States         map[string]int64 `json:"states"`
	CPUCoreSeconds int64            `json:"cpu_core_s"`
	GPUSeconds     int64            `json:"gpu_s"`
	JobsDone       int64            `json:"jobs_done"`
	JobsCut        int64            `json:"jobs_cut"`
	// Owners read bytes only of whole days, in UTC, that are over: not for
	// each hour, nor for today.
	BytesIn  *int64 `json:"bytes_in,omitempty"`
	BytesOut *int64 `json:"bytes_out,omitempty"`
	// BytesFrom and BytesTo are there when the bytes are those of the days
	// from BytesFrom to BytesTo, the end of yesterday, and not of the
	// period.
	BytesFrom *time.Time `json:"bytes_from,omitempty"`
	BytesTo   *time.Time `json:"bytes_to,omitempty"`
}

// wholeDays sets the bytes of t to those of days, which are what hosts did
// from from to to.
func (t *webTotals) wholeDays(days *store.ActivityTotals, from, to time.Time) {
	in, sent := days.BytesIn, days.BytesOut
	t.BytesIn, t.BytesOut, t.BytesFrom, t.BytesTo = &in, &sent, &from, &to
}

// byDays are the days whose bytes owners read in a period from from: from
// the day from is in to the start of today, now.
func byDays(from, now time.Time) (time.Time, time.Time) {
	return from.Truncate(24 * time.Hour), now.Truncate(24 * time.Hour)
}

// webBucket is what machines did in an hour or a day.
type webBucket struct {
	Start time.Time `json:"start"`
	webTotals
}

// webMarker is something from a machine's audit trail on its timeline.
type webMarker struct {
	At     time.Time `json:"at"`
	Kind   string    `json:"kind"` // update, rollback, agent, agent_rollback, drain, pause or resume
	Detail string    `json:"detail,omitempty"`
}

var markerKinds = map[string]string{
	"zygote.release.proven": "update", "zygote.release.rolled_back": "rollback",
	"zygote.update.proven": "agent", "zygote.update.rolled_back": "agent_rollback",
	"zygote.component.draining": "drain", "zygote.owner.paused": "pause", "zygote.owner.resumed": "resume",
}

// webNow is what a machine does at the moment.
type webNow struct {
	State string     `json:"state"`
	Why   string     `json:"why,omitempty"`
	Since *time.Time `json:"since,omitempty"`
}

// window is the part of the period in which a host was in the fleet.
type window struct{ from, to time.Time }

func hostWindow(h *store.Host, from, to time.Time) window {
	w := window{from: from, to: to}
	if h.CreatedAt.After(w.from) {
		w.from = h.CreatedAt
	}
	if h.State == store.StateRevoked && !h.RevokedAt.IsZero() && h.RevokedAt.Before(w.to) {
		w.to = h.RevokedAt
	}
	return w
}

// overlap is how long [a, b) and w share.
func (w window) overlap(a, b time.Time) time.Duration {
	return max(minTime(b, w.to).Sub(maxTime(a, w.from)), 0)
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// period reads the period of a request, or answers it and returns false.
func period(w http.ResponseWriter, name string, now time.Time) (from time.Time, ok bool) {
	if name == "" {
		name = "7d"
	}
	d, ok := periods[name]
	if !ok {
		webError(w, http.StatusBadRequest, "bad_period", "The period is 24h or 7d.")
		return time.Time{}, false
	}
	return now.Add(-d), true
}

// totals turns store totals into what the pages read, with off for the
// time in w that no state covers. Bytes are left out without bytes.
func totals(t *store.ActivityTotals, off time.Duration, bytes bool) webTotals {
	out := webTotals{States: map[string]int64{}, CPUCoreSeconds: t.CPUCoreSeconds, GPUSeconds: t.GPUSeconds, JobsDone: t.JobsDone, JobsCut: t.JobsCut}
	var known time.Duration
	for state, d := range t.States {
		out.States[state] = int64(d / time.Second)
		known += d
	}
	if off -= known; off >= time.Second {
		out.States[stateOff] = int64(off / time.Second)
	}
	if bytes {
		in, sent := t.BytesIn, t.BytesOut
		out.BytesIn, out.BytesOut = &in, &sent
	}
	return out
}

// hourly puts the hours of hosts, summed, into a bucket for each hour from
// from to to, with off for the hosts' windows that nothing covers.
func hourly(hours []store.ActivityHour, windows map[string]window, from, to time.Time, bytes bool) ([]webBucket, store.ActivityTotals, time.Duration) {
	type sum struct {
		t   store.ActivityTotals
		off time.Duration
	}
	var buckets []*sum
	first := from.Truncate(time.Hour)
	for at := first; at.Before(to); at = at.Add(time.Hour) {
		b := &sum{}
		for _, w := range windows {
			b.off += w.overlap(maxTime(at, from), at.Add(time.Hour))
		}
		buckets = append(buckets, b)
	}
	for i := range hours {
		h := &hours[i]
		k := int(h.Start.Sub(first) / time.Hour)
		if k < 0 || k >= len(buckets) {
			continue
		}
		buckets[k].t.Add(&h.ActivityTotals)
	}
	out := make([]webBucket, len(buckets))
	var all store.ActivityTotals
	var off time.Duration
	for i, b := range buckets {
		out[i] = webBucket{Start: first.Add(time.Duration(i) * time.Hour), webTotals: totals(&b.t, b.off, bytes)}
		all.Add(&b.t)
		off += b.off
	}
	return out, all, off
}

// spans fills the gaps between a machine's intervals with off, from from to
// now. A gap of less than joinGap goes to the interval before it.
func spans(ivs []store.ActivityInterval, w window) []webSpan {
	out := []webSpan{}
	at := w.from
	for _, iv := range ivs {
		if gap := iv.Start.Sub(at); gap >= joinGap {
			out = append(out, webSpan{Start: at, End: iv.Start, State: stateOff})
		} else if n := len(out); n > 0 && gap > 0 {
			out[n-1].End = iv.Start
		} else if gap > 0 {
			iv.Start = at
		}
		out = append(out, webSpan{Start: iv.Start, End: iv.End, State: iv.State, Why: iv.Why})
		at = iv.End
	}
	if gap := w.to.Sub(at); gap >= nowWithin || len(out) == 0 && gap > 0 {
		out = append(out, webSpan{Start: at, End: w.to, State: stateOff})
	} else if n := len(out); n > 0 {
		out[n-1].End = w.to
	}
	return out
}

// nowOf says what a host does, from its last interval.
func nowOf(last map[string]store.ActivityInterval, h *store.Host) webNow {
	iv, ok := last[h.ID]
	if !ok || h.State != store.StateActive {
		return webNow{State: stateOff}
	}
	return webNow{State: iv.State, Why: iv.Why, Since: &iv.Start}
}

// webMachineActivity is a machine's timeline: its states, its hours and what
// its trail says, for the last 24 hours or 7 days.
func (s *Server) webMachineActivity(w http.ResponseWriter, r *http.Request, q *request) {
	to := time.Now()
	from, ok := period(w, r.URL.Query().Get("period"), to)
	if !ok {
		return
	}
	ctx, h := r.Context(), q.host
	win := hostWindow(h, from, to)
	ivs, err := s.store.Intervals(ctx, h.ID, win.from, win.to)
	var hours, days []store.ActivityHour
	var markers []store.Marker
	if err == nil {
		hours, err = s.store.ActivitySums(ctx, []string{h.ID}, from.Truncate(time.Hour), to, false, false)
	}
	if err == nil {
		days, err = s.store.ActivitySums(ctx, []string{h.ID}, from.Truncate(24*time.Hour), to, true, false)
	}
	if err == nil {
		markers, err = s.store.Markers(ctx, h.ID, from, to)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	// Owners see what jobs moved by the whole day: in an hour with one job,
	// it is that job's, and so is what today's grew by between two reads.
	buckets, all, off := hourly(hours, map[string]window{h.ID: win}, from, to, q.staff)
	dayFrom, today := byDays(from, to)
	out := struct {
		From    time.Time   `json:"from"`
		To      time.Time   `json:"to"`
		GPUs    bool        `json:"gpus"`
		Now     webNow      `json:"now"`
		Spans   []webSpan   `json:"spans"`
		Hours   []webBucket `json:"hours"`
		Days    []webBucket `json:"days"`
		Markers []webMarker `json:"markers"`
		Totals  webTotals   `json:"totals"`
	}{From: from, To: to, GPUs: h.Machine.GPU != "", Spans: spans(ivs, win), Hours: buckets, Days: []webBucket{}, Markers: []webMarker{},
		Totals: totals(&all, off, true)}
	out.Now = webNow{State: stateOff}
	if n := len(out.Spans); n > 0 && h.State == store.StateActive {
		last := out.Spans[n-1]
		out.Now = webNow{State: last.State, Why: last.Why, Since: &last.Start}
	}
	var whole store.ActivityTotals
	for i := range days {
		d := &days[i]
		over := d.Start.Before(today)
		if over {
			whole.Add(&d.ActivityTotals)
		}
		out.Days = append(out.Days, webBucket{Start: d.Start, webTotals: totals(&d.ActivityTotals, 0, q.staff || over)})
	}
	if !q.staff {
		out.Totals.wholeDays(&whole, dayFrom, today)
	}
	for _, m := range markers {
		out.Markers = append(out.Markers, webMarker{At: m.At, Kind: markerKinds[m.Event], Detail: cleanText(m.Detail, maxMessage)})
	}
	writeJSON(w, http.StatusOK, out)
}

// webActivityMachine is one machine in a list of what machines did.
type webActivityMachine struct {
	ID       string    `json:"id"`
	Label    string    `json:"label"`
	Owner    string    `json:"owner,omitempty"`
	OwnerWho webPerson `json:"owner_person"`
	Product  string    `json:"product"`
	GPUs     bool      `json:"gpus"`
	Now      webNow    `json:"now"`
	Totals   webTotals `json:"totals"`
}

// activityOf sums what hosts did in the period, by the hour and by machine.
// Staff read bytes by the hour; others, of whole days.
func (s *Server) activityOf(ctx context.Context, q *request, hosts []*store.Host, from, to time.Time) ([]webBucket, []webActivityMachine, error) {
	ids := make([]string, 0, len(hosts))
	windows := map[string]window{}
	for _, h := range hosts {
		if h.State == store.StateActive || h.State == store.StateRevoked && h.RevokedAt.After(from) {
			ids = append(ids, h.ID)
			windows[h.ID] = hostWindow(h, from, to)
		}
	}
	var hours, perHost, perHostDays []store.ActivityHour
	var last map[string]store.ActivityInterval
	var who people
	var err error
	dayFrom, today := byDays(from, to)
	if len(ids) > 0 {
		hours, err = s.store.ActivitySums(ctx, ids, from.Truncate(time.Hour), to, false, false)
		if err == nil {
			perHost, err = s.store.ActivitySums(ctx, ids, from.Truncate(time.Hour), to, false, true)
		}
		if err == nil && !q.staff {
			perHostDays, err = s.store.ActivitySums(ctx, ids, dayFrom, today, true, true)
		}
	}
	if err == nil {
		last, err = s.store.ActivityNow(ctx, to.Add(-nowWithin))
	}
	if err == nil {
		who, err = s.people(ctx, owners(hosts)...)
	}
	if err != nil {
		return nil, nil, err
	}
	buckets, _, _ := hourly(hours, windows, from, to, q.staff)
	byHost, byHostDays := map[string]*store.ActivityTotals{}, map[string]*store.ActivityTotals{}
	for i := range perHost {
		byHost[perHost[i].Host] = &perHost[i].ActivityTotals
	}
	for i := range perHostDays {
		byHostDays[perHostDays[i].Host] = &perHostDays[i].ActivityTotals
	}
	machines := []webActivityMachine{}
	for _, h := range hosts {
		win, ok := windows[h.ID]
		if !ok {
			continue
		}
		t := byHost[h.ID]
		if t == nil {
			t = &store.ActivityTotals{}
		}
		m := webActivityMachine{ID: h.ID, Label: h.Label, Owner: display(h.OwnerName, h.Owner),
			OwnerWho: who.show(q, h.Owner, h.OwnerName), Product: h.Machine.Product, GPUs: h.Machine.GPU != "", Now: nowOf(last, h),
			Totals: totals(t, win.overlap(win.from, win.to), true)}
		if !q.staff {
			d := byHostDays[h.ID]
			if d == nil {
				d = &store.ActivityTotals{}
			}
			m.Totals.wholeDays(d, dayFrom, today)
		}
		machines = append(machines, m)
	}
	return buckets, machines, nil
}

// webMyActivity is what the person's machines did in the last 7 days, or 24
// hours.
func (s *Server) webMyActivity(w http.ResponseWriter, r *http.Request, q *request) {
	to := time.Now()
	from, ok := period(w, r.URL.Query().Get("period"), to)
	if !ok {
		return
	}
	hosts, err := s.store.HostsOwnedBy(r.Context(), q.session.Principal)
	var machines []webActivityMachine
	if err == nil {
		_, machines, err = s.activityOf(r.Context(), q, hosts, from, to)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": from, "to": to, "machines": machines})
}

// webFleetActivity is what machines did, summed by the hour, and each
// machine's totals: of the machines named, or of all.
func (s *Server) webFleetActivity(w http.ResponseWriter, r *http.Request, q *request) {
	var ask struct {
		Period string   `json:"period"`
		Hosts  []string `json:"hosts"`
	}
	if r.Method == http.MethodPost {
		if !readJSON(w, r, 1<<20, &ask) {
			return
		}
	} else {
		ask.Period, ask.Hosts = r.URL.Query().Get("period"), r.URL.Query()["host"]
	}
	if len(ask.Hosts) > maxFleetHosts {
		webError(w, http.StatusBadRequest, "too_many", "Ask for at most "+strconv.Itoa(maxFleetHosts)+" machines.")
		return
	}
	to := time.Now()
	from, ok := period(w, ask.Period, to)
	if !ok {
		return
	}
	hosts, err := s.store.Hosts(r.Context())
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	if len(ask.Hosts) > 0 {
		want := map[string]bool{}
		for _, id := range ask.Hosts {
			want[id] = true
		}
		hosts = slices.DeleteFunc(hosts, func(h *store.Host) bool { return !want[h.ID] })
	}
	buckets, machines, err := s.activityOf(r.Context(), q, hosts, from, to)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": from, "to": to, "buckets": buckets, "machines": machines})
}
