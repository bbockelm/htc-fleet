package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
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
// is. The machine's owner sees someUser in its place; staff see the lines as
// they came.
var jobOwner = []struct {
	re   *regexp.Regexp
	with func(m []string) string
}{
	{regexp.MustCompile(`(Remote owner is ).*`), func(m []string) string { return m[1] + someUser }},
	{regexp.MustCompile(`\(owner: '.*?'\)`), func([]string) string { return "(owner: '" + someUser + "')" }},
	{regexp.MustCompile(`htcondor\.org/[^/\s'"]+/`), func([]string) string { return "htcondor.org/a-user/" }},
	// A name that ends in User or Owner, also as a JSON key, and its value
	{regexp.MustCompile(`(?i)(\b\w*(?:user|owner)"?\s*` + compared + `\s*)` + ownerValue), func(m []string) string { return m[1] + asValue(m[2], "") }},
	// ClassAd's is and isnt, only with a string: in prose they are words
	{regexp.MustCompile(`(\b\w*(?:User|Owner)\s+(?i:is|isnt)\s+)("(?:[^"\\]|\\.)*"?)`), func(m []string) string { return m[1] + asValue(m[2], "") }},
	// An accounting group, which ends with the user
	{regexp.MustCompile(`(?i)(\b\w*(?:accountinggroup|remotegroup)"?\s*` + compared + `\s*)` + ownerValue), func(m []string) string {
		return m[1] + asValue(m[2], groupOf(m[2]))
	}},
}

const (
	someUser = "a user"
	// compared is how a value follows a name: as an attribute's, in a ClassAd
	// comparison, as key=value or as key: value.
	compared   = `(?:=\?=|=!=|==|!=|=|:)`
	ownerValue = `("(?:[^"\\]|\\.)*"?|'[^']*'?|[^\s,;)\]}]+)`
)

// mayNameOwner says whether a line may hold one of the forms of jobOwner.
func mayNameOwner(text string) bool {
	low := strings.ToLower(text)
	return strings.Contains(low, "user") || strings.Contains(low, "owner") || strings.Contains(low, "group") ||
		strings.Contains(low, "htcondor.org/")
}

// asValue is someUser after group, quoted as value is: in double quotes if it
// is not quoted.
func asValue(value, group string) string {
	if strings.HasPrefix(value, "'") {
		return "'" + group + someUser + "'"
	}
	return `"` + group + someUser + `"`
}

// groupOf is the groups of an accounting group, which ends with the user
// after a dot, with the dot: "" if it is no more than the user.
func groupOf(value string) string {
	value = strings.Trim(value, `"'`)
	name, _, _ := strings.Cut(value, "@")
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		return name[:i+1]
	}
	return ""
}

// shownTo says how a viewer sees the lines of a machine's logs: staff as they
// came, and anybody else, the machine's owner or an approver, as ownersLine
// has them.
func shownTo(q *request) *logstore.View {
	if q.staff {
		return nil
	}
	return &logstore.View{Line: ownersLine, Hidden: starterNote}
}

// ownersLine is a line as the machine's owner sees it, and false for one that
// only staff see.
func ownersLine(text string) (string, bool) {
	if starterLine.MatchString(text) {
		return "", false
	}
	if startdLine.MatchString(text) {
		text = withoutStartdNames(text)
	}
	return withoutJobOwner(text), true
}

// withoutJobOwner puts someUser in place of each form of jobOwner.
func withoutJobOwner(text string) string {
	if !mayNameOwner(text) {
		return text
	}
	for _, o := range jobOwner {
		text = o.re.ReplaceAllStringFunc(text, func(match string) string { return o.with(o.re.FindStringSubmatch(match)) })
	}
	return text
}

func starterNote(n int64) string {
	if n == 1 {
		return "[1 line of starter logs: visible to staff]"
	}
	return fmt.Sprintf("[%d lines of starter logs: visible to staff]", n)
}

// The lines of HTCondor's daemons, as a Mac's htc-mac follow-logs and a Linux
// execution point's logs program copy them: they start with the file's name,
// or the daemon's. The starters' logs hold jobs' commands and files, and the
// startd's names the users and machines that ran jobs.
var (
	startdLine  = regexp.MustCompile(`^(?:StartLog|startd): `)
	starterLine = regexp.MustCompile(`^(?:[A-Za-z0-9_]+Log\.slot[0-9]+(?:_[0-9]+)?|starter(?: [^\s:]+)?): `)
)

// hiddenText stands for what the startd's lines say of others.
const hiddenText = "[hidden]"

// startdNames are the forms in which the startd's lines name who used the
// machine: HTCondor's addresses, user@domain, job IDs and IP addresses. A
// slot's name, slot1_1@host, is the machine's own.
var startdNames = []struct {
	re   *regexp.Regexp
	with func(m []string) string
}{
	{regexp.MustCompile(`<[^<>\s]*:[0-9]+[^<>\s]*>`), func([]string) string { return hiddenText }},
	{regexp.MustCompile(`\b([A-Za-z0-9._%+-]+)@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*`), func(m []string) string {
		if slotName.MatchString(m[1]) {
			return m[0]
		}
		return hiddenText
	}},
	// A job ID, in brackets as in slot1_1[123.0], after "job" or "job ID is",
	// or in a global job ID: not just any number with a dot, such as Cpus: 1.0
	{regexp.MustCompile(`\[[0-9]+\.[0-9]+\]`), func([]string) string { return "[" + hiddenText + "]" }},
	{regexp.MustCompile(`(?i)(\bjob(?:\s*id)?(?:\s+is)?:?\s+)[0-9]+\.[0-9]+\b`), func(m []string) string { return m[1] + hiddenText }},
	{regexp.MustCompile(`#[0-9]+\.[0-9]+#`), func([]string) string { return "#" + hiddenText + "#" }},
	{regexp.MustCompile(`\b[0-9]{1,3}(?:\.[0-9]{1,3}){3}\b`), func([]string) string { return hiddenText }},
	{regexp.MustCompile(`(?i)\b(?:[0-9a-f]{1,4}:){7}[0-9a-f]{1,4}\b|\b(?:[0-9a-f]{1,4}:)+:(?:[0-9a-f]{1,4}:)*[0-9a-f]{1,4}\b`), func([]string) string { return hiddenText }},
}

var slotName = regexp.MustCompile(`^slot[0-9]+(?:_[0-9]+)?$`)

// withoutStartdNames puts hiddenText in place of each of startdNames.
func withoutStartdNames(text string) string {
	for _, n := range startdNames {
		text = n.re.ReplaceAllStringFunc(text, func(match string) string { return n.with(n.re.FindStringSubmatch(match)) })
	}
	return text
}

// logReader waits for a place among those that read logs, and returns how to
// give it up.
func (s *Server) logReader(ctx context.Context) (func(), error) {
	select {
	case s.reading <- struct{}{}:
		return func() { <-s.reading }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// readLogs reads a page, after waiting for others that read.
func (s *Server) readLogs(ctx context.Context, id string, q logstore.Query) (*logstore.Page, error) {
	done, err := s.logReader(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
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
	done, err := s.logReader(r.Context())
	if err != nil {
		return
	}
	defer done()
	attach(w, "text/plain; charset=utf-8", q.host.ID+"-"+query.Source+"-"+time.Now().UTC().Format("20060102-150405")+".log")
	if err := s.logs.Write(w, q.host.ID, query, func() error { return s.moreTime(w) }); err != nil {
		s.cutOff(r, err)
	}
}
