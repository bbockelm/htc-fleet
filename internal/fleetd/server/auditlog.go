package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
)

type webAuditEntry struct {
	ID     string    `json:"id"`
	Source string    `json:"source"` // "service" or "machine"
	At     time.Time `json:"at"`
	Who    string    `json:"who"`
	// Principal identifies who it was, if that is more than Who.
	Principal string `json:"principal,omitempty"`
	// WhoPerson is the person, for an entry of the service's own.
	WhoPerson *webPerson      `json:"who_person,omitempty"`
	Address   string          `json:"address,omitempty"`
	Event     string          `json:"event"`
	Action    string          `json:"action,omitempty"`
	Outcome   string          `json:"outcome,omitempty"`
	Host      string          `json:"host,omitempty"`
	Label     string          `json:"label,omitempty"` // the machine's name
	Target    string          `json:"target,omitempty"`
	Detail    string          `json:"detail,omitempty"`
	Fields    json.RawMessage `json:"fields,omitempty"`

	// For a machine's record.
	Stream  string     `json:"stream,omitempty"`
	Seq     int64      `json:"seq,omitempty"`
	Claimed *time.Time `json:"claimed,omitempty"` // the machine's time, if it cannot be right
	// Received is when the record came, if that was long after the time it
	// gives.
	Received *time.Time `json:"received,omitempty"`
	Problem  string     `json:"problem,omitempty"`
	Record   string     `json:"record,omitempty"`
}

func webEntry(e *store.AuditEntry) webAuditEntry {
	out := webAuditEntry{ID: "s" + strconv.FormatInt(e.ID, 10), Source: "service", At: e.At, Who: display(e.Actor.Name, e.Actor.Principal),
		Principal: e.Actor.Principal, Address: e.Actor.Peer, Event: e.Event, Action: e.Action, Outcome: e.Outcome, Host: e.HostID,
		Target: e.Target, Detail: e.Detail, Fields: e.Fields}
	if out.Principal == out.Who {
		out.Principal = ""
	}
	if e.FromMachine {
		out.ID, out.Source = "m"+strconv.FormatInt(e.ID, 10), "machine"
		out.Stream, out.Seq, out.Problem, out.Record = e.Stream, e.Seq, e.Problem, e.Raw
		if !e.Claimed.IsZero() && !e.Claimed.Equal(e.At) {
			out.Claimed = &e.Claimed
		}
		if e.Received.Sub(e.At) > lateAfter {
			out.Received = &e.Received
		}
	}
	return out
}

// lateAfter is how old a record may be when it comes before that is shown.
const lateAfter = 10 * time.Minute

// webAuditKind is an event to filter by.
type webAuditKind struct {
	Name string `json:"name"`
	Text string `json:"text,omitempty"`
}

type webAuditPage struct {
	Entries []webAuditEntry `json:"entries"`
	// Total is how many match, and All how many there are without a filter.
	// Both stop at Most.
	Total int `json:"total"`
	All   int `json:"all"`
	Most  int `json:"most"`
	Page  int `json:"page"`
	Size  int `json:"size"` // of a page

	Events        []webAuditKind `json:"events"`
	MachineEvents []string       `json:"machine_events"`
	// Behind is how many entries the journal lacks because of Problem.
	Behind  int    `json:"behind,omitempty"`
	Problem string `json:"problem,omitempty"`
}

const (
	auditPage        = 50
	maxAuditPages    = 20_000
	maxMachineEvents = 200
)

var errFilter = errors.New("the filter cannot be used")

// auditFilter reads a filter from a query. With a host, only what is about
// that one is seen.
func auditFilter(q url.Values, hostID string) (store.AuditFilter, int, error) {
	f := store.AuditFilter{HostID: hostID, Source: q.Get("source"), Host: q.Get("machine"), Actor: q.Get("actor"), Text: q.Get("q"),
		Events: q["event"], Failed: q.Get("failed") != "", Sort: q.Get("sort"), Ascending: q.Get("order") == "asc", Limit: auditPage}
	if len(f.Text) > 200 || len(f.Host) > 200 || len(f.Actor) > 200 || len(f.Events) > 50 {
		return f, 0, errFilter
	}
	var err error
	if f.From, err = queryTime(q, "from"); err != nil {
		return f, 0, err
	}
	if f.To, err = queryTime(q, "to"); err != nil {
		return f, 0, err
	}
	page := 1
	if v := q.Get("page"); v != "" {
		if page, err = strconv.Atoi(v); err != nil || page < 1 || page > maxAuditPages {
			return f, 0, errFilter
		}
	}
	f.Offset = (page - 1) * auditPage
	return f, page, nil
}

func queryTime(q url.Values, name string) (time.Time, error) {
	v := q.Get(name)
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return t, errFilter
	}
	return t, nil
}

func badFilter(w http.ResponseWriter) {
	webError(w, http.StatusBadRequest, "bad_filter", "This view cannot be shown. Clear the filters and try again.")
}

// scope is the machine that a request is about, or "" for all.
func (q *request) scope() string {
	if q.host == nil {
		return ""
	}
	return q.host.ID
}

// webAudit shows the audit log: the service's entries and what machines sent.
func (s *Server) webAudit(w http.ResponseWriter, r *http.Request, q *request) {
	f, page, err := auditFilter(r.URL.Query(), q.scope())
	if err != nil {
		badFilter(w)
		return
	}
	out, err := s.auditPage(r.Context(), f, q)
	if err != nil {
		s.webFail(w, r, err)
		return
	}
	out.Page = page
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) auditPage(ctx context.Context, f store.AuditFilter, q *request) (*webAuditPage, error) {
	out := &webAuditPage{Size: auditPage, Most: store.MaxAuditCount, MachineEvents: []string{}}
	for _, e := range store.Events {
		out.Events = append(out.Events, webAuditKind{e.Name, e.Text})
	}
	log, err := s.store.AuditLog(ctx, f)
	if err == nil {
		out.Entries, err = s.webEntries(ctx, log, q)
	}
	if err == nil {
		out.Total, err = s.store.CountAudit(ctx, f)
	}
	if err == nil {
		out.All, err = s.store.CountAudit(ctx, store.AuditFilter{HostID: f.HostID})
	}
	var names []string
	if err == nil {
		names, err = s.store.MachineEvents(ctx, f.HostID, maxMachineEvents)
		out.MachineEvents = append(out.MachineEvents, names...)
	}
	if err == nil && f.HostID == "" {
		out.Behind, out.Problem, err = s.journal.state(ctx)
	}
	return out, err
}

// webEntries is the log as a person may see it, with the machines' names.
// Only staff see where others were and what identifies them.
func (s *Server) webEntries(ctx context.Context, log []store.AuditEntry, q *request) ([]webAuditEntry, error) {
	out := make([]webAuditEntry, len(log))
	var ids, principals []string
	for i := range log {
		if log[i].HostID != "" {
			ids = append(ids, log[i].HostID)
		}
		if !log[i].FromMachine {
			principals = append(principals, log[i].Actor.Principal)
		}
	}
	labels, err := s.store.Labels(ctx, ids)
	if err != nil {
		return nil, err
	}
	who, err := s.people(ctx, principals...)
	if err != nil {
		return nil, err
	}
	for i := range log {
		out[i] = webEntry(&log[i])
		out[i].Label = labels[log[i].HostID]
		if log[i].FromMachine {
			continue
		}
		// Those who signed in, not the service or a machine.
		if a := log[i].Actor; who[a.Principal] != nil {
			p := who.show(q, a.Principal, a.Name)
			out[i].WhoPerson = &p
		}
		if !q.staff {
			out[i].Principal, out[i].Address = "", ""
		}
	}
	return out, nil
}

const (
	exportBatch = 1000
	maxExports  = 4 // at a time
)

// webAuditExport writes everything that a filter admits, newest first, as
// lines of JSON.
func (s *Server) webAuditExport(w http.ResponseWriter, r *http.Request, q *request) {
	f, _, err := auditFilter(r.URL.Query(), q.scope())
	if err != nil {
		badFilter(w)
		return
	}
	select {
	case s.exporting <- struct{}{}:
		defer func() { <-s.exporting }()
	default:
		webError(w, http.StatusTooManyRequests, "busy", "Others are downloading the audit log. Try again in a minute.")
		return
	}
	f.Sort, f.Ascending, f.Offset, f.Limit = "", false, 0, exportBatch
	ctx := r.Context()
	started := false
	enc := json.NewEncoder(w)
	for {
		log, err := s.store.AuditLog(ctx, f)
		var lines []webAuditEntry
		if err == nil {
			lines, err = s.webEntries(ctx, log, q)
		}
		if err != nil {
			if !started {
				s.webFail(w, r, err)
				return
			}
			s.cutOff(r, err)
		}
		if !started {
			started = true
			attach(w, "application/jsonl", "audit-"+time.Now().UTC().Format("20060102-150405")+".jsonl")
		}
		if err := s.moreTime(w); err != nil {
			s.cutOff(r, err)
		}
		for i := range lines {
			if enc.Encode(&lines[i]) != nil {
				return // the browser is gone
			}
		}
		if len(log) < exportBatch {
			return
		}
		f.After = &log[len(log)-1]
	}
}

// attach makes the response a download. name is made by the service.
func attach(w http.ResponseWriter, contentType, name string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
}

// moreTime extends the time limit of a long download, as long as it moves.
func (s *Server) moreTime(w http.ResponseWriter) error {
	err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(s.writeTimeout))
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

// cutOff ends a download that cannot be completed in a way that the browser
// notices.
func (s *Server) cutOff(r *http.Request, err error) {
	if r.Context().Err() == nil {
		s.log.Error("a download was cut off", "path", r.URL.Path, "err", err)
	}
	panic(http.ErrAbortHandler)
}
