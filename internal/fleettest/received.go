package fleettest

import (
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htc-fleet/api"
)

// Received is what hosts have sent of their audit trails and logs.
type Received struct {
	Audit []string // records in the order of their numbers
	// Logs has the lines of each source. Gaps counts the lines that the host
	// did not have any more.
	Logs map[string][]api.LogLine
	Gaps map[string]int64
	// Streams counts the streams of each source, and Batches the requests.
	Streams map[string]int
	Batches int
	Largest int // bytes in one batch
	// Activity has the records of what hosts did, as they came, and
	// ActivityBatches counts the requests with them, which Batches does not.
	Activity        []api.ActivityRecord
	ActivityBatches int
}

// Trouble is an answer that makes a host's life hard. A status of zero means
// none.
type Trouble struct {
	Status     int
	Code       string // of the error; "trouble" if empty
	RetryAfter string
	Keep       bool // take the batch all the same, as if the answer were lost
}

// journal is one host's audit trail or log.
type journal struct {
	next int64
	// asked says that the host was asked for what is missing, and should now
	// send the next that it has.
	asked bool
	have  map[int64]string
}

// Trouble sets how batches for a path are answered; nil means well. It is
// called for every batch.
func (s *Server) Trouble(f func(path string) Trouble) { s.change(func() { s.trouble = f }) }

// Forget drops what hosts have sent from a number on, as a service does that
// was restored from a backup.
func (s *Server) Forget(from int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.journals {
		j.next = min(j.next, from)
		for n := range j.have {
			if n >= from {
				delete(j.have, n)
			}
		}
	}
	s.got.Audit = s.got.Audit[:min(int64(len(s.got.Audit)), from-1)]
}

// Received returns what has come so far.
func (s *Server) Received() Received {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.got
	out.Audit = append([]string(nil), s.got.Audit...)
	out.Activity = append([]api.ActivityRecord(nil), s.got.Activity...)
	out.Logs = map[string][]api.LogLine{}
	for name, lines := range s.got.Logs {
		out.Logs[name] = append([]api.LogLine(nil), lines...)
	}
	return out
}

func (s *Server) received(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == api.ActivityPath {
		s.got.ActivityBatches++
	} else {
		s.got.Batches++
	}
	var trouble Trouble
	if s.trouble != nil {
		trouble = s.trouble(r.URL.Path)
	}
	refuse := func() {
		if trouble.RetryAfter != "" {
			w.Header().Set("Retry-After", trouble.RetryAfter)
		}
		fail(w, trouble.Status, cmp.Or(trouble.Code, "trouble"))
	}
	if trouble.Status != 0 && !trouble.Keep {
		refuse()
		return
	}
	body := io.Reader(r.Body)
	if r.Header.Get("Content-Encoding") == "gzip" {
		var err error
		if body, err = gzip.NewReader(r.Body); err != nil {
			s.problem(w, err.Error())
			return
		}
	}
	data, err := io.ReadAll(body)
	if err != nil || len(data) > api.MaxBatchBytes {
		s.problem(w, fmt.Sprintf("a batch of %d bytes, %v", len(data), err))
		return
	}
	s.got.Largest = max(s.got.Largest, len(data))
	var next int64
	switch r.URL.Path {
	case api.AuditPath:
		var b api.AuditBatch
		if err = json.Unmarshal(data, &b); err == nil {
			next, err = s.takeAudit(&b)
		}
	case api.ActivityPath:
		var b api.ActivityBatch
		if err = json.Unmarshal(data, &b); err == nil {
			next, err = s.takeActivity(&b)
		}
	default:
		var b api.LogBatch
		if err = json.Unmarshal(data, &b); err == nil {
			next, err = s.takeLogs(&b)
		}
	}
	switch {
	case err != nil:
		s.problem(w, err.Error())
	case trouble.Status != 0:
		refuse()
	default:
		answer(w, api.Ack{Next: next})
	}
}

func (s *Server) journal(name string) (j *journal, isNew bool) {
	if s.journals == nil {
		s.journals = map[string]*journal{}
	}
	if j = s.journals[name]; j == nil {
		j = &journal{next: 1, have: map[int64]string{}}
		s.journals[name] = j
		return j, true
	}
	return j, false
}

func (j *journal) missing(first int64) bool {
	ask := first > j.next && !j.asked
	j.asked = ask
	return ask
}

// takeAudit checks the numbers and the chain of hashes.
func (s *Server) takeAudit(b *api.AuditBatch) (int64, error) {
	if b.StreamID == "" || b.First < 1 || len(b.Lines) == 0 {
		return 0, fmt.Errorf("bad audit batch: %.200v", b)
	}
	j, _ := s.journal(b.StreamID)
	if j.missing(b.First) {
		return j.next, nil
	}
	for i, line := range b.Lines {
		n := b.First + int64(i)
		ad, err := audit.ParseLine([]byte(line))
		if err != nil {
			return 0, fmt.Errorf("audit record %d: %w", n, err)
		}
		seq, _ := ad.EvaluateAttrInt(audit.AttrSeq)
		stream, _ := ad.EvaluateAttrString(audit.AttrStreamID)
		if seq != n || stream != b.StreamID {
			return 0, fmt.Errorf("audit record %d has number %d in stream %s", n, seq, stream)
		}
		if old, ok := j.have[n]; ok {
			if old != line {
				return 0, fmt.Errorf("audit record %d came again and was another", n)
			}
			continue
		}
		if before, ok := j.have[n-1]; ok {
			sum := sha256.Sum256([]byte(before + "\n"))
			if prev, _ := ad.EvaluateAttrString(audit.AttrPrevHash); prev != hex.EncodeToString(sum[:]) {
				return 0, fmt.Errorf("the chain breaks at audit record %d", n)
			}
		}
		j.have[n] = line
		s.got.Audit = append(s.got.Audit, line)
		j.next = max(j.next, n+1)
	}
	return j.next, nil
}

func (s *Server) takeLogs(b *api.LogBatch) (int64, error) {
	if b.StreamID == "" || b.Source == "" || b.First < 1 || len(b.Lines) == 0 {
		return 0, fmt.Errorf("bad log batch: %.200v", b)
	}
	if s.got.Logs == nil {
		s.got.Logs, s.got.Gaps, s.got.Streams = map[string][]api.LogLine{}, map[string]int64{}, map[string]int{}
	}
	j, isNew := s.journal(b.Source + " " + b.StreamID)
	if isNew {
		s.got.Streams[b.Source]++
	}
	if j.missing(b.First) {
		return j.next, nil
	}
	if gap := b.First - j.next; gap > 0 {
		s.got.Gaps[b.Source] += gap
	}
	for i, line := range b.Lines {
		n := b.First + int64(i)
		if len(line.Text) > 8<<10 || !utf8.ValidString(line.Text) || line.Time.IsZero() {
			return 0, fmt.Errorf("line %d of %s is not as it should be: %.200v", n, b.Source, line)
		}
		if old, ok := j.have[n]; ok {
			if old != line.Text {
				return 0, fmt.Errorf("line %d of %s came again and was another", n, b.Source)
			}
			continue
		}
		j.have[n] = line.Text
		s.got.Logs[b.Source] = append(s.got.Logs[b.Source], line)
		j.next = max(j.next, n+1)
	}
	return j.next, nil
}

func (s *Server) takeActivity(b *api.ActivityBatch) (int64, error) {
	if b.StreamID == "" || b.First < 1 || len(b.Records) == 0 || len(b.Records) > api.MaxActivityRecords {
		return 0, fmt.Errorf("bad activity batch: %.200v", b)
	}
	j, _ := s.journal("activity " + b.StreamID)
	for i, r := range b.Records {
		n := b.First + int64(i)
		text, err := json.Marshal(r)
		if err == nil {
			err = checkActivity(&r)
		}
		if err != nil {
			return 0, fmt.Errorf("activity record %d: %w", n, err)
		}
		if old, ok := j.have[n]; ok {
			if old != string(text) {
				return 0, fmt.Errorf("activity record %d came again and was another", n)
			}
			continue
		}
		j.have[n] = string(text)
		s.got.Activity = append(s.got.Activity, r)
		j.next = max(j.next, n+1)
	}
	return max(j.next, b.First+int64(len(b.Records))), nil
}

func checkActivity(r *api.ActivityRecord) error {
	late := time.Now().Add(5 * time.Minute)
	switch {
	case (r.Interval == nil) == (r.Hour == nil):
		return errors.New("neither an interval nor an hour, or both")
	case len(r.Jobs) > 0 && r.Hour == nil || len(r.Jobs) > api.MaxActivityJobs:
		return fmt.Errorf("%d jobs without an hour, or too many", len(r.Jobs))
	case r.Interval != nil:
		iv := r.Interval
		if !slices.Contains(api.ActivityStates, iv.State) || !iv.Start.Before(iv.End) || iv.End.After(late) || iv.End.Sub(iv.Start) > api.MaxActivityInterval {
			return fmt.Errorf("the interval %+v", *iv)
		}
	default:
		h := *r.Hour
		if !h.Start.Equal(h.Start.Truncate(time.Hour)) || h.Start.After(late) || h.Source == "" || len(h.Source) > 64 ||
			min(h.CPUCoreSeconds, h.GPUSeconds, h.JobsDone, h.JobsCut, h.BytesIn, h.BytesOut) < 0 {
			return fmt.Errorf("the hour %+v", h)
		}
	}
	return nil
}
