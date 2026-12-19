package server

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/logstore"
)

const (
	logPage    = 500
	logWait    = 25 * time.Second
	maxReaders = 16 // of logs at a time
)

type webLogSource struct {
	Name  string     `json:"name"`
	Bytes int64      `json:"bytes"`
	Last  *time.Time `json:"last"`
}

func (s *Server) logSources(id string) []webLogSource {
	out := []webLogSource{}
	for _, v := range s.logs.Sources(id) {
		out = append(out, webLogSource{v.Name, v.Bytes, timeOrNil(v.Last)})
	}
	return out
}

type webLogLine struct {
	Time time.Time `json:"time"`
	Text string    `json:"text"`
	// Missing is how many lines are missing here, and Restarted says that
	// the machine lost count. Neither is a line.
	Missing   int64 `json:"missing,omitempty"`
	Restarted bool  `json:"restarted,omitempty"`
}

type webLogPage struct {
	Lines   []webLogLine `json:"lines"`
	Older   string       `json:"older,omitempty"`
	Newer   string       `json:"newer,omitempty"`
	More    bool         `json:"more,omitempty"`
	Removed bool         `json:"removed,omitempty"`
}

// logQuery reads a query, or answers the request and returns false.
func logQuery(w http.ResponseWriter, r *http.Request) (logstore.Query, bool) {
	v := r.URL.Query()
	q := logstore.Query{Source: v.Get("source"), Text: v.Get("q"), Before: v.Get("before"), After: v.Get("after"), Limit: logPage}
	var err1, err2 error
	q.From, err1 = queryTime(v, "from")
	q.To, err2 = queryTime(v, "to")
	if err1 != nil || err2 != nil || !logstore.ValidSource(q.Source) || len(q.Text) > 200 {
		badFilter(w)
		return q, false
	}
	return q, true
}

// jobOwner is each form in which HTCondor's logs name the user whose job it
// is, with what the machine's owner sees in its place. Staff see the lines as
// they came.
var jobOwner = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`(Remote owner is ).*`), "${1}" + someUser},
	{regexp.MustCompile(`\(owner: '.*?'\)`), "(owner: '" + someUser + "')"},
	{regexp.MustCompile(`htcondor\.org/[^/\s'"]+/`), "htcondor.org/a-user/"},
	{regexp.MustCompile(`(?i)(\b\w*(?:user|owner)\s*(?:=\?=|==|=)\s*)(?:"(?:[^"\\]|\\.)*"?|'[^']*'?|[^\s,;)\]]+)`), `${1}"` + someUser + `"`},
}

const someUser = "a user"

// shownTo says how a viewer sees the lines of a machine's logs.
func shownTo(q *request) func(string) string {
	if q.staff {
		return nil
	}
	return func(text string) string {
		for _, o := range jobOwner {
			text = o.re.ReplaceAllString(text, o.with)
		}
		return text
	}
}

// readLogs reads a page, after waiting for others that read.
func (s *Server) readLogs(ctx context.Context, id string, q logstore.Query) (*logstore.Page, error) {
	select {
	case s.reading <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.reading }()
	return s.logs.Read(id, q)
}

// webLogs shows lines of a host's log. With after and wait it answers once
// there are lines, or after a while without any.
func (s *Server) webLogs(w http.ResponseWriter, r *http.Request, q *request) {
	query, ok := logQuery(w, r)
	if !ok {
		return
	}
	query.Shown = shownTo(q)
	var wait <-chan time.Time
	if query.After != "" && r.URL.Query().Get("wait") != "" {
		wait = time.After(logWait)
	}
	for {
		// Asking before reading means that no line falls between the two.
		arrived := s.logs.Arrived(q.host.ID)
		p, err := s.readLogs(r.Context(), q.host.ID, query)
		if errors.Is(err, logstore.ErrQuery) {
			badFilter(w)
			return
		}
		if err != nil {
			s.webFail(w, r, err)
			return
		}
		if wait == nil || len(p.Entries) > 0 || p.Removed || p.More {
			writeJSON(w, http.StatusOK, logPageOf(p))
			return
		}
		query.After = p.Newer
		if s.beforeWait != nil {
			s.beforeWait()
		}
		select {
		case <-arrived:
			continue
		case <-wait:
		case <-s.stopping:
		case <-r.Context().Done():
			return
		}
		writeJSON(w, http.StatusOK, logPageOf(p))
		return
	}
}

func logPageOf(p *logstore.Page) webLogPage {
	out := webLogPage{Lines: make([]webLogLine, len(p.Entries)), Older: p.Older, Newer: p.Newer, More: p.More, Removed: p.Removed}
	for i, e := range p.Entries {
		out.Lines[i] = webLogLine{Time: e.Time, Text: e.Text, Missing: e.Missing, Restarted: e.Restarted}
	}
	return out
}

// webLogDownload gives the lines as a text file.
func (s *Server) webLogDownload(w http.ResponseWriter, r *http.Request, q *request) {
	query, ok := logQuery(w, r)
	if !ok {
		return
	}
	query.Shown = shownTo(q)
	attach(w, "text/plain; charset=utf-8", q.host.ID+"-"+query.Source+"-"+time.Now().UTC().Format("20060102-150405")+".log")
	if err := s.logs.Write(w, q.host.ID, query, func() error { return s.moreTime(w) }); err != nil {
		s.cutOff(r, err)
	}
}
