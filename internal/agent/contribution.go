package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/panics"
	"github.com/bbockelm/htc-fleet/release"
)

const (
	// sampleGap is the longest time between two samples in which the machine
	// is taken to have done what it did at the first. Of a longer one nothing
	// is known.
	sampleGap = 3 * reportEvery
	// clockSlack is how far the clock may move between two samples without
	// having been set. Clocks that are adjusted slowly run a little fast or
	// slow.
	clockSlack = 5 * time.Second
	// progressEvery is how often the time in a state that goes on is sent.
	// The service takes a machine that is silent for five minutes as off.
	progressEvery = 3 * time.Minute
	// activityRoom is how many bytes wait on disk for the service at most:
	// about two weeks of a machine whose state changes often.
	activityRoom = 8 << 20
	// activitySource is the name of the one source in the spool.
	activitySource = "records"
	// maxReady is how many records wait in memory while the disk takes none.
	maxReady = 1000
	// maxKnown is how many containers' counters are remembered.
	maxKnown = 64
	// maxSeen is how many jobs are remembered as sent: many more than the
	// reports of a few containers list.
	maxSeen = 512
	// maxWaitingJobs is how many jobs wait for the record of an hour at
	// most, and recordJobBytes about how many bytes of them one record
	// holds: the spool cuts longer lines.
	maxWaitingJobs = 100
	recordJobBytes = maxLogText / 2

	// The most that the service takes of one machine for an hour.
	mostCores       = 512
	mostGPUs        = 64
	mostJobsPerHour = 100_000
	mostBytes       = 45_000_000_000_000
)

// sampler measures what the machine does, and puts it into a spool for the
// service: the times in each state, by the hour what jobs used and how many
// ended, and the jobs that ended. It names jobs as the reports do, and
// nobody.
//
// What it has measured is on disk after each sample, and so is what it has
// counted of each container, so that a crash loses no more than the time since
// the last sample. Crashing between the spool and that file sends something
// twice, which changes nothing: the service takes no time twice, and an hour's
// record holds the totals so far.
type sampler struct {
	path  string
	spool *spool
	trail *trail
	log   *slog.Logger // is not sent
	// now says what the machine does, if that is known.
	now func() (doing, bool)
	// clock is the time of day, and one that nobody sets and that stands still
	// while the machine is suspended.
	clock  func() (time.Time, time.Duration)
	wake   func() // there is something to send
	awake  chan struct{}
	losses tally

	heardMu sync.Mutex
	heard   map[string]heard         // reports since the last sample, by container
	jobs    map[string][]release.Job // the jobs that they list

	mu       sync.Mutex // held by a sample
	finished bool
	kept     measured
	last     *moment       // of the last sample, if what the machine did is known
	progress time.Duration // when the last of a state that goes on was spooled
	trouble  string        // why the disk does not take it
}

// doing is what the machine does at a moment. Why is one of a few fixed texts:
// it goes to the service, and names no job and nobody.
type doing struct {
	state, why string
	cpus, gpus int64
}

type moment struct {
	doing
	wall time.Time
	mono time.Duration
}

// heard is a report of a container's counters.
type heard struct {
	started time.Time // the container; zero if not known
	counters
}

// counters are what a report counts, or what they grew by.
type counters struct {
	Done int64 `json:"done,omitempty"`
	Cut  int64 `json:"cut,omitempty"`
	In   int64 `json:"in,omitempty"`
	Out  int64 `json:"out,omitempty"`
}

// since returns what the counters grew by from before. One that is lower
// began again at zero.
func (c counters) since(before counters) counters {
	grew := func(now, before int64) int64 {
		if now < before {
			return now
		}
		return now - before
	}
	return counters{grew(c.Done, before.Done), grew(c.Cut, before.Cut), grew(c.In, before.In), grew(c.Out, before.Out)}
}

// measured is what the sampler keeps on disk. An older version may read it
// after an update was taken back, so fields are only ever added.
type measured struct {
	// Since is when the file was begun. A container from before it may have
	// been counted already.
	Since time.Time `json:"since"`
	// Source names this count to the service. A count that has lost its
	// totals, or that begins an hour again, takes another name.
	Source string `json:"source"`
	Open   *span  `json:"open,omitempty"` // the state that goes on
	Hour   *hour  `json:"hour,omitempty"` // the hour that goes on
	// Known are the counters of containers as last counted.
	Known map[string]known `json:"known,omitempty"`
	// Ready are records that the spool has yet to take.
	Ready []api.ActivityRecord `json:"ready,omitempty"`
	// Seen are the keys of the last maxSeen jobs taken from reports, the
	// newest last.
	Seen []string `json:"seen,omitempty"`
}

// span is a time in one state. What came before Start is spooled already.
type span struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	State string    `json:"state"`
	Why   string    `json:"why,omitempty"`
	Sent  bool      `json:"sent,omitempty"` // some of it is spooled
}

// hour adds up what jobs did in the hour that begins at Start.
type hour struct {
	Start time.Time `json:"start"`
	CPUms int64     `json:"cpu_ms,omitempty"` // milliseconds of cores
	GPUms int64     `json:"gpu_ms,omitempty"`
	counters
	// Spooled is the last record of it, if there is one.
	Spooled *api.ActivityHour `json:"spooled,omitempty"`
	// Jobs ended and wait for its next record, at most maxWaitingJobs.
	Jobs []release.Job `json:"jobs,omitempty"`
}

type known struct {
	counters
	At time.Time `json:"at"`
}

func activityDir(cfg *Config) string { return filepath.Join(cfg.stateDir, "activity") }

func newSampler(cfg *Config, t *trail, log *slog.Logger, now func() (doing, bool), wake func()) (*sampler, error) {
	began := time.Now()
	s := &sampler{
		path: filepath.Join(activityDir(cfg), "measured"), trail: t, log: log, now: now, wake: wake,
		clock: func() (time.Time, time.Duration) {
			at := time.Now()
			return at, at.Sub(began)
		},
		awake: make(chan struct{}, 1), heard: map[string]heard{}, jobs: map[string][]release.Job{},
		losses: tally{list: map[string]*loss{}, event: auditActivityLost, unit: "Records"},
	}
	var err error
	s.spool, err = openSpoolIn(activityDir(cfg), activityRoom, func(_ string, n int64) { s.lost("no room was left to keep them", n) })
	if err != nil {
		return nil, err
	}
	if err := readJSON(s.path, &s.kept); err != nil || s.kept.Source == "" {
		if err != nil {
			log.Warn("measuring what the machine does anew", "error", err)
		}
		s.kept = measured{Since: time.Now().UTC(), Source: randomID()}
	}
	// What it does since is not known.
	s.kept.close()
	return s, nil
}

func (s *sampler) lost(why string, n int64) { s.losses.add("activity", why, n) }

// run takes a sample every reportEvery, and whenever the machine begins to do
// something else. One that fails, even with a panic, leaves everything as the
// last one did, and the next covers its time too.
func (s *sampler) run(ctx context.Context) {
	if s == nil {
		return
	}
	var limit panics.Limiter
	tick := time.NewTicker(reportEvery)
	defer tick.Stop()
	for {
		limit.Log(s.log, panics.Catch("measuring what the machine does", func() error {
			s.sample(false)
			return nil
		}))
		select {
		case <-tick.C:
		case <-s.awake:
		case <-ctx.Done():
			return
		}
	}
}

// finish takes the last sample, and puts all of it into the spool.
func (s *sampler) finish() {
	if s == nil {
		return
	}
	err := panics.Catch("measuring what the machine does", func() error {
		s.sample(true)
		s.losses.tell(s.trail, true)
		return s.spool.close()
	})
	if err != nil {
		s.log.Error("could not finish measuring what the machine does", "error", err)
	}
}

// listen takes the report of a container. It does not wait for the disk.
func (s *sampler) listen(b *box, r *release.Report) {
	s.heardMu.Lock()
	defer s.heardMu.Unlock()
	s.heard[b.ID] = heard{b.StartedAt, counters{r.JobsDone, r.JobsCut, r.BytesIn, r.BytesOut}}
	if len(r.Jobs) > 0 {
		s.jobs[b.ID] = r.Jobs
	}
}

// sample adds what the machine did since the last one. With end, nothing is
// left for later.
func (s *sampler) sample(end bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return
	}
	s.finished = end
	wall, mono := s.clock()
	wall = wall.UTC().Truncate(time.Millisecond) // and without Go's own clock
	now, ok := s.now()
	s.heardMu.Lock()
	reports, jobs := maps.Clone(s.heard), maps.Clone(s.jobs)
	s.heardMu.Unlock()

	k := s.kept.copy()
	if s.last != nil {
		k.pass(s.last, wall, mono-s.last.mono)
	}
	for _, id := range slices.Sorted(maps.Keys(reports)) {
		k.count(id, reports[id], wall)
	}
	for _, id := range slices.Sorted(maps.Keys(jobs)) {
		k.ended(jobs[id], wall)
	}
	k.hourAt(wall.Truncate(time.Hour))
	if k.Open != nil && (!ok || k.Open.State != now.state || k.Open.Why != now.why) {
		k.close()
	}
	// While records wait, as when the service cannot be reached, a state that
	// goes on is not cut into more of them.
	_, waiting := s.spool.waiting()
	due := mono-s.progress >= progressEvery || k.Open != nil && !k.Open.Sent && k.Open.End.Sub(k.Open.Start) >= reportEvery
	if end || waiting == 0 && len(k.Ready) == 0 && due {
		k.soFar()
		s.progress = mono
	}
	s.store(&k)
	s.losses.tell(s.trail, false)

	s.kept, s.last = k, nil
	if ok {
		s.last = &moment{doing: now, wall: wall, mono: mono}
	}
	s.heardMu.Lock()
	for id, h := range reports {
		if s.heard[id] == h {
			delete(s.heard, id)
		}
	}
	for id, list := range jobs {
		if slices.Equal(s.jobs[id], list) {
			delete(s.jobs, id)
		}
	}
	s.heardMu.Unlock()
}

// store puts what is ready into the spool, and then k on disk. What k says is
// spooled is on disk for sure before k is.
func (s *sampler) store(k *measured) {
	n := 0
	var err error
	for _, r := range k.Ready {
		var text []byte
		if text, err = json.Marshal(r); err == nil {
			err = s.spool.add(activitySource, storedLine{Time: time.Now(), Text: string(text)})
		}
		if err != nil {
			break
		}
		n++
	}
	if err == nil && n > 0 {
		err = s.spool.flush(activitySource)
	}
	if n > 0 {
		s.wake()
	}
	k.Ready = slices.Clone(k.Ready[n:])
	if over := len(k.Ready) - maxReady; over > 0 {
		k.Ready = k.Ready[over:]
		s.lost("they could not be saved", int64(over))
	}
	if err == nil && !reflect.DeepEqual(k, &s.kept) {
		err = writeJSON(s.path, k)
	}
	problem := ""
	if err != nil {
		problem = err.Error()
	}
	if problem != "" && problem != s.trouble {
		s.log.Error("what the machine does cannot be saved", "error", problem)
	}
	s.trouble = problem
}

func (m *measured) copy() measured {
	k := *m
	if m.Open != nil {
		k.Open = new(*m.Open)
	}
	if m.Hour != nil {
		k.Hour = new(*m.Hour)
		k.Hour.Jobs = slices.Clone(m.Hour.Jobs)
	}
	k.Known, k.Ready, k.Seen = maps.Clone(m.Known), slices.Clone(m.Ready), slices.Clone(m.Seen)
	return k
}

// pass adds the time from the last sample to one at wall, took later by the
// clock that nobody sets.
func (m *measured) pass(last *moment, wall time.Time, took time.Duration) {
	if took > sampleGap {
		m.close()
		return
	}
	until, steady := wall, (wall.Sub(last.wall)-took).Abs() <= clockSlack
	if !steady {
		// The clock was set, or the machine was suspended.
		until = last.wall.Add(took).Truncate(time.Millisecond)
	}
	if until.After(last.wall) {
		m.extend(&last.doing, last.wall, until)
	}
	if !steady {
		m.close()
	}
}

// extend adds a time in which the machine did one thing.
func (m *measured) extend(d *doing, from, until time.Time) {
	if o := m.Open; o != nil && (o.State != d.state || o.Why != d.why || !o.End.Equal(from) || until.Sub(o.Start) > api.MaxActivityInterval) {
		m.close()
	}
	if m.Open == nil {
		m.Open = &span{Start: from, State: d.state, Why: d.why}
	}
	m.Open.End = until
	for from.Before(until) {
		start := from.Truncate(time.Hour)
		end := start.Add(time.Hour)
		if end.After(until) {
			end = until
		}
		h, ms := m.hourAt(start), end.Sub(from).Milliseconds()
		h.CPUms += min(d.cpus, mostCores) * ms
		h.GPUms += min(d.gpus, mostGPUs) * ms
		from = end
	}
}

// close ends the state that goes on.
func (m *measured) close() {
	m.spoolOpen()
	m.Open = nil
}

func (m *measured) spoolOpen() {
	if o := m.Open; o != nil && o.Start.Before(o.End) {
		m.Ready = append(m.Ready, api.ActivityRecord{Interval: &api.ActivityInterval{Start: o.Start, End: o.End, State: o.State, Why: o.Why}})
		o.Start, o.Sent = o.End, true
	}
}

// soFar makes records of what goes on.
func (m *measured) soFar() {
	m.spoolOpen()
	m.spoolHour()
}

func (m *measured) spoolHour() {
	h := m.Hour
	if h == nil {
		return
	}
	r := api.ActivityHour{
		Start: h.Start, Source: m.Source,
		CPUCoreSeconds: min(h.CPUms/1000, 3600*mostCores), GPUSeconds: min(h.GPUms/1000, 3600*mostGPUs),
		JobsDone: min(h.Done, mostJobsPerHour), JobsCut: min(h.Cut, mostJobsPerHour),
		BytesIn: min(h.In, mostBytes), BytesOut: min(h.Out, mostBytes),
	}
	if len(h.Jobs) == 0 && (r == (api.ActivityHour{Start: h.Start, Source: m.Source}) || h.Spooled != nil && r == *h.Spooled) {
		return
	}
	// More jobs than a record holds go in more records of the hour.
	jobs := h.Jobs
	for first := true; first || len(jobs) > 0; first = false {
		n := fitJobs(jobs)
		rec := r
		m.Ready = append(m.Ready, api.ActivityRecord{Hour: &rec, Jobs: jobs[:n:n]})
		jobs = jobs[n:]
	}
	h.Spooled, h.Jobs = &r, nil
}

// fitJobs returns how many of the first jobs go in one record: at least one,
// if there is one.
func fitJobs(jobs []release.Job) int {
	size := 0
	for i := range jobs {
		text, _ := json.Marshal(&jobs[i])
		if size += len(text) + 1; i > 0 && (size > recordJobBytes || i == api.MaxActivityJobs) {
			return i
		}
	}
	return len(jobs)
}

// hourAt returns the totals of the hour that begins at start. If that is
// another than before, the one before is done.
func (m *measured) hourAt(start time.Time) *hour {
	if m.Hour != nil && m.Hour.Start.Equal(start) {
		return m.Hour
	}
	m.spoolHour()
	if m.Hour != nil && start.Before(m.Hour.Start) {
		m.Source = randomID() // this one's totals may have gone already
	}
	m.Hour = &hour{Start: start}
	return m.Hour
}

// count adds what a container's counters grew by since they were last counted.
func (m *measured) count(id string, r heard, wall time.Time) {
	before, ok := m.Known[id]
	if !ok && (r.started.IsZero() || r.started.Before(m.Since)) {
		before.counters = r.counters // who knows what was counted of it
	}
	grew := r.since(before.counters)
	if grew != (counters{}) {
		h := m.hourAt(wall.Truncate(time.Hour))
		h.Done, h.Cut = addUpTo(h.Done, grew.Done), addUpTo(h.Cut, grew.Cut)
		h.In, h.Out = addUpTo(h.In, grew.In), addUpTo(h.Out, grew.Out)
	}
	if ok && grew == (counters{}) && wall.Sub(before.At) < time.Hour {
		return
	}
	if m.Known == nil {
		m.Known = map[string]known{}
	}
	m.Known[id] = known{r.counters, wall}
	if len(m.Known) > maxKnown {
		ids := slices.Collect(maps.Keys(m.Known))
		delete(m.Known, slices.MinFunc(ids, func(a, b string) int {
			return cmp.Or(m.Known[a].At.Compare(m.Known[b].At), cmp.Compare(a, b))
		}))
	}
}

// ended takes the jobs that a report lists, newest first, and keeps those
// not taken before for the record of the hour.
func (m *measured) ended(list []release.Job, wall time.Time) {
	for i := range slices.Backward(list) {
		j := &list[i]
		key := j.Key()
		if slices.Contains(m.Seen, key) {
			continue
		}
		m.Seen = append(m.Seen, key)
		if over := len(m.Seen) - maxSeen; over > 0 {
			m.Seen = slices.Delete(m.Seen, 0, over)
		}
		h := m.hourAt(wall.Truncate(time.Hour))
		h.Jobs = append(h.Jobs, *j)
		if over := len(h.Jobs) - maxWaitingJobs; over > 0 {
			h.Jobs = slices.Delete(h.Jobs, 0, over)
		}
	}
}

// measure sets up the sampler. Without one, everything else goes on.
func (a *Agent) measure(log *slog.Logger) {
	err := panics.Catch("setting up the measuring of what the machine does", func() (err error) {
		s, err := newSampler(a.cfg, a.trail, log, a.doing, a.sender.wake)
		if err == nil {
			a.sampler, a.engine.heard = s, s.listen
			a.sender.activity, a.sender.activityLost = s.spool, s.lost
		}
		return err
	})
	if err != nil {
		a.panics.Log(log, err)
		log.Error("what the machine does is not measured", "error", err)
	}
}

// doing is what the machine does, as far as the engine said so lately. Before
// the machine is enrolled, and once the service has removed it, that is
// nobody's business.
func (a *Agent) doing() (doing, bool) {
	a.mu.Lock()
	act := a.last.activity
	a.mu.Unlock()
	return act.doing, act.doing.state != "" && time.Since(act.at) < sampleGap && a.sender.admitted()
}

// doing is what the service is told of a machine, from what is known of it.
func (f facts) doing(reports []release.Report) (d doing) {
	plain := slices.Clone(reports)
	for i := range plain {
		// A reason is whatever a release makes of it, and may differ each time.
		plain[i].JobsReason = ""
		d.cpus, d.gpus = addUpTo(d.cpus, plain[i].CpusBusy), addUpTo(d.gpus, plain[i].GpusBusy)
	}
	f.problem = f.plain
	d.state, d.why = classify(f, plain)
	return d
}
