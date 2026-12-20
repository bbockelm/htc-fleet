package testhost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/secret"
)

func (h *Host) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	_, err = h.do(ctx, http.MethodPost, path, "application/json", body, h.Token.AccessToken, out)
	return err
}

// SendAudit sends records and returns which the service wants next.
func (h *Host) SendAudit(ctx context.Context, b api.AuditBatch) (int64, error) {
	var a api.Ack
	err := h.post(ctx, api.AuditPath, b, &a)
	return a.Next, err
}

// SendLogs sends lines of a log and returns which the service wants next.
func (h *Host) SendLogs(ctx context.Context, b api.LogBatch) (int64, error) {
	var a api.Ack
	err := h.post(ctx, api.LogPath, b, &a)
	return a.Next, err
}

// SendActivity sends records of what the host did and returns which the
// service wants next.
func (h *Host) SendActivity(ctx context.Context, b api.ActivityBatch) (int64, error) {
	var a api.Ack
	err := h.post(ctx, api.ActivityPath, b, &a)
	return a.Next, err
}

// Trail is an audit journal of a host.
type Trail struct {
	journal *audit.Journal
	next    int64
}

// OpenTrail opens the journal in a directory, or starts one.
func OpenTrail(dir, host string) (*Trail, error) {
	j, err := audit.Open(audit.Options{Path: filepath.Join(dir, audit.FileName("ZYGOTE")), Host: host, Subsys: "ZYGOTE", DaemonName: host})
	if err != nil {
		return nil, err
	}
	return &Trail{journal: j, next: 1}, nil
}

// Record adds a record.
func (t *Trail) Record(event, actor, target, outcome string, details map[string]any) {
	e := audit.NewAppEvent(event, actor)
	e.Time, e.Target, e.Outcome, e.Details = time.Now(), target, outcome, details
	t.Note(e)
}

// Note adds a record as it is.
func (t *Trail) Note(e audit.AppEvent) { t.journal.RecordApp(context.Background(), e) }

// Batch returns records from a number on.
func (t *Trail) Batch(ctx context.Context, first int64, limit int) (*api.AuditBatch, error) {
	if err := t.journal.Flush(ctx); err != nil {
		return nil, err
	}
	b := &api.AuditBatch{StreamID: t.journal.Stats().StreamID, First: first}
	r, err := audit.NewReader(t.journal.Path(), first)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	for len(b.Lines) < limit {
		l, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(b.Lines) == 0 {
			b.First = l.Seq
		}
		b.Lines = append(b.Lines, strings.TrimSuffix(string(l.Raw), "\n"))
	}
	return b, nil
}

// Push sends what the service does not have.
func (t *Trail) Push(ctx context.Context, h *Host) error {
	for {
		b, err := t.Batch(ctx, t.next, 200)
		if err != nil || len(b.Lines) == 0 {
			return err
		}
		if t.next, err = h.SendAudit(ctx, *b); err != nil {
			return err
		}
	}
}

// Close closes the journal.
func (t *Trail) Close() error { return t.journal.Close() }

// Log is one log of a host. It holds what has not been sent.
type Log struct {
	Stream, Source string
	next           int64
	lines          []api.LogLine
}

// NewLog starts a log.
func NewLog(source string) *Log { return &Log{Stream: secret.New(), Source: source, next: 1} }

// Add adds a line.
func (l *Log) Add(at time.Time, text string) {
	l.lines = append(l.lines, api.LogLine{Time: at, Text: text})
}

// Drop loses n lines before the next.
func (l *Log) Drop(n int64) { l.next += n }

// Push sends the lines.
func (l *Log) Push(ctx context.Context, h *Host) error {
	for len(l.lines) > 0 {
		b := api.LogBatch{StreamID: l.Stream, Source: l.Source, First: l.next, Lines: l.lines[:min(len(l.lines), 2000)]}
		next, err := h.SendLogs(ctx, b)
		if err == nil && next < l.next {
			next, err = h.SendLogs(ctx, b) // it has nothing older to send
		}
		if err != nil {
			return err
		}
		l.lines, l.next = l.lines[min(next-l.next, int64(len(l.lines))):], next
	}
	return nil
}

// Feed makes Run send an audit trail and logs that look like those of a host.
type Feed struct {
	Trail *Trail
	Every time.Duration // between two lines of a component's log
	logs  map[string]*Log
	last  time.Time
	count int
}

func (f *Feed) log(source, text string) {
	if f.logs == nil {
		f.logs = map[string]*Log{}
	}
	if f.logs[source] == nil {
		f.logs[source] = NewLog(source)
	}
	f.logs[source].Add(time.Now(), text)
}

// chatter is what components say.
var chatter = []string{
	"accepting work",
	"job 4711.0 started",
	"\x1b[32mINFO\x1b[0m heartbeat sent to the pool",
	"job 4711.0 is called <b>simulation</b>",
	"job 4711.0 uses 3.2 GB of memory",
	"WARNING: the disk is 81% full",
	"job 4711.0 exited with status 0",
}

func (f *Feed) applied(d *api.Desired, s *api.Status) {
	f.Trail.Record("zygote.applied", "agent", d.Generation, audit.OutcomeSuccess, map[string]any{"Release": s.ReleaseDigest})
	f.log("agent", "applied configuration "+d.Generation)
	for _, c := range s.Components {
		f.Trail.Record("zygote.component."+c.State, "agent", c.Name, audit.OutcomeSuccess, map[string]any{"Image": c.Image})
		f.log("agent", "component "+c.Name+" is "+c.State)
		f.log(c.Name, "starting "+c.Image)
	}
}

// push adds to the logs and sends everything that the service will take. The
// rest is sent the next time.
func (f *Feed) push(ctx context.Context, h *Host, s *api.Status) error {
	if s != nil && time.Since(f.last) >= f.Every {
		f.last = time.Now()
		for _, c := range s.Components {
			f.log(c.Name, chatter[f.count%len(chatter)])
		}
		f.count++
	}
	err := f.Trail.Push(ctx, h)
	for _, l := range f.logs {
		if err == nil && h.SendsLogs {
			err = l.Push(ctx, h)
		}
	}
	var e *Error
	if errors.As(err, &e) && (e.Status == http.StatusTooManyRequests || e.Status == http.StatusServiceUnavailable) {
		return nil
	}
	return err
}
