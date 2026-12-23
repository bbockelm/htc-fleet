package server

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/logstore"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
)

// What a person reads with a tool's token: what the web interface shows them,
// in the stable form of package api.

func apiSummary(h webHost) api.MachineSummary {
	return api.MachineSummary{ID: h.ID, Label: h.Label, Owner: h.Owner, State: api.MachineState(h.State), Hostname: h.Hostname,
		Product: h.Product, Arch: h.Arch, Profile: h.Profile, Release: h.Release, Running: h.Running, Paused: h.Paused,
		SeenAt: h.SeenAt, CreatedAt: h.CreatedAt}
}

// apiMachines lists the person's machines, and every machine for staff.
func (s *Server) apiMachines(w http.ResponseWriter, r *http.Request, q *request) {
	ctx := r.Context()
	var hosts []*store.Host
	var err error
	if q.staff && r.URL.Query().Get("mine") == "" {
		hosts, err = s.store.Hosts(ctx)
	} else {
		hosts, err = s.store.HostsOwnedBy(ctx, q.session.Principal)
	}
	var list []webHost
	if err == nil {
		list, err = s.summaries(ctx, q, hosts)
	}
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	out := api.MachineList{Machines: make([]api.MachineSummary, len(list))}
	for i, h := range list {
		out.Machines[i] = apiSummary(h)
	}
	writeJSON(w, http.StatusOK, out)
}

// apiMachine is one machine, as webMachine shows it.
func (s *Server) apiMachine(w http.ResponseWriter, r *http.Request, q *request) {
	m, err := s.machineInfo(r.Context(), q)
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, machineDetail(m))
}

// machineDetail is a machine in the form of package api.
func machineDetail(m *webMachineInfo) api.MachineDetail {
	out := api.MachineDetail{MachineSummary: apiSummary(m.webHost), OwnerPrincipal: m.Principal, Key: m.Key, Suspended: m.Suspended,
		RevokedAt: m.RevokedAt, Machine: m.Machine, ReportedAt: m.ReportedAt, Components: m.Components, DockerProblem: m.DockerProblem,
		SendProblem: m.SendProblem, IsolationProblem: m.IsolationProblem, InstallProblem: m.InstallProblem, ClockOff: m.ClockOff, SendsLogs: m.SendsLogs, Logs: make([]api.LogSource, len(m.Logs)),
		Events: make([]api.MachineEvent, len(m.Events)), Held: m.Held}
	if hs := m.HostSettings; hs != nil {
		out.AllowLacks = hs.AllowLacks
		for _, o := range hs.Origins {
			out.Settings = append(out.Settings, api.SettingOrigin(o))
		}
	}
	for i, l := range m.Logs {
		out.Logs[i] = api.LogSource(l)
	}
	for i, e := range m.Events {
		out.Events[i] = api.MachineEvent(e)
	}
	return out
}

// toolLogQuery reads the query of the logs' routes, or answers the request.
func toolLogQuery(w http.ResponseWriter, r *http.Request) (logstore.Query, bool) {
	v := r.URL.Query()
	q := logstore.Query{Source: v.Get("source"), Before: v.Get("before"), After: v.Get("after"), Limit: api.LogPageSize}
	var err error
	if q.From, err = queryTime(v, "since"); err != nil {
		apiError(w, http.StatusBadRequest, errInvalidRequest, "since must be a time in RFC 3339 form")
		return q, false
	}
	if t := v.Get("tail"); t != "" {
		n, err := strconv.Atoi(t)
		if err != nil || n < 1 || n > api.MaxLogTail {
			apiError(w, http.StatusBadRequest, errInvalidRequest, "tail must be a number from 1 to "+strconv.Itoa(api.MaxLogTail))
			return q, false
		}
		q.Limit = n
	}
	if !logstore.ValidSource(q.Source) {
		apiError(w, http.StatusBadRequest, errInvalidRequest, "source must name a log of the machine")
		return q, false
	}
	return q, true
}

// apiMachineLogs is lines of a machine's log, as webLogs shows them.
func (s *Server) apiMachineLogs(w http.ResponseWriter, r *http.Request, q *request) {
	query, ok := toolLogQuery(w, r)
	if !ok {
		return
	}
	if !mayRead(q, query.Source) {
		apiError(w, http.StatusForbidden, errStaffOnly, staffOnlyLogs)
		return
	}
	p, err := s.readLogs(r.Context(), q.host.ID, query)
	if errors.Is(err, logstore.ErrQuery) {
		apiError(w, http.StatusBadRequest, errInvalidRequest, "before or after is not a position that a page gave")
		return
	}
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, apiLogPage(p))
}

// apiLogPage is a page of a log in the form of package api.
func apiLogPage(p *logstore.Page) api.LogPage {
	out := api.LogPage{Lines: make([]api.LogEntry, len(p.Entries)), Older: p.Older, Newer: p.Newer, More: p.More}
	for i, e := range p.Entries {
		out.Lines[i] = api.LogEntry{Time: e.Time, Text: e.Text, Missing: e.Missing, Restarted: e.Restarted}
	}
	return out
}

// apiMachineLogDownload is all lines of a log, as webLogDownload gives them.
func (s *Server) apiMachineLogDownload(w http.ResponseWriter, r *http.Request, q *request) {
	query, ok := toolLogQuery(w, r)
	if !ok {
		return
	}
	if !mayRead(q, query.Source) {
		apiError(w, http.StatusForbidden, errStaffOnly, staffOnlyLogs)
		return
	}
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
