package server

import (
	"compress/gzip"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/logstore"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/fleetd/trail"
)

const (
	// maxIntakes is how many batches are taken at a time, from all hosts.
	maxIntakes = 64
	// maxLogLines is more than fit in a batch whose lines have times.
	maxLogLines = 25_000

	trailPerMinute, trailBurst = 4 << 20, 8 << 20 // bytes, for each host
	logsPerMinute, logsBurst   = 10 << 20, 20 << 20
)

// intake takes batches of one kind from hosts: one at a time from each, and
// no more bytes than its share, so that one host does not hold up others.
type intake struct {
	share *limiter
	slots chan struct{}

	mu   sync.Mutex
	busy map[string]bool
}

func newIntake(slots chan struct{}, perMinute, burst int) *intake {
	return &intake{share: newLimiter(perMinute, burst), slots: slots, busy: map[string]bool{}}
}

// begin admits a host, or returns after how long it may try again.
func (i *intake) begin(host string) (end func(), wait time.Duration) {
	if wait := i.share.wait(host); wait > 0 {
		return nil, wait
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.busy[host] {
		return nil, time.Second
	}
	select {
	case i.slots <- struct{}{}:
	default:
		return nil, 5 * time.Second
	}
	i.busy[host] = true
	return func() {
		<-i.slots
		i.mu.Lock()
		defer i.mu.Unlock()
		delete(i.busy, host)
	}, 0
}

// counter counts what is read of a body.
type counter struct {
	io.ReadCloser
	n int
}

func (c *counter) Read(b []byte) (int, error) {
	n, err := c.ReadCloser.Read(b)
	c.n += n
	return n, err
}

// readBatch reads a batch, or answers the request and returns false. end must
// be called in either case.
func (s *Server) readBatch(w http.ResponseWriter, r *http.Request, host string, i *intake, v any) (end func(), ok bool) {
	done, wait := i.begin(host)
	if wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		apiError(w, http.StatusTooManyRequests, errSlowDown, "this machine sends more than its share")
		return func() {}, false
	}
	body := &counter{ReadCloser: r.Body}
	r.Body = body
	defer func() { i.share.take(host, body.n) }()
	switch enc := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))); enc {
	case "", "identity":
	case "gzip":
		// The limit is on what the body holds once uncompressed: readJSON
		// applies it to what is read from here.
		z, err := gzip.NewReader(http.MaxBytesReader(w, body, api.MaxBatchBytes))
		if err != nil {
			apiError(w, http.StatusBadRequest, errInvalidRequest, "the body is not gzip")
			return done, false
		}
		r.Body = struct {
			io.Reader
			io.Closer
		}{z, body}
	default:
		apiError(w, http.StatusUnsupportedMediaType, errInvalidRequest, "the Content-Encoding is not gzip")
		return done, false
	}
	return done, readJSON(w, r, api.MaxBatchBytes, v)
}

// apiAudit takes records of a host's audit journal. A host writes only to its
// own trail: which one is decided by its token.
func (s *Server) apiAudit(w http.ResponseWriter, r *http.Request, q *request) {
	var b api.AuditBatch
	end, ok := s.readBatch(w, r, q.host.ID, s.trailIntake, &b)
	defer end()
	if !ok {
		return
	}
	if b.StreamID == "" || len(b.StreamID) > 128 || cleanText(b.StreamID, 128) != b.StreamID {
		apiError(w, http.StatusBadRequest, errInvalidRequest, "stream_id is not usable")
		return
	}
	lim := store.TrailLimits{PerHost: int64(s.cfg.Audit.PerMachineMB) << 20, Total: int64(s.cfg.Audit.MachinesMB) << 20}
	res, err := s.store.TakeTrail(r.Context(), q.host.ID, b.StreamID, b.First, b.Lines, lim, cleanText)
	switch {
	case errors.Is(err, store.ErrRevoked):
		revoked(w)
		return
	case errors.Is(err, trail.ErrBatch):
		apiError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
		return
	case err != nil:
		s.apiFail(w, r, err)
		return
	}
	if len(res.Broken) > 0 {
		s.log.Warn("a machine's audit trail is broken", "host", q.host.ID, "stream", b.StreamID, "problems", len(res.Broken))
		s.notifyTrailBroken(r.Context(), q.host, len(res.Broken))
		s.noteLimited(r.Context(), q.host.ID, store.Service, store.TrailBroken, q.host.ID, truncate(strings.Join(res.Broken, " "), maxMessage),
			store.Fields{"Stream": b.StreamID, "First": b.First, "Problems": len(res.Broken)})
	}
	for _, id := range res.Trimmed {
		s.noteLimited(r.Context(), id, store.Service, store.TrailTrimmed, id, "", nil)
	}
	writeJSON(w, http.StatusOK, api.Ack{Next: res.Next})
}

// apiLogs takes lines of a host's logs.
func (s *Server) apiLogs(w http.ResponseWriter, r *http.Request, q *request) {
	var b api.LogBatch
	end, ok := s.readBatch(w, r, q.host.ID, s.logsIntake, &b)
	defer end()
	if !ok {
		return
	}
	if len(b.Lines) > maxLogLines {
		apiError(w, http.StatusBadRequest, errInvalidRequest, "a batch has at most "+strconv.Itoa(maxLogLines)+" lines")
		return
	}
	lines := make([]logstore.Line, len(b.Lines))
	for i, l := range b.Lines {
		lines[i] = logstore.Line{Time: l.Time, Text: l.Text}
	}
	next, err := s.logs.Append(q.host.ID, b.Source, b.StreamID, b.First, lines)
	if errors.Is(err, logstore.ErrBatch) {
		apiError(w, http.StatusBadRequest, errInvalidRequest, err.Error())
		return
	}
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, api.Ack{Next: next})
}
