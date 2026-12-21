package server

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/release"
)

const (
	activityPerMinute, activityBurst = 1 << 20, 4 << 20
	// activityRecordCost is what each record of a batch is charged on top
	// of the bytes of the body, which compress well: the work is by record.
	activityRecordCost = 256
	// activityLate is how long before today the hours a machine sends may
	// be of: what owners read of a day changes only for five days.
	activityLate = 5 * 24 * time.Hour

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
	// maxDayHosts is how many machines a request for their days may name.
	maxDayHosts = 200
	// markEvery is the time in which the same event on several machines is
	// one mark.
	markEvery = 3 * time.Hour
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

// webMarker is something from a machine's audit trail on its timeline, or
// from those of several machines.
type webMarker struct {
	At     time.Time `json:"at"`
	Kind   string    `json:"kind"`             // update, rollback, agent, agent_rollback, drain, pause or resume
	Name   string    `json:"name,omitempty"`   // the release and its version, the version of the agent, or the component
	Reason string    `json:"reason,omitempty"` // why
	Hosts  int       `json:"hosts,omitempty"`  // how many machines
}

var markerKinds = map[string]string{
	"zygote.release.proven": "update", "zygote.release.rolled_back": "rollback",
	"zygote.update.proven": "agent", "zygote.update.rolled_back": "agent_rollback",
	"zygote.component.draining": "drain", "zygote.owner.paused": "pause", "zygote.owner.resumed": "resume",
}

// fleetMarkers are the events that the chart of several machines shows.
var fleetMarkers = []string{"zygote.release.proven", "zygote.release.rolled_back", "zygote.component.draining"}

// detailKeys are what the trail notes with these events besides the reason.
var detailKeys = []string{"Name", "Version", "Epoch", "ReleaseDigest", "Container", "Image", "LimitSeconds"}

// marker turns an event into a mark. releases are the names of releases.
func marker(releases map[string]store.ReleaseName, event, target, detail string) webMarker {
	m := webMarker{Kind: markerKinds[event]}
	noted, why := map[string]string{}, []string{}
	for _, part := range strings.Split(detail, "; ") {
		if k, v, ok := strings.Cut(part, ": "); ok && slices.Contains(detailKeys, k) {
			noted[k] = v
		} else if part != "" {
			why = append(why, part)
		}
	}
	switch m.Kind {
	case "update", "rollback":
		r := releases[target]
		m.Name = strings.TrimSpace(cmp.Or(noted["Name"], r.Name) + " " + cmp.Or(noted["Version"], r.Version))
	case "agent":
		m.Name = noted["Version"]
	case "drain":
		m.Name = target
	}
	m.Name, m.Reason = cleanText(m.Name, 200), cleanText(strings.Join(why, "; "), maxMessage)
	return m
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

// webMachineActivity is a machine's timeline: its states, its hours, what
// its trail says and the jobs that ended, for the last 24 hours or 7 days.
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
	var jobs []release.Job
	var releases map[string]store.ReleaseName
	var change *webChange
	if err == nil {
		hours, err = s.store.ActivitySums(ctx, []string{h.ID}, from.Truncate(time.Hour), to, false)
	}
	if err == nil {
		days, err = s.store.ActivitySums(ctx, []string{h.ID}, from.Truncate(24*time.Hour), to, true)
	}
	if err == nil {
		markers, err = s.store.Markers(ctx, h.ID, from, to)
	}
	if err == nil {
		jobs, err = s.store.Jobs(ctx, h.ID, from, to, store.MaxHostJobs)
	}
	if err == nil && len(markers) > 0 {
		releases, err = s.store.ReleaseNames(ctx)
	}
	if err == nil {
		change, err = s.changeOf(ctx, h, to.Sub(from), to)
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
		// Jobs ended in the period, the newest first.
		Jobs   []release.Job `json:"jobs"`
		Totals webTotals     `json:"totals"`
		Change *webChange    `json:"change,omitempty"`
	}{From: from, To: to, GPUs: h.Machine.GPU != "", Spans: spans(ivs, win), Hours: buckets, Days: []webBucket{}, Markers: []webMarker{},
		Jobs: append([]release.Job{}, jobs...), Totals: totals(&all, off, true), Change: change}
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
		mark := marker(releases, m.Event, m.Target, m.Detail)
		mark.At = m.At
		out.Markers = append(out.Markers, mark)
	}
	writeJSON(w, http.StatusOK, out)
}

// webChange is how much more or less a machine did than in the period before,
// as a fraction of that. Nil where it did nothing before.
type webChange struct {
	Working *float64 `json:"working,omitempty"`
	GPU     *float64 `json:"gpu,omitempty"`
}

// changeOf compares the last whole hours of h, as many as are in long, with
// as many before. It returns nil if h was not in the fleet for all of them,
// or sent nothing of their first day.
func (s *Server) changeOf(ctx context.Context, h *store.Host, long time.Duration, now time.Time) (*webChange, error) {
	to := now.Truncate(time.Hour)
	mid := to.Add(-long)
	from := mid.Add(-long)
	if h.CreatedAt.After(from) || h.State != store.StateActive {
		return nil, nil //nolint:nilnil // there is none
	}
	// Without a report in the first day of the period before, that period
	// is not known in full.
	first, err := s.store.Intervals(ctx, h.ID, from, from.Add(min(long, 24*time.Hour)))
	if err != nil || len(first) == 0 {
		return nil, err
	}
	get := func(from, to time.Time) (*store.ActivityTotals, error) {
		sums, err := s.store.HostSums(ctx, []string{h.ID}, from, to)
		return cmp.Or(sums[h.ID], &store.ActivityTotals{}), err
	}
	before, err := get(from, mid)
	if err != nil {
		return nil, err
	}
	after, err := get(mid, to)
	if err != nil {
		return nil, err
	}
	fraction := func(a, b float64) *float64 {
		if a <= 0 {
			return nil
		}
		f := b/a - 1
		return &f
	}
	return &webChange{Working: fraction(float64(before.States[api.ActivityWorking]), float64(after.States[api.ActivityWorking])),
		GPU: fraction(float64(before.GPUSeconds), float64(after.GPUSeconds))}, nil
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
	// Days are there if the request asks for them.
	Days []webBucket `json:"days,omitempty"`
}

// inPeriod returns the hosts that were in the fleet at some time from from
// on, and when each was.
func inPeriod(hosts []*store.Host, from, to time.Time) ([]string, map[string]window) {
	ids := make([]string, 0, len(hosts))
	windows := map[string]window{}
	for _, h := range hosts {
		if h.State == store.StateActive || h.State == store.StateRevoked && h.RevokedAt.After(from) {
			ids = append(ids, h.ID)
			windows[h.ID] = hostWindow(h, from, to)
		}
	}
	return ids, windows
}

// bucketsOf sums what hosts did in each hour of the period.
func (s *Server) bucketsOf(ctx context.Context, q *request, hosts []*store.Host, from, to time.Time) ([]webBucket, error) {
	ids, windows := inPeriod(hosts, from, to)
	var hours []store.ActivityHour
	if len(ids) > 0 {
		var err error
		if hours, err = s.store.ActivitySums(ctx, ids, from.Truncate(time.Hour), to, false); err != nil {
			return nil, err
		}
	}
	buckets, _, _ := hourly(hours, windows, from, to, q.staff)
	return buckets, nil
}

// daysOf is what each of hosts did on each day of the period, where clocks
// are east ahead of UTC. It has no bytes.
func (s *Server) daysOf(ctx context.Context, hosts []*store.Host, from, to time.Time, east time.Duration) (map[string][]webBucket, error) {
	ids, windows := inPeriod(hosts, from, to)
	got, err := s.store.HostDays(ctx, ids, from.Truncate(time.Hour), to, east)
	if err != nil {
		return nil, err
	}
	first := from.Add(east).Truncate(24 * time.Hour).Add(-east)
	out := map[string][]webBucket{}
	for _, id := range ids {
		did := map[int64]*store.ActivityTotals{}
		for i := range got[id] {
			did[got[id][i].Start.UnixMilli()] = &got[id][i].ActivityTotals
		}
		days := []webBucket{}
		for at := first; at.Before(to); at = at.Add(24 * time.Hour) {
			t := cmp.Or(did[at.UnixMilli()], &store.ActivityTotals{})
			days = append(days, webBucket{Start: at, webTotals: totals(t, windows[id].overlap(at, at.Add(24*time.Hour)), false)})
		}
		out[id] = days
	}
	return out, nil
}

// clockOffset reads how far ahead of UTC a page's clock is, in minutes, or
// answers the request and returns false.
func clockOffset(w http.ResponseWriter, minutes int) (time.Duration, bool) {
	if minutes < -15*60 || minutes > 15*60 {
		webError(w, http.StatusBadRequest, "bad_offset", "The offset is a number of minutes ahead of UTC.")
		return 0, false
	}
	return time.Duration(minutes) * time.Minute, true
}

// activityOf sums what each of hosts did in the period. Staff read all bytes;
// others, those of whole days.
func (s *Server) activityOf(ctx context.Context, q *request, hosts []*store.Host, from, to time.Time) ([]webActivityMachine, error) {
	ids, windows := inPeriod(hosts, from, to)
	var did, didByDay map[string]*store.ActivityTotals
	var last map[string]store.ActivityInterval
	var who people
	var err error
	dayFrom, today := byDays(from, to)
	if len(ids) > 0 {
		did, err = s.store.HostSums(ctx, ids, from.Truncate(time.Hour), to)
		if err == nil && !q.staff {
			didByDay, err = s.store.HostSums(ctx, ids, dayFrom, today)
		}
	}
	if err == nil {
		last, err = s.store.ActivityNow(ctx, to.Add(-nowWithin))
	}
	if err == nil {
		who, err = s.people(ctx, owners(hosts)...)
	}
	if err != nil {
		return nil, err
	}
	machines := []webActivityMachine{}
	none := &store.ActivityTotals{}
	for _, h := range hosts {
		win, ok := windows[h.ID]
		if !ok {
			continue
		}
		m := webActivityMachine{ID: h.ID, Label: h.Label, Owner: display(h.OwnerName, h.Owner),
			OwnerWho: who.show(q, h.Owner, h.OwnerName), Product: h.Machine.Product, GPUs: h.Machine.GPU != "", Now: nowOf(last, h),
			Totals: totals(cmp.Or(did[h.ID], none), win.overlap(win.from, win.to), true)}
		if !q.staff {
			m.Totals.wholeDays(cmp.Or(didByDay[h.ID], none), dayFrom, today)
		}
		machines = append(machines, m)
	}
	return machines, nil
}

// webMyActivity is what the person's machines did in the last 7 days, or 24
// hours: on each day, and summed by the hour, with what their trails say.
func (s *Server) webMyActivity(w http.ResponseWriter, r *http.Request, q *request) {
	to := time.Now()
	from, ok := period(w, r.URL.Query().Get("period"), to)
	if !ok {
		return
	}
	minutes, err := strconv.Atoi(cmp.Or(r.URL.Query().Get("offset"), "0"))
	if err != nil {
		minutes = -1 << 20 // refused below
	}
	east, ok := clockOffset(w, minutes)
	if !ok {
		return
	}
	ctx := r.Context()
	hosts, err := s.store.HostsOwnedBy(ctx, q.session.Principal)
	var machines []webActivityMachine
	var days map[string][]webBucket
	var buckets []webBucket
	markers := []webMarker{}
	if err == nil {
		machines, err = s.activityOf(ctx, q, hosts, from, to)
	}
	if err == nil {
		days, err = s.daysOf(ctx, hosts, from, to, east)
	}
	if err == nil {
		buckets, err = s.bucketsOf(ctx, q, hosts, from, to)
	}
	// Marks of no machines named are those of all.
	if ids, _ := inPeriod(hosts, from, to); err == nil && len(ids) > 0 {
		markers, err = s.marksOf(ctx, ids, from, to)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	for i := range machines {
		machines[i].Days = days[machines[i].ID]
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": from, "to": to, "machines": machines, "buckets": buckets, "markers": markers})
}

// webFleetActivity is what machines did, summed by the hour, with what their
// trails say, and each machine's totals: of the machines named, or of all.
func (s *Server) webFleetActivity(w http.ResponseWriter, r *http.Request, q *request) {
	var ask struct {
		Period string   `json:"period"`
		Hosts  []string `json:"hosts"`
		// Summed leaves out each machine's totals.
		Summed bool `json:"summed"`
	}
	if r.Method == http.MethodPost {
		if !readJSON(w, r, 1<<20, &ask) {
			return
		}
	} else {
		ask.Period, ask.Hosts = r.URL.Query().Get("period"), r.URL.Query()["host"]
	}
	to := time.Now()
	from, ok := period(w, ask.Period, to)
	if !ok {
		return
	}
	hosts, ok := s.hostsNamed(w, r, ask.Hosts, maxFleetHosts)
	if !ok {
		return
	}
	ctx := r.Context()
	markers := []webMarker{}
	machines := []webActivityMachine{}
	buckets, err := s.bucketsOf(ctx, q, hosts, from, to)
	if err == nil {
		markers, err = s.marksOf(ctx, ask.Hosts, from, to)
	}
	if err == nil && !ask.Summed {
		machines, err = s.activityOf(ctx, q, hosts, from, to)
	}
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"from": from, "to": to, "buckets": buckets, "markers": markers, "machines": machines})
}

// marksOf counts the machines with each event in every markEvery.
func (s *Server) marksOf(ctx context.Context, hosts []string, from, to time.Time) ([]webMarker, error) {
	got, err := s.store.FleetMarkers(ctx, hosts, fleetMarkers, from, to, markEvery)
	var releases map[string]store.ReleaseName
	if err == nil && len(got) > 0 {
		releases, err = s.store.ReleaseNames(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := []webMarker{}
	drains := map[time.Time]int{} // the mark of each stretch, in out
	for _, g := range got {
		m := marker(releases, g.Event, g.Target, g.Detail)
		// The reason and the component are those of one machine.
		m.At, m.Hosts, m.Reason = g.At, g.Hosts, ""
		if m.Kind == "drain" {
			m.Name = ""
			if i, ok := drains[g.At.Truncate(markEvery)]; ok {
				out[i].Hosts = max(out[i].Hosts, g.Hosts)
				continue
			}
			drains[g.At.Truncate(markEvery)] = len(out)
		}
		out = append(out, m)
	}
	return out, nil
}

// hostsNamed returns the hosts with ids, or all of them for none. It answers
// the request and returns false if there are more than limit.
func (s *Server) hostsNamed(w http.ResponseWriter, r *http.Request, ids []string, limit int) ([]*store.Host, bool) {
	if len(ids) > limit {
		webError(w, http.StatusBadRequest, "too_many", "Ask for at most "+strconv.Itoa(limit)+" machines.")
		return nil, false
	}
	hosts, err := s.store.Hosts(r.Context())
	if err != nil {
		s.webFail(w, r, err)
		return nil, false
	}
	if len(ids) > 0 {
		want := map[string]bool{}
		for _, id := range ids {
			want[id] = true
		}
		hosts = slices.DeleteFunc(hosts, func(h *store.Host) bool { return !want[h.ID] })
	}
	return hosts, true
}

// webFleetDays is what each of some machines did on each of the last 7 days.
func (s *Server) webFleetDays(w http.ResponseWriter, r *http.Request, _ *request) {
	var ask struct {
		Hosts  []string `json:"hosts"`
		Offset int      `json:"offset"`
	}
	if !readJSON(w, r, 1<<20, &ask) {
		return
	}
	east, ok := clockOffset(w, ask.Offset)
	if !ok {
		return
	}
	if len(ask.Hosts) == 0 {
		webError(w, http.StatusBadRequest, "no_machines", "Name the machines.")
		return
	}
	hosts, ok := s.hostsNamed(w, r, ask.Hosts, maxDayHosts)
	if !ok {
		return
	}
	to := time.Now()
	days, err := s.daysOf(r.Context(), hosts, to.Add(-periods["7d"]), to, east)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"days": days})
}
