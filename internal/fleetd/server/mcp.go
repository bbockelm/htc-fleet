package server

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/logstore"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
)

// The tools of mcpPath. Each only reads, and shows what the web interface
// shows the same person: their own machines, or every machine to staff.

const (
	mcpPerMinute   = 120 // calls by one person
	maxMCPBody     = 1 << 20
	mcpListLimit   = 50
	maxMCPList     = 200
	mcpLogTail     = 100
	maxMCPLogTail  = 500
	maxMCPLogLine  = maxMessage
	mcpAuditLimit  = 20
	maxMCPAudit    = 100
	maxMCPEvents   = 20
	maxMCPItems    = 50 // of any other list
	mcpTopMachines = 10
)

// mcpCall is who calls a tool, as the guard found them.
type mcpCall struct {
	q *request
	r *http.Request
}

type mcpCallKey struct{}

func callOf(ctx context.Context) *mcpCall {
	c, _ := ctx.Value(mcpCallKey{}).(*mcpCall)
	return c
}

// serveMCP is the handler of mcpPath.
func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request, q *request) {
	if s.mcp == nil {
		s.apiNotFound(w, r, q)
		return
	}
	s.mcp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), mcpCallKey{}, &mcpCall{q, r})))
}

func (s *Server) mcpHandler() http.Handler {
	person, staff := s.mcpServer(false), s.mcpServer(true)
	return mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		if c := callOf(r.Context()); c != nil && c.q.staff {
			return staff
		}
		return person
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, Logger: s.log, MaxRequestBodyBytes: maxMCPBody,
		// The service is often behind a proxy on the same host; every
		// request carries a token.
		DisableLocalhostProtection: true})
}

// mcpError is an error that a tool's caller may read.
type mcpError struct{ text string }

func (e *mcpError) Error() string { return e.text }

func toolError(text string) error { return &mcpError{text} }

var errNoMachine = toolError("There is no such machine, or it belongs to someone else.")

// tool adds a tool that only reads. A staff tool refuses anybody else, even
// on a server that has it.
func tool[In, Out any](s *Server, srv *mcp.Server, staffOnly bool, t *mcp.Tool, do func(context.Context, *mcpCall, In) (Out, error)) {
	t.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: new(false), OpenWorldHint: new(false)}
	mcp.AddTool(srv, t, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (_ *mcp.CallToolResult, _ Out, err error) {
		var zero Out
		defer func() {
			if p := recover(); p != nil {
				s.log.Error("an MCP tool stopped", "tool", t.Name, "panic", p, "stack", string(debug.Stack()))
				err = errors.New("the service could not answer; try again later")
			}
		}()
		c := callOf(ctx)
		if c == nil {
			return nil, zero, errors.New("not signed in")
		}
		if staffOnly && !c.q.staff {
			return nil, zero, toolError("Only staff can use this tool.")
		}
		out, err := do(ctx, c, in)
		if _, ok := errors.AsType[*mcpError](err); err != nil && !ok {
			s.log.Error("an MCP tool failed", "tool", t.Name, "by", c.q.session.Principal, "error", err)
			return nil, zero, errors.New("the service could not answer; try again later")
		}
		return nil, out, err
	})
}

func (s *Server) mcpServer(staff bool) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "htc-fleet", Title: "HTC Fleet"}, &mcp.ServerOptions{Logger: s.log,
		Instructions: "Reads the machines of an HTC Fleet: those of the signed-in person, or all of them for staff. Nothing here changes anything; " +
			"changes are made in the web interface at " + s.cfg.PublicURL + "."})
	tool(s, srv, false, &mcp.Tool{Name: "whoami", Description: "Who the tools read as, and whether they see every machine (staff) or only that person's."}, s.mcpWhoami)
	tool(s, srv, false, &mcp.Tool{Name: "list_machines", Description: "Lists machines with their state, profile and release. " +
		"Staff see every machine; others see their own. Paged with offset."}, s.mcpListMachines)
	tool(s, srv, false, &mcp.Tool{Name: "get_machine", Description: "One machine in detail: state, components, problems it reports, " +
		"the release its allow settings refuse and why, its agent's update state and recent events."}, s.mcpGetMachine)
	tool(s, srv, false, &mcp.Tool{Name: "machine_logs", Description: "The last lines of one of a machine's logs. " +
		"Lists the machine's logs if source is empty and it has several."}, s.mcpMachineLogs)
	tool(s, srv, false, &mcp.Tool{Name: "machine_audit", Description: "Recent entries of a machine's audit log, newest first: " +
		"what people, the service and the machine did."}, s.mcpMachineAudit)
	if staff {
		tool(s, srv, true, &mcp.Tool{Name: "pending_approvals", Description: "Staff: machines that wait for staff to approve them, " +
			"with the page where staff decide."}, s.mcpPendingApprovals)
		tool(s, srv, true, &mcp.Tool{Name: "update_rollouts", Description: "Staff: how the update of the machines' agent goes, " +
			"whether it was stopped and why, and the machines where it fails."}, s.mcpUpdates)
		tool(s, srv, true, &mcp.Tool{Name: "fleet_activity", Description: "Staff: what the fleet did in the last 24 hours or 7 days: " +
			"time by state, CPU and GPU time, jobs, the busiest machines and fleet-wide events."}, s.mcpFleetActivity)
		tool(s, srv, true, &mcp.Tool{Name: "configuration_status", Description: "Staff: the configuration repository: the commit in force, " +
			"the last check and its error, a refused commit and why, releases, profiles, and machines that refuse their configuration."}, s.mcpConfiguration)
	}
	return srv
}

// mcpNone is the input of a tool that takes none.
type mcpNone struct{}

type mcpWhoamiOut struct {
	Principal string `json:"principal" jsonschema:"the person's identity"`
	Name      string `json:"name"`
	Staff     bool   `json:"staff" jsonschema:"staff see every machine and the staff tools"`
	App       string `json:"app" jsonschema:"the app that reads, by the URL of its metadata"`
	Service   string `json:"service" jsonschema:"the web interface"`
}

func (s *Server) mcpWhoami(_ context.Context, c *mcpCall, _ mcpNone) (mcpWhoamiOut, error) {
	q := c.q
	return mcpWhoamiOut{Principal: q.session.Principal, Name: q.session.Name, Staff: q.staff, App: q.app, Service: s.cfg.PublicURL}, nil
}

type mcpListIn struct {
	State         string `json:"state,omitempty" jsonschema:"only machines in this state: running, updating, offline, awaiting, refused, rolled-back, failed, attention, distress, not-in-pool, paused, suspended, unassigned, new, unknown or revoked"`
	NeedsApproval bool   `json:"needs_approval,omitempty" jsonschema:"only machines that wait for staff to approve them"`
	Owner         string `json:"owner,omitempty" jsonschema:"staff only: machines whose owner's name or identity contains this"`
	Mine          bool   `json:"mine,omitempty" jsonschema:"staff only: their own machines alone"`
	Limit         int    `json:"limit,omitempty" jsonschema:"at most this many, 50 if not given, up to 200"`
	Offset        int    `json:"offset,omitempty" jsonschema:"skip this many, for the next page"`
}

type mcpMachineSummary struct {
	api.MachineSummary
	URL string `json:"url" jsonschema:"the machine's page"`
}

type mcpListOut struct {
	Total      int                 `json:"total" jsonschema:"machines that match"`
	Machines   []mcpMachineSummary `json:"machines"`
	NextOffset int                 `json:"next_offset,omitempty" jsonschema:"offset of the next page, if there is one"`
}

func (s *Server) machineURL(id string) string { return s.cfg.PublicURL + "/machines/" + id }

func (s *Server) mcpListMachines(ctx context.Context, c *mcpCall, in mcpListIn) (mcpListOut, error) {
	q := c.q
	if !q.staff && (in.Owner != "" || in.Mine) {
		return mcpListOut{}, toolError("Only staff can choose whose machines to list; others see their own.")
	}
	limit, err := pageSize(in.Limit, mcpListLimit, maxMCPList)
	if err != nil || in.Offset < 0 {
		return mcpListOut{}, cmp.Or(err, toolError("offset must not be negative"))
	}
	var hosts []*store.Host
	if q.staff && !in.Mine {
		hosts, err = s.store.Hosts(ctx)
	} else {
		hosts, err = s.store.HostsOwnedBy(ctx, q.session.Principal)
	}
	if err != nil {
		return mcpListOut{}, err
	}
	owner := strings.ToLower(in.Owner)
	hosts = slices.DeleteFunc(hosts, func(h *store.Host) bool {
		return in.NeedsApproval && h.State != store.StateAwaiting ||
			owner != "" && !strings.Contains(strings.ToLower(h.Owner), owner) && !strings.Contains(strings.ToLower(h.OwnerName), owner)
	})
	list, err := s.summaries(ctx, q, hosts)
	if err != nil {
		return mcpListOut{}, err
	}
	if in.State != "" {
		list = slices.DeleteFunc(list, func(h webHost) bool { return !strings.EqualFold(h.State.Key, in.State) })
	}
	out := mcpListOut{Total: len(list), Machines: []mcpMachineSummary{}}
	start, end := pageOf(in.Offset, limit, len(list))
	for _, h := range list[start:end] {
		out.Machines = append(out.Machines, mcpMachineSummary{apiSummary(h), s.machineURL(h.ID)})
	}
	if end < len(list) {
		out.NextOffset = end
	}
	return out, nil
}

// pageOf is the slice bounds of the page at offset with limit items in a list
// of n. An offset past the end is an empty page.
func pageOf(offset, limit, n int) (start, end int) {
	start = min(max(offset, 0), n)
	return start, start + min(max(limit, 0), n-start)
}

// pageSize is n, or def if n is 0; at most most.
func pageSize(n, def, most int) (int, error) {
	switch {
	case n == 0:
		return def, nil
	case n < 0 || n > most:
		return 0, toolError("limit must be from 1 to " + strconv.Itoa(most))
	}
	return n, nil
}

type mcpMachineIn struct {
	ID string `json:"id" jsonschema:"the machine's id, as list_machines gives it"`
}

type mcpMachineOut struct {
	api.MachineDetail
	Update webAgent `json:"update" jsonschema:"the machine's agent: its version, whether it is current, the version offered, how it updates and the last error"`
	URL    string   `json:"url" jsonschema:"the machine's page"`
}

// machine is the machine with id if the caller may see it, and the request
// as the web interface would have it for that machine.
func (s *Server) machine(c *mcpCall, id string) (*request, error) {
	if id == "" {
		return nil, toolError("id is required")
	}
	h, err := s.personMachine(c.r, c.q, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errNoMachine
	}
	if err != nil {
		return nil, err
	}
	q := *c.q
	q.host = h
	return &q, nil
}

func (s *Server) mcpGetMachine(ctx context.Context, c *mcpCall, in mcpMachineIn) (mcpMachineOut, error) {
	q, err := s.machine(c, in.ID)
	if err != nil {
		return mcpMachineOut{}, err
	}
	m, err := s.machineInfo(ctx, q)
	if err != nil {
		return mcpMachineOut{}, err
	}
	out := mcpMachineOut{MachineDetail: machineDetail(m), Update: m.Agent, URL: s.machineURL(m.ID)}
	out.Events = out.Events[:min(len(out.Events), maxMCPEvents)]
	return out, nil
}

type mcpLogsIn struct {
	ID       string `json:"id" jsonschema:"the machine's id"`
	Source   string `json:"source,omitempty" jsonschema:"the log, such as a component's name; get_machine lists them"`
	Tail     int    `json:"tail,omitempty" jsonschema:"how many of the last lines, 100 if not given, up to 500"`
	Since    string `json:"since,omitempty" jsonschema:"only lines from this time on, in RFC 3339 form"`
	Contains string `json:"contains,omitempty" jsonschema:"only lines with all of these words"`
	Before   string `json:"before,omitempty" jsonschema:"the older value of a page, for the lines before it"`
}

type mcpLogsOut struct {
	Source  string         `json:"source,omitempty"`
	Sources []string       `json:"sources" jsonschema:"the machine's logs"`
	Lines   []api.LogEntry `json:"lines" jsonschema:"oldest first"`
	Older   string         `json:"older,omitempty" jsonschema:"pass as before for the lines before these"`
}

func (s *Server) mcpMachineLogs(ctx context.Context, c *mcpCall, in mcpLogsIn) (mcpLogsOut, error) {
	q, err := s.machine(c, in.ID)
	if err != nil {
		return mcpLogsOut{}, err
	}
	tail, err := pageSize(in.Tail, mcpLogTail, maxMCPLogTail)
	if err != nil {
		return mcpLogsOut{}, err
	}
	out := mcpLogsOut{Sources: []string{}, Lines: []api.LogEntry{}}
	for _, src := range s.logSources(q, q.host.ID) {
		out.Sources = append(out.Sources, src.Name)
	}
	out.Source = in.Source
	if out.Source == "" && len(out.Sources) == 1 {
		out.Source = out.Sources[0]
	}
	if out.Source == "" {
		if len(out.Sources) == 0 {
			return out, toolError("The machine has sent no logs.")
		}
		return out, toolError("Choose a source: " + strings.Join(out.Sources, ", ") + ".")
	}
	if !logstore.ValidSource(out.Source) || len(in.Contains) > 200 {
		return out, toolError("source or contains is not valid")
	}
	if !mayRead(q, out.Source) {
		return out, toolError(staffOnlyLogs)
	}
	query := logstore.Query{Source: out.Source, Text: in.Contains, Before: in.Before, Limit: tail}
	if in.Since != "" {
		if query.From, err = time.Parse(time.RFC3339, in.Since); err != nil {
			return out, toolError("since must be a time in RFC 3339 form")
		}
	}
	p, err := s.readLogs(ctx, q.host.ID, query)
	if errors.Is(err, logstore.ErrQuery) {
		return out, toolError("before is not a value that a page gave")
	}
	if err != nil {
		return out, err
	}
	page := apiLogPage(p)
	for i := range page.Lines {
		page.Lines[i].Text = truncate(page.Lines[i].Text, maxMCPLogLine)
	}
	out.Lines, out.Older = page.Lines, page.Older
	return out, nil
}

type mcpAuditIn struct {
	ID    string   `json:"id" jsonschema:"the machine's id"`
	Limit int      `json:"limit,omitempty" jsonschema:"at most this many, 20 if not given, up to 100"`
	Page  int      `json:"page,omitempty" jsonschema:"the page, from 1"`
	Event []string `json:"event,omitempty" jsonschema:"only these events, such as fleet.machine.approved"`
}

type mcpAuditEntry struct {
	At      time.Time `json:"at"`
	Source  string    `json:"source" jsonschema:"service or machine"`
	Who     string    `json:"who"`
	Event   string    `json:"event"`
	Action  string    `json:"action,omitempty"`
	Outcome string    `json:"outcome,omitempty"`
	Target  string    `json:"target,omitempty"`
	Detail  string    `json:"detail,omitempty"`
	Problem string    `json:"problem,omitempty" jsonschema:"what is wrong with a machine's record"`
}

type mcpAuditOut struct {
	Total   int             `json:"total" jsonschema:"entries that match, counted up to a limit"`
	Page    int             `json:"page"`
	Entries []mcpAuditEntry `json:"entries"`
}

func (s *Server) mcpMachineAudit(ctx context.Context, c *mcpCall, in mcpAuditIn) (mcpAuditOut, error) {
	q, err := s.machine(c, in.ID)
	if err != nil {
		return mcpAuditOut{}, err
	}
	limit, err := pageSize(in.Limit, mcpAuditLimit, maxMCPAudit)
	if err != nil {
		return mcpAuditOut{}, err
	}
	page := max(in.Page, 1)
	if page > maxAuditPages || len(in.Event) > 50 {
		return mcpAuditOut{}, toolError("page or event is out of range")
	}
	f := store.AuditFilter{HostID: q.host.ID, Events: in.Event, Limit: limit, Offset: (page - 1) * limit}
	log, err := s.store.AuditLog(ctx, f)
	var entries []webAuditEntry
	if err == nil {
		entries, err = s.webEntries(ctx, log, q)
	}
	out := mcpAuditOut{Page: page, Entries: []mcpAuditEntry{}}
	if err == nil {
		out.Total, err = s.store.CountAudit(ctx, f)
	}
	if err != nil {
		return out, err
	}
	for _, e := range entries {
		out.Entries = append(out.Entries, mcpAuditEntry{At: e.At, Source: e.Source, Who: e.Who, Event: e.Event, Action: e.Action,
			Outcome: e.Outcome, Target: e.Target, Detail: truncate(e.Detail, maxMCPLogLine), Problem: e.Problem})
	}
	return out, nil
}

type mcpWaiting struct {
	ID        string     `json:"id"`
	Label     string     `json:"label"`
	Owner     string     `json:"owner"`
	Principal string     `json:"principal"`
	Hostname  string     `json:"hostname"`
	Product   string     `json:"product,omitempty"`
	Arch      string     `json:"arch,omitempty"`
	SourceIP  string     `json:"source_ip"`
	AskedAt   time.Time  `json:"asked_at"`
	FirstSeen *time.Time `json:"first_seen,omitempty" jsonschema:"when the machine's key first asked"`
	URL       string     `json:"url" jsonschema:"the machine's page"`
}

type mcpApprovalsOut struct {
	Total    int          `json:"total"`
	URL      string       `json:"url" jsonschema:"the page where staff approve or refuse them"`
	Machines []mcpWaiting `json:"machines" jsonschema:"at most 50"`
}

func (s *Server) mcpPendingApprovals(ctx context.Context, c *mcpCall, _ mcpNone) (mcpApprovalsOut, error) {
	list, err := s.awaiting(ctx, c.q)
	if err != nil {
		return mcpApprovalsOut{}, err
	}
	out := mcpApprovalsOut{Total: len(list), URL: s.cfg.PublicURL + "/approvals", Machines: []mcpWaiting{}}
	for _, m := range list[:min(len(list), maxMCPItems)] {
		out.Machines = append(out.Machines, mcpWaiting{ID: m.ID, Label: m.Label, Owner: m.Owner, Principal: m.Principal,
			Hostname: m.Machine.Hostname, Product: m.Machine.Product, Arch: m.Machine.Arch, SourceIP: m.SourceIP, AskedAt: m.AskedAt,
			FirstSeen: m.FirstSeen, URL: s.machineURL(m.ID)})
	}
	return out, nil
}

type mcpUpdatesOut struct {
	Version      string      `json:"version,omitempty" jsonschema:"the version of the agent offered"`
	Problem      string      `json:"problem,omitempty" jsonschema:"why there is no update"`
	Offer        bool        `json:"offer" jsonschema:"whether the repository's rules offer it"`
	OnlyProfiles []string    `json:"only_profiles" jsonschema:"the profiles it is offered to, if not all"`
	Spread       string      `json:"spread"`
	StopAfter    int         `json:"stop_after" jsonschema:"failures after which it stops"`
	StoppedAt    *time.Time  `json:"stopped_at" jsonschema:"when it stopped, if it did"`
	Stopped      string      `json:"stopped_reason,omitempty"`
	Current      int         `json:"current" jsonschema:"machines that run it"`
	Behind       int         `json:"behind" jsonschema:"machines that do not"`
	Offered      int         `json:"offered" jsonschema:"of those behind, those offered it"`
	Package      int         `json:"package" jsonschema:"of those behind, those that update with their package manager"`
	Off          int         `json:"off" jsonschema:"of those behind, those whose updates are off"`
	FailingTotal int         `json:"failing_total"`
	Failing      []webImpact `json:"failing" jsonschema:"machines where it fails, at most 50"`
	URL          string      `json:"url"`
}

func (s *Server) mcpUpdates(ctx context.Context, _ *mcpCall, _ mcpNone) (mcpUpdatesOut, error) {
	u, err := s.updateInfo(ctx)
	if err != nil {
		return mcpUpdatesOut{}, err
	}
	return mcpUpdatesOut{Version: u.Version, Problem: u.Problem, Offer: u.Offer, OnlyProfiles: u.OnlyProfiles, Spread: u.Spread,
		StopAfter: u.StopAfter, StoppedAt: u.StoppedAt, Stopped: u.Reason, Current: u.Current, Behind: u.Behind, Offered: u.Offered,
		Package: u.Package, Off: u.Off, FailingTotal: len(u.Failing), Failing: u.Failing[:min(len(u.Failing), maxMCPItems)],
		URL: s.cfg.PublicURL + "/configuration"}, nil
}

type mcpActivityIn struct {
	Period string `json:"period,omitempty" jsonschema:"24h or 7d; 24h if not given"`
	Top    int    `json:"top,omitempty" jsonschema:"how many of the busiest machines, 10 if not given, up to 50"`
}

type mcpActive struct {
	ID     string    `json:"id"`
	Label  string    `json:"label"`
	Owner  string    `json:"owner,omitempty"`
	Now    webNow    `json:"now"`
	Totals webTotals `json:"totals"`
}

type mcpActivityOut struct {
	From         time.Time   `json:"from"`
	To           time.Time   `json:"to"`
	Machines     int         `json:"machines" jsonschema:"machines in the fleet in the period"`
	Totals       webTotals   `json:"totals" jsonschema:"of all machines: seconds by state, CPU core seconds, GPU seconds, jobs done and cut short, bytes"`
	Busiest      []mcpActive `json:"busiest" jsonschema:"by CPU time"`
	Markers      []webMarker `json:"markers" jsonschema:"fleet-wide events: updates, rollbacks and drains, with how many machines; at most 50"`
	MarkersTotal int         `json:"markers_total"`
}

func (s *Server) mcpFleetActivity(ctx context.Context, c *mcpCall, in mcpActivityIn) (mcpActivityOut, error) {
	d, ok := periods[cmp.Or(in.Period, "24h")]
	if !ok {
		return mcpActivityOut{}, toolError("period is 24h or 7d")
	}
	top, err := pageSize(in.Top, mcpTopMachines, maxMCPItems)
	if err != nil {
		return mcpActivityOut{}, err
	}
	to := time.Now()
	from := to.Add(-d)
	hosts, err := s.store.Hosts(ctx)
	var machines []webActivityMachine
	if err == nil {
		machines, err = s.activityOf(ctx, c.q, hosts, from, to)
	}
	var markers []webMarker
	if err == nil {
		markers, err = s.marksOf(ctx, nil, from, to)
	}
	if err != nil {
		return mcpActivityOut{}, err
	}
	out := mcpActivityOut{From: from, To: to, Machines: len(machines), Totals: sumTotals(machines), Busiest: []mcpActive{},
		Markers: markers[:min(len(markers), maxMCPItems)], MarkersTotal: len(markers)}
	slices.SortStableFunc(machines, func(a, b webActivityMachine) int {
		return cmp.Compare(b.Totals.CPUCoreSeconds, a.Totals.CPUCoreSeconds)
	})
	for _, m := range machines[:min(len(machines), top)] {
		out.Busiest = append(out.Busiest, mcpActive{m.ID, m.Label, m.Owner, m.Now, m.Totals})
	}
	return out, nil
}

// sumTotals adds up the machines' totals.
func sumTotals(machines []webActivityMachine) webTotals {
	out := webTotals{States: map[string]int64{}}
	var in, sent int64
	for _, m := range machines {
		t := m.Totals
		for k, v := range t.States {
			out.States[k] += v
		}
		out.CPUCoreSeconds += t.CPUCoreSeconds
		out.GPUSeconds += t.GPUSeconds
		out.JobsDone += t.JobsDone
		out.JobsCut += t.JobsCut
		if t.BytesIn != nil {
			in += *t.BytesIn
		}
		if t.BytesOut != nil {
			sent += *t.BytesOut
		}
	}
	out.BytesIn, out.BytesOut = &in, &sent
	return out
}

type mcpConfigurationOut struct {
	Repository     string       `json:"repository"`
	Branch         string       `json:"branch"`
	CheckedAt      *time.Time   `json:"checked_at" jsonschema:"the last check of the repository"`
	CheckError     string       `json:"check_error,omitempty"`
	RefusedCommit  string       `json:"refused_commit,omitempty"`
	RefusedReason  string       `json:"refused_reason,omitempty"`
	Commit         string       `json:"commit,omitempty" jsonschema:"the commit in force"`
	Since          *time.Time   `json:"since,omitempty"`
	Notes          []string     `json:"notes,omitempty" jsonschema:"what is wrong in the commit in force that does not refuse it"`
	DefaultProfile string       `json:"default_profile"`
	Releases       []webRelease `json:"releases" jsonschema:"at most 50"`
	Profiles       []mcpProfile `json:"profiles" jsonschema:"at most 50"`
	Held           []webImpact  `json:"held" jsonschema:"machines whose allow settings keep a release from them; at most 50"`
	Refusals       []webRefusal `json:"refusals" jsonschema:"machines whose last report refused their configuration; at most 50"`
	Counts         struct {
		Releases int `json:"releases"`
		Profiles int `json:"profiles"`
		Held     int `json:"held"`
		Refusals int `json:"refusals"`
	} `json:"counts"`
	URL string `json:"url"`
}

type mcpProfile struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Release     string `json:"release"`
	Machines    int    `json:"machines"`
	Default     bool   `json:"default,omitempty"`
}

func (s *Server) mcpConfiguration(ctx context.Context, _ *mcpCall, _ mcpNone) (mcpConfigurationOut, error) {
	info, err := s.configuration(ctx)
	if err != nil {
		return mcpConfigurationOut{}, err
	}
	out := mcpConfigurationOut{Repository: info.Repository, Branch: info.Branch, CheckedAt: info.CheckedAt, CheckError: info.CheckError,
		RefusedCommit: info.RefusedCommit, RefusedReason: truncate(info.RefusedReason, maxMCPLogLine), Commit: info.Commit, Since: info.Since, Notes: info.Notes,
		DefaultProfile: info.DefaultProfile, Releases: firstOf(info.Releases), Profiles: []mcpProfile{}, Held: firstOf(info.Held),
		Refusals: firstOf(info.Refusals), URL: s.cfg.PublicURL + "/configuration"}
	for _, p := range firstOf(info.Profiles) {
		out.Profiles = append(out.Profiles, mcpProfile{p.Name, p.Description, p.Release, p.Machines, p.Default})
	}
	out.Counts.Releases, out.Counts.Profiles, out.Counts.Held, out.Counts.Refusals = len(info.Releases), len(info.Profiles), len(info.Held), len(info.Refusals)
	return out, nil
}

// firstOf is at most maxMCPItems of a list, and never nil.
func firstOf[T any](list []T) []T {
	return append([]T{}, list[:min(len(list), maxMCPItems)]...)
}
