package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/panics"
)

const (
	// maxBatch leaves room for what is around the lines.
	maxBatch = api.MaxBatchBytes - 1<<10
	// How long something new waits for company before it is sent.
	gatherAudit = time.Second
	gatherLogs  = 5 * time.Second
	// lastSend is how long an orderly stop waits for what is left to be sent.
	lastSend  = 5 * time.Second
	sendLimit = time.Minute // for one batch
	// maxRetryAfter is the longest that the service can silence a machine for.
	maxRetryAfter = time.Hour
)

// sender sends the audit trail, after it the logs, and then what the machine
// did, to the service. It has a goroutine of its own, so nothing else waits for
// the service.
type sender struct {
	fleet *fleet
	trail *trail
	spool *spool // nil if the owner keeps the logs here
	// activity has the records of what the machine did; nil if there can be
	// none. activityLost counts records that the service will never have.
	activity     *spool
	activityLost func(why string, n int64)
	secrets      *secrets
	log          *slog.Logger
	// admitted reports whether the service knows this machine. Until then
	// nothing is sent, and everything kept.
	admitted func() bool
	refused  func(error) // is told when the service has removed this machine
	changed  func()      // is told when a problem comes or goes; may be nil

	awake  chan struct{}
	ending chan struct{} // closed at an orderly stop

	// The rest belongs to the goroutine in run.
	path    string
	mark    position // how much of the audit trail the service has
	asked   int64    // the record that the service went back to, if it did
	plain   bool     // the service does not take compressed data
	audit   lane
	logs    lane
	acts    lane     // of activity
	sources []string // whose turn it is
	most    int      // records in a batch of activity; zero for as many as fit
	// actsProblem is why activity did not go out.
	actsProblem string

	mu      sync.Mutex
	problem string // for the owner
	panics  panics.Limiter
}

// lane is the way for one kind of data.
type lane struct {
	busy   bool      // there was something to send when last looked
	gather time.Time // nothing is sent before, so that it goes together
	hold   time.Time // nothing is sent before, because it did not work
	asked  time.Time // the part of hold that the service asked for
	tries  backoff
	limit  int // bytes in a batch
}

func newSender(cfg *Config, f *fleet, t *trail, hidden *secrets, log *slog.Logger) (*sender, error) {
	s := &sender{
		fleet: f, trail: t, secrets: hidden, log: log, path: filepath.Join(auditDir(cfg), "position"),
		awake: make(chan struct{}, 1), ending: make(chan struct{}),
		audit: lane{limit: maxBatch}, logs: lane{limit: maxBatch}, acts: lane{limit: maxBatch},
	}
	return s, readJSON(s.path, &s.mark)
}

func (s *sender) wake() { notify(s.awake) }

// run sends until ctx ends or, once ending is closed, until nothing is left.
func (s *sender) run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wg.Go(func() {
		// If this panics, rounds go on, and come later.
		s.panics.Log(s.log, panics.Catch("waiting for the audit trail", func() error {
			for seen := int64(0); s.trail.journal.Wait(ctx, seen) == nil; s.wake() {
				seen = s.trail.journal.Stats().Seq
			}
			return nil
		}))
	})
	last := false
	for ctx.Err() == nil {
		ending := false
		select {
		case <-s.ending:
			ending = true
		default:
		}
		if ending && !last {
			// One more try at the end, though tries failed before: the service
			// may be back, and the next start may be long in coming. Only a
			// wait that the service asked for still holds.
			last = true
			for _, l := range []*lane{&s.audit, &s.logs, &s.acts} {
				if l.hold.After(l.asked) {
					l.hold = l.asked
				}
			}
		}
		wait := time.Hour
		if s.admitted() {
			wait = s.round(ctx, ending)
		}
		if wait == 0 {
			continue
		}
		if ending {
			return // all is sent, or it does not work
		}
		timer := time.NewTimer(wait)
		select {
		case <-s.awake:
		case <-s.ending:
		case <-timer.C:
		case <-ctx.Done():
		}
		timer.Stop()
	}
}

// round sends one batch, and returns how long to wait before the next. The
// audit trail always goes first.
func (s *sender) round(ctx context.Context, ending bool) time.Duration {
	next := time.Hour
	report := func(l *lane, err error) {
		if l == &s.acts {
			s.activityFailed(err)
		} else {
			s.report(err)
		}
	}
	for _, l := range []struct {
		*lane
		gather time.Duration
		some   func() bool
		send   func(context.Context) (more bool, err error)
	}{
		{&s.audit, gatherAudit, s.someAudit, s.sendAudit},
		{&s.logs, gatherLogs, s.someLogs, s.sendLogs},
		{&s.acts, gatherActivity, s.someActivity, s.sendActivity},
	} {
		if !l.some() {
			l.busy = false
			continue
		}
		if !l.busy {
			l.busy, l.lane.gather = true, time.Now().Add(l.gather)
		}
		until := l.hold
		if !ending && l.lane.gather.After(until) {
			until = l.lane.gather
		}
		if wait := time.Until(until); wait > 0 {
			next = min(next, wait)
			continue
		}
		var more bool
		// A panic is a failure to send, which is tried again later.
		err := panics.Catch("sending", func() (err error) {
			more, err = l.send(ctx)
			return err
		})
		s.panics.Log(s.log, err)
		if ctx.Err() != nil {
			return time.Hour
		}
		if err == nil {
			l.busy = more
			l.tries, l.limit = backoff{}, maxBatch
			report(l.lane, nil)
			return 0
		}
		if !s.failed(l.lane, err) {
			return 0
		}
		report(l.lane, err)
		next = min(next, max(time.Until(l.hold), time.Millisecond))
	}
	return next
}

var (
	// errStuck means that the service answered but took nothing.
	errStuck = errors.New("the service did not take what was sent")
	// errLocal means that the problem is on this machine.
	errLocal = errors.New("cannot read or write what is kept for the service")
)

// failed decides when to try again. It returns false if that is at once.
func (s *sender) failed(l *lane, err error) bool {
	var e *apiError
	errors.As(err, &e)
	status := 0
	if e != nil {
		status = e.status
	}
	hold := func(lanes ...*lane) {
		d := l.tries.next()
		asked := e != nil && e.retryAfter > 0
		if asked {
			// Not all machines at the same moment.
			after := min(e.retryAfter, maxRetryAfter)
			d = max(d, after+rand.N(after/10+1)) //nolint:gosec // not a secret
		}
		at := time.Now().Add(d)
		for _, l := range lanes {
			if at.After(l.hold) {
				l.hold = at
			}
			if asked && at.After(l.asked) {
				l.asked = at
			}
		}
	}
	switch {
	case errors.Is(err, errAgain):
		return false
	case errors.Is(err, errAhead):
		return true
	case isRevoked(err):
		s.refused(err)
		return true
	case status == http.StatusUnsupportedMediaType && !s.plain:
		s.plain = true
		return false
	case status == http.StatusRequestEntityTooLarge && l.limit > 1:
		l.limit /= 4
		return false
	case notTaken(err):
		// It may learn to take this.
		l.hold = time.Now().Add(time.Hour)
		l.asked = l.hold
	case e == nil && !errors.Is(err, errStuck) && !errors.Is(err, errLocal), errorCode(err) == errUnauthorized, status >= 500, status == http.StatusTooManyRequests, status == http.StatusUnauthorized,
		status == http.StatusNotFound: // from a proxy, while the service restarts
		l.tries.max = 0
		if l == &s.acts {
			hold(l) // the others find out for themselves
		} else {
			hold(&s.audit, &s.logs, &s.acts)
		}
	default:
		l.tries.max = time.Hour
		hold(l)
	}
	return true
}

func (s *sender) report(err error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	s.mu.Lock()
	changed := (text != "") != (s.problem != "")
	if text != "" && text != s.problem {
		s.log.Warn("could not send the audit trail or logs", "error", text)
	}
	s.problem = text
	s.mu.Unlock()
	if changed && s.changed != nil {
		s.changed()
	}
}

func (s *sender) post(ctx context.Context, path string, batch any) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, sendLimit)
	defer cancel()
	body, err := json.Marshal(batch)
	if err != nil {
		return 0, err
	}
	var ack api.Ack
	status, err := s.fleet.exchange(ctx, http.MethodPost, path, body, !s.plain, &ack)
	if err == nil && (status != http.StatusOK || ack.Next < 1) {
		err = errStuck
	}
	return ack.Next, err
}

// unsent returns how many records of the audit trail the service lacks.
func (s *sender) unsent(mark position) int64 {
	head := s.trail.journal.Stats()
	if mark.Stream != head.StreamID {
		return head.Seq - max(head.OldestSeq, 1) + 1
	}
	return max(0, head.Seq-mark.Next+1)
}

func (s *sender) someAudit() bool { return s.unsent(s.mark) > 0 }

// nextAudit returns the next records that the service lacks.
func (s *sender) nextAudit() (b *api.AuditBatch, more bool, err error) {
	head := s.trail.journal.Stats()
	from := s.mark.Next
	if s.mark.Stream != head.StreamID {
		from = 1
	}
	r, err := audit.NewReader(s.trail.journal.Path(), from)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = r.Close() }()
	b = &api.AuditBatch{}
	size := 0
	for {
		l, err := r.Next()
		if errors.Is(err, io.EOF) {
			return b, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if l.Ad == nil {
			continue // the rest of a line that a crash cut off
		}
		stream, _ := l.Ad.EvaluateAttrString(audit.AttrStreamID)
		if stream == s.mark.Stream && l.Seq < s.mark.Next {
			continue
		}
		if stream == head.StreamID && l.Seq > head.Seq {
			return b, true, nil // not on disk for sure
		}
		if len(b.Lines) == 0 {
			b.StreamID, b.First = stream, l.Seq
		}
		line := string(l.Raw[:len(l.Raw)-1])
		encoded, err := json.Marshal(line)
		if err != nil {
			return nil, false, err
		}
		size += len(encoded) + 1
		if len(b.Lines) > 0 && (size > s.audit.limit || stream != b.StreamID || l.Seq != b.First+int64(len(b.Lines))) {
			return b, true, nil
		}
		b.Lines = append(b.Lines, line)
	}
}

func (s *sender) sendAudit(ctx context.Context) (bool, error) {
	b, more, err := s.nextAudit()
	if err != nil || len(b.Lines) == 0 {
		return false, errors.Join(errLocal, err)
	}
	next, err := s.post(ctx, api.AuditPath, b)
	if tooLarge(err) && len(b.Lines) == 1 {
		// Nothing can be done about this one.
		s.lost(b.StreamID, s.mark.Next, b.First)
		return more, s.moveTo(position{Stream: b.StreamID, Next: b.First + 1})
	}
	if err != nil {
		return false, err
	}
	switch {
	case next > b.First:
		s.asked = 0
		if s.mark.Stream != "" && s.mark.Stream != b.StreamID {
			s.lost(s.mark.Stream, s.mark.Next, 0)
		} else if s.mark.Stream != "" && b.First > s.mark.Next {
			s.lost(b.StreamID, s.mark.Next, b.First-1)
		}
	case next == b.First || next == s.asked:
		err = errStuck
	default:
		s.asked = next
	}
	return more || next < b.First+int64(len(b.Lines)), errors.Join(err, s.moveTo(position{Stream: b.StreamID, Next: next}))
}

// lost records that the service will never have some records. A last of zero
// means that it is not known how many there were.
func (s *sender) lost(stream string, first, last int64) {
	details := map[string]any{"Stream": stream, "FirstSeq": first}
	if last > 0 {
		details["LastSeq"] = last
	}
	s.trail.record(auditAuditLost, audit.AppEvent{
		Subject: "audit", Error: "records were deleted or refused before the service had them", Details: details,
	})
}

func tooLarge(err error) bool {
	var e *apiError
	return errors.As(err, &e) && e.status == http.StatusRequestEntityTooLarge
}

func (s *sender) moveTo(p position) error {
	if p == s.mark {
		return nil
	}
	s.mu.Lock()
	s.mark = p
	s.mu.Unlock()
	return writeJSON(s.path, p)
}

func (s *sender) someLogs() bool {
	if s.spool == nil {
		return false
	}
	names, _ := s.spool.waiting()
	s.sources = slices.DeleteFunc(s.sources, func(name string) bool { return !slices.Contains(names, name) })
	// A source that has begun to wait takes its turn after those that wait
	// already.
	for _, name := range names {
		if !slices.Contains(s.sources, name) {
			s.sources = append(s.sources, name)
		}
	}
	return len(names) > 0
}

// sendLogs sends one batch of one source. The sources take turns.
func (s *sender) sendLogs(ctx context.Context) (bool, error) {
	name := s.sources[0]
	b, more, err := s.spool.batch(name, s.logs.limit, s.secrets)
	if err != nil || b == nil {
		return false, errors.Join(err, errLocal)
	}
	next, err := s.post(ctx, api.LogPath, b)
	if tooLarge(err) && len(b.Lines) == 1 {
		next, err = b.First+1, nil
	}
	if err != nil {
		return false, err
	}
	progress, err := s.spool.acknowledge(b, next)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errLocal, err)
	}
	if !progress {
		return false, errStuck
	}
	s.sources = s.sources[1:]
	if more || next < b.First+int64(len(b.Lines)) {
		s.sources = append(s.sources, name)
	}
	return len(s.sources) > 0, nil
}

// finish sends what is left, but not for long.
func (s *sender) finish(done <-chan struct{}) {
	close(s.ending)
	limit := time.NewTimer(lastSend)
	defer limit.Stop()
	select {
	case <-done:
	case <-limit.C:
	}
}

// state describes the sender for the owner.
func (s *sender) state() (records, lines int64, problem string) {
	s.mu.Lock()
	mark, problem := s.mark, s.problem
	s.mu.Unlock()
	if s.spool != nil {
		_, lines = s.spool.waiting()
	}
	return s.unsent(mark), lines, problem
}

// teeHandler gives every record of the log to two handlers.
type teeHandler struct{ a, b slog.Handler }

func (t teeHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return t.a.Enabled(ctx, l) || t.b.Enabled(ctx, l)
}

func (t teeHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range []slog.Handler{t.a, t.b} {
		if h.Enabled(ctx, r.Level) {
			errs = append(errs, h.Handle(ctx, r.Clone()))
		}
	}
	return errors.Join(errs...)
}

func (t teeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return teeHandler{t.a.WithAttrs(attrs), t.b.WithAttrs(attrs)}
}

func (t teeHandler) WithGroup(name string) slog.Handler {
	return teeHandler{t.a.WithGroup(name), t.b.WithGroup(name)}
}

// tee returns a log whose records also go to w, which adds the time.
func tee(log *slog.Logger, w io.Writer) *slog.Logger {
	text := slog.NewTextHandler(w, &slog.HandlerOptions{ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey && len(groups) == 0 {
			return slog.Attr{}
		}
		return a
	}})
	return slog.New(teeHandler{log.Handler(), text})
}
