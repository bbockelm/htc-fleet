package agent

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/docker"
	fleetstore "github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/internal/fleettest"
	"github.com/htcondor/htc-fleet/release"
)

var activityLimits = fleetstore.ActivityLimits{Keep: 90 * 24 * time.Hour, PerHost: 10 << 20, Late: 48 * time.Hour}

// keeper is the service's own store, with one machine that joined when the
// keeper was made.
type keeper struct {
	*fleetstore.Store
	t      *testing.T
	id     string
	joined time.Time
}

func newKeeper(t *testing.T, joined time.Time) *keeper {
	t.Helper()
	now := func() time.Time { return joined }
	db, err := fleetstore.Open(filepath.Join(t.TempDir(), fleetstore.FileName), func() time.Time { return now() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	h, err := db.Register(t.Context(), fleetstore.Actor{Principal: "olive", Name: "Olive"}, key.PublicKey(), "one", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveStatus(t.Context(), h.ID, &api.Status{Machine: api.Machine{CPUs: 64, GPU: "a GPU", GPUs: 2}},
		func(*api.Status) []string { return nil }); err != nil {
		t.Fatal(err)
	}
	now = time.Now
	return &keeper{Store: db, t: t, id: h.ID, joined: joined}
}

// take has the service take records, and returns what it wants next.
func (k *keeper) take(stream string, first int64, records []api.ActivityRecord) int64 {
	k.t.Helper()
	next, err := k.TakeActivity(k.t.Context(), k.id, stream, first, records, activityLimits, func(s string, _ int) string { return s })
	if err != nil {
		k.t.Fatal(err)
	}
	return next
}

func (k *keeper) takeAll(records []api.ActivityRecord) {
	k.t.Helper()
	for first := int64(1); first <= int64(len(records)); {
		rest := records[first-1:]
		first = k.take("s", first, rest[:min(len(rest), api.MaxActivityRecords)])
	}
}

// sums are what the machine did in all.
func (k *keeper) sums() fleetstore.ActivityTotals {
	k.t.Helper()
	var all fleetstore.ActivityTotals
	for _, h := range k.hours() {
		all.Add(&h.ActivityTotals)
	}
	return all
}

func (k *keeper) hours() []fleetstore.ActivityHour {
	k.t.Helper()
	hours, err := k.ActivitySums(k.t.Context(), []string{k.id}, k.joined.Truncate(time.Hour), time.Now().Add(48*time.Hour), false)
	if err != nil {
		k.t.Fatal(err)
	}
	return hours
}

// show is the machine's intervals as text.
func (k *keeper) show() string {
	k.t.Helper()
	ivs, err := k.Intervals(k.t.Context(), k.id, k.joined.Add(-time.Hour), time.Now().Add(48*time.Hour))
	if err != nil {
		k.t.Fatal(err)
	}
	var out []string
	for _, iv := range ivs {
		out = append(out, fmt.Sprintf("%s %v-%v", iv.State, iv.Start.Sub(k.joined), iv.End.Sub(k.joined)))
	}
	return strings.Join(out, ", ")
}

// rig is a sampler without an agent, whose records go to the keeper.
type rig struct {
	*keeper
	cfg *Config
	s   *sampler
	// ahead is how far the machine's clock is, and asleep how long it was
	// suspended.
	ahead, asleep time.Duration
	zone          *time.Location
	does          doing
	began         time.Time
	// sent are the records that the keeper was sent.
	sent []api.ActivityRecord
}

func inRig(t *testing.T, f func(*testing.T, *rig)) {
	t.Helper()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(3 * time.Hour) // the first hours of a day
		r := &rig{keeper: newKeeper(t, time.Now()), cfg: &Config{stateDir: dir}, zone: time.UTC, began: time.Now()}
		r.open()
		f(t, r)
	})
}

// open starts the sampler, as after a restart.
func (r *rig) open() {
	r.t.Helper()
	s, err := newSampler(r.cfg, nil, slog.New(slog.NewTextHandler(r.t.Output(), nil)), func() (doing, bool) { return r.does, r.does.state != "" }, func() {})
	if err != nil {
		r.t.Fatal(err)
	}
	s.clock = func() (time.Time, time.Duration) {
		return time.Now().Add(r.ahead).In(r.zone), time.Since(r.began) - r.asleep
	}
	r.s = s
	r.s.sample(false)
}

// crash forgets what is in memory alone.
func (r *rig) crash() {
	_ = r.s.spool.close()
	r.open()
}

// do has the machine do something for some time.
func (r *rig) do(d doing, long time.Duration) {
	r.does = d
	r.s.sample(false)
	for long > 0 {
		nap := min(long, reportEvery)
		time.Sleep(nap)
		long -= nap
		r.s.sample(false)
	}
}

func (r *rig) says(id string, started time.Time, c counters) {
	r.s.listen(&box{Container: docker.Container{ID: id, StartedAt: started}},
		&release.Report{JobsDone: c.Done, JobsCut: c.Cut, BytesIn: c.In, BytesOut: c.Out})
}

// send sends what waits, and has it acknowledged unless the answer is lost.
func (r *rig) send(answered bool) {
	r.t.Helper()
	for {
		b, _, err := r.s.spool.batch(activitySource, maxBatch, &secrets{})
		if err != nil {
			r.t.Fatal(err)
		}
		if b == nil {
			return
		}
		records := decoded(r.t, b.Lines)
		r.sent = append(r.sent, records...)
		next := r.take(b.StreamID, b.First, records)
		if !answered {
			return
		}
		if _, err := r.s.spool.acknowledge(b, next); err != nil {
			r.t.Fatal(err)
		}
	}
}

func decoded(t *testing.T, lines []api.LogLine) []api.ActivityRecord {
	t.Helper()
	var out []api.ActivityRecord
	for _, l := range lines {
		var a api.ActivityRecord
		if err := json.Unmarshal([]byte(l.Text), &a); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

var (
	works = doing{state: StateWorking, why: "jobs have 4 cores and 1 GPU", cpus: 4, gpus: 1}
	rests = doing{state: StateReady, why: "jobs may start; none is running"}
	away  = doing{}
)

// Time is joined into intervals, and put into the hours and days it was in,
// by the clock of the world whatever the machine's time zone does.
func TestSampleHours(t *testing.T) {
	zone, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skip("no time zones here:", err)
	}
	inRig(t, func(t *testing.T, r *rig) {
		// To a day on which the clocks there go back, at 07:00 UTC.
		until := time.Date(2026, 11, 1, 5, 50, 0, 0, time.UTC)
		time.Sleep(time.Until(until))
		r.keeper, r.zone = newKeeper(t, until), zone
		r.do(works, 100*time.Minute)
		r.do(rests, 17*time.Hour)
		r.s.finish()
		r.send(true)
		if got, want := r.show(), "working 0s-1h40m0s, ready 1h40m0s-18h40m0s"; got != want {
			t.Errorf("got %s, want %s", got, want)
		}
		hours := r.hours()
		for i, want := range []int64{4 * 600, 4 * 3600, 4 * 1800, 0} {
			if h := hours[i]; h.CPUCoreSeconds != want || h.GPUSeconds != want/4 {
				t.Errorf("hour %v: %d core seconds, %d of GPUs; want %d", h.Start, h.CPUCoreSeconds, h.GPUSeconds, want)
			}
		}
		days, err := r.ActivitySums(t.Context(), []string{r.id}, until.Truncate(24*time.Hour), time.Now(), true)
		if err != nil || len(days) != 2 || days[0].CPUCoreSeconds != 4*6000 || days[0].States[StateWorking] != 100*time.Minute ||
			days[0].States[StateReady] != 16*time.Hour+30*time.Minute || days[1].States[StateReady] != 30*time.Minute {
			t.Errorf("days %+v, %v", days, err)
		}
	})
}

// A state that goes on is sent as it goes; while the service takes nothing, it
// is not cut up.
func TestSampleProgress(t *testing.T) {
	inRig(t, func(t *testing.T, r *rig) {
		for range 20 {
			r.do(works, time.Minute)
			r.send(true)
			ivs, err := r.Intervals(t.Context(), r.id, r.joined, time.Now())
			if err != nil || len(ivs) != 1 || time.Since(ivs[0].End) > progressEvery {
				t.Fatalf("after %v: %+v, %v", time.Since(r.joined), ivs, err)
			}
		}
		r.do(works, 3*24*time.Hour) // nobody takes it
		if _, n := r.s.spool.waiting(); n > 3*24+10 {
			t.Errorf("%d records for three days of one state", n)
		}
		r.do(rests, time.Minute)
		r.s.finish()
		r.send(true)
		long := 3*24*time.Hour + 20*time.Minute
		if got, want := r.show(), fmt.Sprintf("working 0s-%v, ready %v-%v", long, long, long+time.Minute); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	})
}

// Whatever the clock does, time is counted once, and only time that the
// machine ran.
func TestSampleClock(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*rig)
		want   string
		cores  time.Duration // of work, at four cores
	}{
		"set ahead": {func(r *rig) { r.ahead += 3 * time.Minute },
			"working 0s-10m0s, working 13m0s-23m0s", 20 * time.Minute},
		"set back": {func(r *rig) { r.ahead -= 5 * time.Minute },
			"working 0s-15m0s", 20 * time.Minute},
		"set back an hour": {func(r *rig) { r.ahead -= time.Hour; r.joined = r.joined.Add(-2 * time.Hour) },
			"working 1h10m0s-1h20m0s, working 2h0m0s-2h10m0s", 20 * time.Minute},
		"set back into the hour before": {func(r *rig) { r.do(rests, 55*time.Minute); r.ahead -= 40 * time.Minute },
			"working 0s-10m0s, ready 10m0s-1h5m0s", 20 * time.Minute},
		"a little off": {func(r *rig) { r.ahead += time.Second },
			"working 0s-20m1s", 20*time.Minute + time.Second},
		"suspended": {func(r *rig) { time.Sleep(5 * time.Hour); r.asleep += 5 * time.Hour },
			"working 0s-10m0s, working 5h10m0s-5h20m0s", 20 * time.Minute},
		"stopped": {func(*rig) { time.Sleep(time.Hour) },
			"working 0s-10m0s, working 1h10m0s-1h20m0s", 20 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			inRig(t, func(t *testing.T, r *rig) {
				if name == "set back an hour" {
					// The machine was there before.
					r.keeper = newKeeper(t, time.Now().Add(-2*time.Hour))
					r.joined = time.Now()
				}
				r.do(works, 10*time.Minute)
				c.change(r)
				r.do(works, 10*time.Minute)
				time.Sleep(10 * time.Minute) // for what is ahead
				r.s.finish()
				r.send(true)
				if got := r.show(); got != c.want {
					t.Errorf("got %s, want %s", got, c.want)
				}
				if got := r.sums(); got.CPUCoreSeconds != int64(4*c.cores/time.Second) {
					t.Errorf("%d core seconds, want %d", got.CPUCoreSeconds, int64(4*c.cores/time.Second))
				}
			})
		})
	}
}

// Counters are those of one container each, which may begin again, and are
// counted once also when the file of what was counted is gone.
func TestSampleCounters(t *testing.T) {
	inRig(t, func(t *testing.T, r *rig) {
		count := func(id string, started time.Time, c counters) {
			r.says(id, started, c)
			r.do(rests, reportEvery)
			r.says(id, started, c) // again
			r.do(rests, reportEvery)
		}
		check := func(what string, want counters) {
			t.Helper()
			r.send(true)
			r.do(rests, progressEvery)
			r.send(true)
			s := r.sums()
			if got := (counters{s.JobsDone, s.JobsCut, s.BytesIn, s.BytesOut}); got != want {
				t.Errorf("%s: %+v, want %+v", what, got, want)
			}
		}
		count("old", time.Now().Add(-5*time.Hour), counters{Done: 100, In: 100})
		check("from before", counters{})
		count("old", time.Now().Add(-5*time.Hour), counters{Done: 102, Cut: 1, In: 150})
		check("grew", counters{2, 1, 50, 0})
		a := time.Now()
		count("a", a, counters{3, 0, 10, 5})
		check("another container", counters{5, 1, 60, 5})
		r.crash()
		count("a", a, counters{4, 0, 11, 5})
		check("after a crash", counters{6, 1, 61, 5})
		count("a", a, counters{1, 0, 3, 0})
		check("began again", counters{7, 1, 64, 5})
		if err := os.Remove(r.s.path); err != nil {
			t.Fatal(err)
		}
		r.crash()
		count("a", a, counters{6, 0, 3, 0})
		check("without the file", counters{7, 1, 64, 5})
		count("a", a, counters{8, 0, 3, 0})
		check("and on", counters{9, 1, 64, 5})
		for i := range 2 * maxKnown {
			count(fmt.Sprint("b", i), time.Now(), counters{Done: 1})
		}
		check("many", counters{9 + 2*maxKnown, 1, 64, 5})
		if n := len(r.s.kept.Known); n > maxKnown {
			t.Errorf("%d containers are remembered", n)
		}
	})
}

// A crash at any point between measuring, the spool, the service and its
// answer counts nothing twice, and loses no more than the time since the last
// sample. What containers count is lost with neither.
func TestSampleCrashes(t *testing.T) {
	for seed := range uint64(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			inRig(t, func(t *testing.T, r *rig) {
				crashes(t, r, rand.New(rand.NewPCG(seed, 1))) //nolint:gosec // not a secret
			})
		})
	}
}

func crashes(t *testing.T, r *rig, random *rand.Rand) {
	t.Helper()
	files := func() map[string][]byte {
		out := map[string][]byte{}
		for _, name := range []string{"measured", activitySource + "/position"} {
			if data, err := os.ReadFile(filepath.Join(activityDir(r.cfg), name)); err == nil { //nolint:gosec // the test's own
				out[name] = data
			}
		}
		return out
	}
	back := func(was map[string][]byte, name string) {
		if data, ok := was[name]; ok {
			if err := os.WriteFile(filepath.Join(activityDir(r.cfg), name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	var worked, known, lost time.Duration
	var has, said counters
	box, boxes, started := "c0", 0, time.Now()
	for range 600 {
		d := []doing{works, works, rests, away}[random.IntN(4)]
		nap := time.Duration(1+random.IntN(int(reportEvery/time.Second))) * time.Second
		has.Done += random.Int64N(3)
		has.In += random.Int64N(1000)
		before := files()
		r.does = d
		r.s.sample(false) // what it does changes now
		time.Sleep(nap)
		if d != away {
			known += nap
		}
		if d == works {
			worked += nap
		}
		r.says(box, started, has)
		switch random.IntN(12) {
		case 0: // before it measures
			_ = r.s.spool.close()
			r.open()
			lost += nap
		case 1: // after the spool has it, before it has noted that
			r.s.sample(false)
			back(before, "measured")
			r.crash()
			lost += nap
		case 2: // after the service has it, before its answer
			r.s.sample(false)
			r.send(false)
			r.crash()
		case 3: // after its answer, before that is noted
			r.s.sample(false)
			r.send(true)
			back(before, activitySource+"/position")
			r.crash()
		case 4, 5, 6:
			r.s.sample(false)
			r.send(true)
		case 7: // another container
			r.s.sample(false)
			said = counters{said.Done + has.Done, 0, said.In + has.In, 0}
			boxes++
			box, has, started = fmt.Sprint("c", boxes), counters{}, time.Now()
		default:
			r.s.sample(false)
		}
	}
	r.says(box, started, has)
	r.s.finish()
	r.send(true)
	got := r.sums()
	if want := said.Done + has.Done; got.JobsDone != want || got.BytesIn != said.In+has.In {
		t.Errorf("%d jobs and %d bytes, want %d and %d", got.JobsDone, got.BytesIn, want, said.In+has.In)
	}
	cores := time.Duration(got.CPUCoreSeconds) * time.Second / 4
	if cores > worked || cores < worked-lost-time.Minute {
		t.Errorf("%v of work, want %v less up to %v", cores, worked, lost)
	}
	// The service leaves out times of less than 10 seconds by themselves.
	var all time.Duration
	for _, d := range got.States {
		all += d
	}
	if all > known || all < known*9/10-lost {
		t.Errorf("%v known, want %v less up to %v", all, known, lost)
	}
}

// What is counted never goes past what the service takes for an hour.
func TestSampleMost(t *testing.T) {
	inRig(t, func(t *testing.T, r *rig) {
		r.says("a", time.Now(), counters{1 << 50, 1 << 50, 1 << 50, 1 << 50})
		r.do(doing{state: StateWorking, cpus: 1 << 20, gpus: 1 << 20}, 2*time.Hour)
		r.s.finish()
		b, _, err := r.s.spool.batch(activitySource, maxBatch, &secrets{})
		if err != nil {
			t.Fatal(err)
		}
		records := decoded(t, b.Lines)
		if err := fleetstore.CheckActivity(records, time.Now()); err != nil {
			t.Error(err)
		}
		r.send(true)
		if got := r.sums(); got.CPUCoreSeconds != 2*3600*64 || got.GPUSeconds != 2*3600*2 {
			t.Errorf("%+v", got)
		}
	})
}

// When the spool is full, the oldest go, and that is counted.
func TestSampleFull(t *testing.T) {
	inRig(t, func(t *testing.T, r *rig) {
		r.s.spool.limit, r.s.spool.segment = 64<<10, 2<<10
		var err error
		if r.s.trail, err = openTrail(r.cfg, &secrets{}, slog.Default()); err != nil {
			t.Fatal(err)
		}
		defer r.s.trail.close()
		for range 2000 {
			r.do(works, 20*time.Second)
			r.do(rests, 20*time.Second)
		}
		if size := (&world{t: t}).size(activityDir(r.cfg)); size > 80<<10 {
			t.Errorf("%d bytes wait", size)
		}
		_, waiting := r.s.spool.waiting()
		lost := r.s.losses.list["activity"+"no room was left to keep them"]
		if lost == nil || lost.told.IsZero() || waiting == 0 || waiting > 1000 {
			t.Errorf("lost %+v, %d waiting", lost, waiting)
		}
	})
}

// What a disk does not take waits in memory until it does.
func TestSampleWithoutADisk(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write anywhere")
	}
	inRig(t, func(t *testing.T, r *rig) {
		r.do(works, 10*time.Minute)
		r.s.spool.segment = 1 // each record needs a new file
		dirs := []string{activityDir(r.cfg), filepath.Join(activityDir(r.cfg), activitySource)}
		for _, dir := range dirs {
			if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // nobody may write
				t.Fatal(err)
			}
		}
		r.do(rests, 20*time.Minute)
		r.do(works, 10*time.Minute)
		if r.s.trouble == "" || len(r.s.kept.Ready) == 0 {
			t.Errorf("trouble %q, %d in memory", r.s.trouble, len(r.s.kept.Ready))
		}
		for _, dir := range dirs {
			if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // as it was
				t.Fatal(err)
			}
		}
		r.do(rests, 10*time.Minute)
		r.s.finish()
		r.send(true)
		if got, want := r.show(), "working 0s-10m0s, ready 10m0s-30m0s, working 30m0s-40m0s, ready 40m0s-50m0s"; got != want || r.s.trouble != "" {
			t.Errorf("got %s, want %s; trouble %q", got, want, r.s.trouble)
		}
		if got := r.sums().CPUCoreSeconds; got != 4*20*60 {
			t.Errorf("%d core seconds", got)
		}
	})
}

// A panic while it measures fails that sample only.
func TestSamplePanics(t *testing.T) {
	inRig(t, func(t *testing.T, r *rig) {
		r.does = works
		now, n := r.s.now, 0
		r.s.now = func() (doing, bool) {
			if n++; n%3 == 0 {
				panic("it does not know")
			}
			return now()
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.s.run(t.Context())
		}()
		time.Sleep(30*time.Minute + time.Second)
		synctest.Wait()
		r.s.mu.Lock()
		r.s.now = now
		r.s.mu.Unlock()
		r.s.finish()
		r.send(true)
		if got, want := r.show(), "working 0s-30m1s"; got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	})
}

// activity is what the service has of the world's machine.
func (w *world) activityKept(joined time.Time) *keeper {
	w.t.Helper()
	k := newKeeper(w.t, joined)
	k.takeAll(w.fleet.Received().Activity)
	return k
}

func (w *world) reportOut(text string) {
	w.docker.mu.Lock()
	defer w.docker.mu.Unlock()
	w.docker.reportOut = text
}

// What an agent measures comes to the service, through restarts and time
// without the service, and names nobody.
func TestContribution(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.reportOut("JobsDone = 0\n")
		joined := time.Now()
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.reportOut("CpusBusy = 4\nGpusBusy = 1\nJobsDone = 1\nJobsReason = \"alice's job 12.0 runs\"\n")
		w.activity(StateWorking)
		time.Sleep(2 * time.Hour)
		w.kill()
		w.reportOut("CpusBusy = 4\nGpusBusy = 1\nJobsDone = 3\nBytesIn = 1000\n")
		w.start(0)
		w.setOffline(true)
		time.Sleep(90 * time.Minute)
		w.kill()
		w.start(0)
		time.Sleep(30 * time.Minute)
		w.reportOut("JobsDone = 4\nBytesIn = 1000\nJobsBlockedBy = owner\nJobsReason = \"alice was here 12 s ago\"\n")
		time.Sleep(30 * time.Minute)
		w.reportOut("JobsDone = 4\nBytesIn = 1000\nJobsBlockedBy = owner\nJobsReason = \"alice was here 55 s ago\"\n")
		time.Sleep(30 * time.Minute)
		w.setOffline(false)
		time.Sleep(10 * time.Minute)
		k := w.activityKept(joined)
		got := k.sums()
		if h := time.Duration(got.CPUCoreSeconds) * time.Second; h > 16*time.Hour+5*time.Minute || h < 16*time.Hour-10*time.Minute {
			t.Errorf("%v of cores", h)
		}
		if got.JobsDone != 4 || got.BytesIn != 1000 {
			t.Errorf("%d jobs, %d bytes", got.JobsDone, got.BytesIn)
		}
		if h := got.States[StateOwner]; h < 66*time.Minute || h > 71*time.Minute {
			t.Errorf("%v in use by the owner", h)
		}
		for _, r := range w.fleet.Received().Activity {
			if text, _ := json.Marshal(r); strings.Contains(string(text), "alice") || strings.Contains(string(text), "12.0") || len(r.Jobs) > 0 {
				t.Errorf("sent %s", text)
			}
		}
		if n := len(w.fleet.Received().Activity); n > 200 {
			t.Errorf("%d records", n)
		}
		if st := w.fleet.Status(); st.SendProblem != "" {
			t.Error(st.SendProblem)
		}
		w.notRecorded("activity.lost")
	})
}

// The jobs that a report lists go to the service once each, and only what
// the report may say of them.
func TestContributionJobs(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.reportOut("JobsDone = 0\n")
		joined := time.Now()
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		end := time.Now().Add(-time.Minute).Unix()
		job := func(id, more string) string {
			return fmt.Sprintf(`{"ap":"ap1.example.org","id":%q,%s"start":%d,"end":%d,"ended":"done"}`, id, more, end-600, end)
		}
		w.reportOut("JobsDone = 1\nJobs = [" + job("12.0", `"project":"BioLab","owner":"alice","cmd":"/home/alice/run",`) + "]\n")
		time.Sleep(10 * time.Minute)
		w.kill()
		w.start(0)
		w.reportOut("JobsDone = 1\nJobsCut = 1\nJobs = [" + strings.Replace(job("13.0", ""), "done", "cut", 1) + "," + job("12.0", `"project":"BioLab",`) + "]\n")
		time.Sleep(10 * time.Minute)
		var sent []release.Job
		for _, r := range w.fleet.Received().Activity {
			sent = append(sent, r.Jobs...)
			if text, _ := json.Marshal(r); strings.Contains(string(text), "alice") {
				t.Errorf("sent %s", text)
			}
		}
		at := func(s int64) time.Time { return time.Unix(s, 0).UTC() }
		want := []release.Job{
			{AP: "ap1.example.org", ID: "12.0", Project: "BioLab", Start: at(end - 600), End: at(end), Ended: release.JobDone},
			{AP: "ap1.example.org", ID: "13.0", Start: at(end - 600), End: at(end), Ended: release.JobCut},
		}
		if !reflect.DeepEqual(sent, want) {
			t.Errorf("sent %+v", sent)
		}
		k := w.activityKept(joined)
		if got, err := k.Jobs(t.Context(), k.id, joined, time.Now(), 10); err != nil || len(got) != 2 {
			t.Errorf("kept %+v, %v", got, err)
		}
	})
}

// The reasons that are sent say nothing of what programs printed.
func TestDoingIsPlain(t *testing.T) {
	secret := "bob's job 7.0"
	for _, f := range []facts{{}, {problem: "ep failed: " + secret, plain: "ep failed"}, {paused: "paused by the owner"}} {
		for _, c := range append(slices.Clone(release.BlockedBy), release.OtherBlock, "") {
			r := release.Report{JobsReason: secret}
			if c != "" {
				r.JobsBlockedBy = []string{c}
			}
			d := f.doing([]release.Report{r})
			if d.state == "" || d.why == "" || strings.Contains(d.why, "bob") {
				t.Errorf("%+v, %s: %+v", f, c, d)
			}
		}
	}
	if d := (facts{}).doing(nil); d != (doing{}) {
		t.Errorf("nothing known: %+v", d)
	}
}

// A service from before this answers 404: the machine asks now and then, tells
// nobody of a problem, and sends it all once the service takes it.
func TestContributionToAnOldService(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		joined := time.Now()
		old := func(path string) fleettest.Trouble {
			if path == api.ActivityPath {
				return fleettest.Trouble{Status: 404}
			}
			return fleettest.Trouble{}
		}
		w.fleet.Trouble(old)
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.reportOut("CpusBusy = 2\n")
		for range 10 {
			time.Sleep(time.Hour)
			if p := w.fleet.Status().SendProblem; p != "" {
				t.Fatal(p)
			}
		}
		if n := w.fleet.Received().ActivityBatches; n < 5 || n > 12 {
			t.Errorf("%d requests in 10 hours", n)
		}
		if n := strings.Count(w.log(), "the service does not take it yet"); n != 1 {
			t.Errorf("logged %d times", n)
		}
		w.docker.say("ep", "hello")
		time.Sleep(10 * time.Second)
		if got := w.sentLogs("ep"); !slices.Equal(got, []string{"hello"}) {
			t.Errorf("logs %q", got)
		}
		w.fleet.Trouble(nil)
		time.Sleep(time.Hour + 10*time.Minute)
		if h := w.activityKept(joined).sums().States[StateWorking]; h < 11*time.Hour {
			t.Errorf("%v of work", h)
		}
	})
}

// When only activity fails, or hangs, the rest is sent as ever.
func TestContributionTrouble(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		for _, status := range []int{500, 503, 429, 400} {
			w.fleet.Trouble(func(path string) fleettest.Trouble {
				if path == api.ActivityPath {
					return fleettest.Trouble{Status: status, RetryAfter: "3600"}
				}
				return fleettest.Trouble{}
			})
			time.Sleep(10 * time.Minute)
			line := fmt.Sprint("despite ", status)
			w.docker.say("ep", line)
			time.Sleep(10 * time.Second)
			if got := w.sentLogs("ep"); len(got) == 0 || got[len(got)-1] != line {
				t.Errorf("%d: logs %q", status, got)
			}
			if _, _, p := w.agent.sender.state(); p != "" {
				t.Errorf("%d: %s", status, p)
			}
		}
		w.fleet.Trouble(nil)
		w.mu.Lock()
		w.stalls = true
		w.mu.Unlock()
		time.Sleep(3 * time.Hour)
		w.docker.say("ep", "hung")
		time.Sleep(activityLimit + 10*time.Second)
		if got := w.sentLogs("ep"); got[len(got)-1] != "hung" {
			t.Errorf("logs %q", got)
		}
		// Nor does it keep the end of the trail from going.
		w.until("a request that hangs", 2*time.Hour, func() bool {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.stalled > 0
		})
		w.end()
		w.allSent()
	})
}

// A record that the service will never take is passed over, and recorded.
func TestContributionSpoilt(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		joined := time.Now()
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.setOffline(true)
		w.reportOut("CpusBusy = 2\n")
		at := time.Now()
		for i := range 40 {
			time.Sleep(10 * time.Minute)
			text := ""
			switch i {
			case 11:
				text = "no record"
			case 17:
				text = fmt.Sprintf(`{"interval":{"start":%q,"end":%q,"state":"asleep"}}`, at.Format(time.RFC3339), at.Add(time.Hour).Format(time.RFC3339))
			case 23:
				text = fmt.Sprintf(`{"interval":{"start":%q,"end":%q,"state":"ready"}}`, at.AddDate(5, 0, 0).Format(time.RFC3339), at.AddDate(5, 0, 1).Format(time.RFC3339))
			default:
				continue
			}
			if err := w.agent.sampler.spool.add(activitySource, storedLine{Time: time.Now(), Text: text}); err != nil {
				t.Fatal(err)
			}
		}
		w.setOffline(false)
		time.Sleep(2 * time.Hour)
		w.fleet.Forgive() // it was not asked to like them
		if h := w.activityKept(joined).sums().States[StateWorking]; h < 8*time.Hour {
			t.Errorf("%v of work", h)
		}
		if _, n := w.agent.sampler.spool.waiting(); n > 2 {
			t.Errorf("%d still wait", n)
		}
		w.recorded("activity.lost activity they cannot be read", "activity.lost activity the service refused them", "activity.lost activity they are from the future")
	})
}

// Records that the service refuses, one after another, are dropped without
// waiting, and those behind them go on.
func TestContributionRefusedInARow(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		joined := time.Now()
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.setOffline(true)
		w.reportOut("CpusBusy = 2\n")
		time.Sleep(time.Hour)
		at := time.Now().Add(-time.Hour)
		for range 20 {
			text := fmt.Sprintf(`{"interval":{"start":%q,"end":%q,"state":"asleep"}}`, at.Format(time.RFC3339), at.Add(time.Minute).Format(time.RFC3339))
			if err := w.agent.sampler.spool.add(activitySource, storedLine{Time: time.Now(), Text: text}); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Hour)
		w.setOffline(false)
		w.until("all is sent", 20*time.Minute, func() bool {
			_, n := w.agent.sampler.spool.waiting()
			return n <= 2
		})
		time.Sleep(10 * time.Minute) // for the work that goes on, and the audit trail
		w.fleet.Forgive()            // it was not asked to like them
		if h := w.activityKept(joined).sums().States[StateWorking]; h < 110*time.Minute {
			t.Errorf("%v of work", h)
		}
		w.recorded("activity.lost activity the service refused them")
	})
}

// A panic while activity is sent is tried again.
func TestContributionPanics(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.panics[api.ActivityPath] = 3
		joined := time.Now()
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.reportOut("CpusBusy = 2\n")
		time.Sleep(2 * time.Hour)
		if h := w.activityKept(joined).sums().States[StateWorking]; h < 110*time.Minute {
			t.Errorf("%v of work", h)
		}
		w.recovered("sending", false)
	})
}

// Without a place for what it measures, the agent does the rest.
func TestNoPlaceToMeasure(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		if err := os.WriteFile(activityDir(w.cfg), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.docker.say("ep", "hello")
		time.Sleep(10 * time.Second)
		if got := w.sentLogs("ep"); !slices.Equal(got, []string{"hello"}) {
			t.Errorf("logs %q", got)
		}
		// The service is told why.
		if !slices.ContainsFunc(w.sentLogs(agentSource), func(l string) bool { return strings.Contains(l, "what the machine does is not measured") }) {
			t.Errorf("the agent's log has no word of it: %q", w.sentLogs(agentSource))
		}
		w.end()
		w.allSent()
	})
}

// The jobs that end just before a drained container goes are counted.
func TestLastReportOfADrain(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.reportOut("JobsDone = 0\n")
		joined := time.Now()
		g := w.want(reporting())
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.reportOut("CpusBusy = 1\nJobsDone = 0\n")
		w.job()
		w.activity(StateWorking)
		next := reporting()
		next.Version, next.Components[1].Image = "2", image("ep-2")
		w.want(next)
		w.until("the drain", time.Hour, func() bool { c := w.docker.running("ep"); return c != nil && c.drained })
		time.Sleep(10 * time.Minute)
		w.docker.mu.Lock()
		n := w.docker.reports
		w.docker.mu.Unlock()
		w.until("a report", time.Minute, func() bool { return w.docker.reports > n })
		w.reportOut("JobsDone = 1\n")
		w.finishJobs()
		w.until("version 2", time.Hour, func() bool { return w.runs("ep", "2") })
		time.Sleep(10 * time.Minute)
		// One from each container.
		if got := w.activityKept(joined).sums(); got.JobsDone != 2 {
			t.Errorf("%d jobs", got.JobsDone)
		}
	})
}

func TestMeasuredCopies(t *testing.T) {
	m := measured{Open: &span{State: "a"}, Hour: &hour{CPUms: 1, Jobs: []release.Job{{ID: "1.0"}}}, Known: map[string]known{"a": {}},
		Ready: []api.ActivityRecord{{}}, Seen: []string{"a"}}
	k := m.copy()
	k.Open.State, k.Hour.CPUms, k.Known["b"], k.Ready[0].Hour = "b", 2, known{}, &api.ActivityHour{}
	k.Hour.Jobs[0].ID, k.Seen[0] = "2.0", "b"
	if m.Open.State != "a" || m.Hour.CPUms != 1 || !maps.Equal(m.Known, map[string]known{"a": {}}) || m.Ready[0].Hour != nil ||
		m.Hour.Jobs[0].ID != "1.0" || m.Seen[0] != "a" {
		t.Errorf("the original changed: %+v", m)
	}
}

// ran is a job that ended at the start of the minute at.
func ran(id string, at time.Time, how string) release.Job {
	end := at.Truncate(time.Minute).UTC()
	return release.Job{AP: "ap1.example.org", ID: id, Project: "BioLab", Start: end.Add(-time.Hour), End: end, Ended: how}
}

// The jobs that reports list go to the service each once, with the hour in
// which they were seen, through restarts and crashes.
func TestSampleJobs(t *testing.T) {
	inRig(t, func(t *testing.T, r *rig) {
		lists := func(id string, jobs ...release.Job) {
			r.s.listen(&box{Container: docker.Container{ID: id, StartedAt: r.began}}, &release.Report{Jobs: jobs})
		}
		a := ran("1.0", time.Now(), release.JobDone)
		b := ran("2.0", time.Now().Add(time.Minute), release.JobCut) // evicted
		b.Project = ""                                               // and of no project
		lists("c1", a)
		r.do(rests, reportEvery)
		lists("c1", b, a) // the newest first
		r.do(rests, progressEvery)
		r.send(true)
		c := ran("3.0", time.Now(), release.JobDone)
		lists("c1", c, b, a)
		lists("c2", c) // another container lists it too
		r.do(rests, reportEvery)
		r.crash()
		lists("c1", c, b, a)
		time.Sleep(time.Until(time.Now().Truncate(time.Hour).Add(time.Hour))) // into the next hour
		d := ran("3.0", time.Now(), release.JobDone)                          // the same job, run again
		lists("c1", d, c, b)
		r.do(rests, reportEvery)
		r.s.finish()
		r.send(true)
		var sent []release.Job
		for _, rec := range r.sent {
			if len(rec.Jobs) > 0 && rec.Hour == nil {
				t.Errorf("jobs without an hour: %+v", rec)
			}
			sent = append(sent, rec.Jobs...)
		}
		if want := []release.Job{a, b, c, d}; !slices.EqualFunc(sent, want, func(x, y release.Job) bool { return x.Key() == y.Key() }) {
			t.Errorf("sent %+v, want %+v", sent, want)
		}
		got, err := r.Jobs(t.Context(), r.id, r.joined, time.Now().Add(time.Hour), 100)
		if want := []release.Job{d, c, b, a}; err != nil || !slices.Equal(got, want) {
			t.Errorf("kept %+v, %v", got, err)
		}
	})
}

// Of very many jobs, the last of an hour go, in records that the spool keeps
// whole.
func TestSampleManyJobs(t *testing.T) {
	inRig(t, func(t *testing.T, r *rig) {
		var all []release.Job
		for i := range api.MaxActivityJobs + 30 {
			j := ran(fmt.Sprint(i, ".0"), r.began.Add(-time.Duration(i)*time.Minute), release.JobDone)
			j.AP, j.Project = strings.Repeat("a", release.MaxJobText), strings.Repeat("é", release.MaxJobText/2)
			all = append(all, j)
			r.s.listen(&box{Container: docker.Container{ID: "c"}}, &release.Report{Jobs: all[max(0, i-9) : i+1]})
			r.s.sample(false)
		}
		r.s.finish()
		r.send(true)
		n := 0
		for _, rec := range r.sent {
			n += len(rec.Jobs)
			if text, _ := json.Marshal(rec); len(text) >= maxLogText || len(rec.Jobs) > api.MaxActivityJobs {
				t.Errorf("a record of %d bytes, %d jobs", len(text), len(rec.Jobs))
			}
		}
		if n < api.MaxActivityJobs || n > api.MaxActivityJobs+30 {
			t.Errorf("%d jobs sent", n)
		}
		if len(r.s.kept.Seen) > maxSeen {
			t.Errorf("%d seen", len(r.s.kept.Seen))
		}
	})
}
