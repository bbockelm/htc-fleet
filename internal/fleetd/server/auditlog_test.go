package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetclient"
	"github.com/bbockelm/htc-fleet/internal/fleetd/logstore"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
)

func (p *browser) auditPage(path string, q url.Values) *webAuditPage {
	p.f.t.Helper()
	var out webAuditPage
	p.get(path+"?"+q.Encode(), &out)
	return &out
}

// trailOf is an audit journal with n records about a host.
func trailOf(t *testing.T, n int) *testhost.Trail {
	t.Helper()
	tr, err := testhost.OpenTrail(t.TempDir(), "h")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	for i := range n {
		tr.Record("zygote.applied", "agent", fmt.Sprintf("g%d", i), "success", map[string]any{"N": i})
	}
	return tr
}

func batch(t *testing.T, tr *testhost.Trail, first int64, limit int) api.AuditBatch {
	t.Helper()
	b, err := tr.Batch(t.Context(), first, limit)
	if err != nil {
		t.Fatal(err)
	}
	return *b
}

func TestMachinesTrail(t *testing.T) {
	f := newFleet(t)
	olive, stan := f.owner(), f.staff()
	h, other := f.joined(olive, "one"), f.joined(olive, "two")
	ctx := t.Context()
	tr := trailOf(t, 10)
	if err := tr.Push(ctx, h); err != nil {
		t.Fatal(err)
	}
	all := batch(t, tr, 1, 100)
	n := int64(len(all.Lines))
	// A repeat changes nothing, and a question gets an answer.
	for _, b := range []api.AuditBatch{all, {StreamID: all.StreamID, First: 1}} {
		if next, err := h.SendAudit(ctx, b); err != nil || next != n+1 {
			t.Errorf("next = %d, %v, want %d", next, err, n+1)
		}
	}
	one := "/machines/" + h.Token.HostID + "/audit"
	p := olive.auditPage(one, url.Values{"source": {"machine"}})
	if p.Total != int(n) || len(p.Entries) != int(n) {
		t.Fatalf("%d entries of %d, want %d", len(p.Entries), p.Total, n)
	}
	for _, e := range p.Entries {
		if e.Source != "machine" || e.Record != all.Lines[e.Seq-1] || e.Problem != "" || e.Stream != all.StreamID || e.Label != "one" {
			t.Errorf("%+v", e)
		}
	}
	if p := olive.auditPage("/machines/"+other.Token.HostID+"/audit", url.Values{"source": {"machine"}}); p.Total != 0 {
		t.Errorf("the other machine has %d records", p.Total)
	}

	// Records go missing, and one is changed.
	for i := range 6 {
		tr.Record("zygote.later", "agent", fmt.Sprint(i), "success", nil)
	}
	rest := batch(t, tr, n+1, 100)
	gap := api.AuditBatch{StreamID: rest.StreamID, First: rest.First + 2, Lines: slices.Clone(rest.Lines[2:])}
	gap.Lines[2] = strings.Replace(gap.Lines[2], "agent", "nobody", 1)
	for _, want := range []int64{n + 1, n + 1 + int64(len(rest.Lines))} {
		if next, err := h.SendAudit(ctx, gap); err != nil || next != want {
			t.Errorf("next = %d, %v, want %d", next, err, want)
		}
	}
	p = stan.auditPage("/audit", url.Values{"machine": {"one"}, "failed": {"1"}})
	var problems []string
	for _, e := range p.Entries {
		if e.Source == "machine" {
			problems = append(problems, e.Problem)
		} else if e.Event != "fleet.trail.broken" || e.Host != h.Token.HostID {
			t.Errorf("%+v", e)
		}
	}
	if len(problems) != 2 || len(p.Entries) != 3 || !strings.Contains(strings.Join(problems, " "), fmt.Sprintf("Missing before this: records %d to %d.", n+1, n+2)) {
		t.Errorf("%d entries, problems %q", len(p.Entries), problems)
	}
}

// What a machine writes is shown as text that cannot disguise anything.
func TestMachinesTrailIsCleaned(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.joined(olive, "one")
	tr := trailOf(t, 0)
	tr.Record("zygote.\U0000202eevil", "stan\x1b[2J", "t\x07", "success\U0000200b", map[string]any{"A": "x\x1b]0;t\x07 <script>" + strings.Repeat("y", 10_000)})
	if err := tr.Push(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	p := olive.auditPage("/machines/"+h.Token.HostID+"/audit", url.Values{"source": {"machine"}, "q": {"script"}})
	if len(p.Entries) != 1 {
		t.Fatalf("%d entries", len(p.Entries))
	}
	e := p.Entries[0]
	for _, v := range []string{e.Event, e.Who, e.Target, e.Outcome, e.Detail} {
		if strings.ContainsAny(v, "\x1b\x07\U0000202e\U0000200b") || len(v) > 3000 {
			t.Errorf("%q", v)
		}
	}
	if e.Who == "stan" && e.Source != "machine" {
		t.Error("it passes for the service's own")
	}
}

func TestBadBatches(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	ctx := t.Context()
	for _, b := range []api.AuditBatch{
		{StreamID: "", First: 1, Lines: []string{"x"}}, {StreamID: strings.Repeat("s", 129), First: 1, Lines: []string{"x"}},
		{StreamID: "a\x1b", First: 1, Lines: []string{"x"}}, {StreamID: "s", First: 0, Lines: []string{"x"}},
		{StreamID: "s", First: 1, Lines: []string{""}}, {StreamID: "s", First: 1, Lines: []string{"a\nb"}},
	} {
		_, err := h.SendAudit(ctx, b)
		wantCode(t, err, 400, errInvalidRequest)
	}
	line := []api.LogLine{{Text: "x"}}
	for _, b := range []api.LogBatch{
		{StreamID: "s", Source: "../x", First: 1, Lines: line}, {StreamID: "s", Source: "", First: 1, Lines: line},
		{StreamID: "", Source: "a", First: 1, Lines: line}, {StreamID: "s", Source: "a", First: -1, Lines: line},
	} {
		_, err := h.SendLogs(ctx, b)
		wantCode(t, err, 400, errInvalidRequest)
	}
	_, err := h.SendLogs(ctx, api.LogBatch{StreamID: "s", Source: "a", First: 1, Lines: []api.LogLine{{Text: strings.Repeat("x", api.MaxBatchBytes)}}})
	wantCode(t, err, 413, errInvalidRequest)
	many := `{"stream_id":"s","source":"a","first":1,"lines":[{}` + strings.Repeat(",{}", maxLogLines) + "]}"
	if status, _ := f.raw(h, api.LogPath, many); status != 400 {
		t.Errorf("too many lines: %d", status)
	}
}

// raw posts a body as a host.
func (f *fleet) raw(h *testhost.Host, path, body string) (int, http.Header) {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), http.MethodPost, f.url+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+h.Token.AccessToken)
	resp, err := f.client().Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode, resp.Header
}

// A machine that sends more than its share waits, and the others do not.
func TestShares(t *testing.T) { synctest.Test(t, testShares) }

func testShares(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h, other := f.joined(olive, "one"), f.joined(olive, "two")
	f.srv.logsIntake = newIntake(f.srv.intakes, 60_000, 100_000)
	send := func(h *testhost.Host, first int64) error {
		_, err := h.SendLogs(t.Context(), api.LogBatch{StreamID: "s", Source: "a", First: first, Lines: []api.LogLine{{Text: strings.Repeat("x", 80_000)}}})
		return err
	}
	if err := errors.Join(send(h, 1), send(h, 2)); err != nil {
		t.Fatal(err)
	}
	wantCode(t, send(h, 3), 429, errSlowDown)
	if err := send(other, 1); err != nil {
		t.Errorf("another machine: %v", err)
	}
	status, header := f.raw(h, api.LogPath, `{"stream_id":"s","source":"a","first":3}`)
	var wait int
	if _, err := fmt.Sscan(header.Get("Retry-After"), &wait); err != nil || status != 429 || wait < 30 || wait > 90 {
		t.Errorf("%d, Retry-After %q", status, header.Get("Retry-After"))
	}
	pass(time.Duration(wait) * time.Second)
	if err := send(h, 3); err != nil {
		t.Errorf("after waiting: %v", err)
	}
	// One batch at a time from each, and not more than so many in all.
	in := newIntake(make(chan struct{}, 2), 1000, 1000)
	end, wait1 := in.begin("a")
	if _, wait2 := in.begin("a"); wait1 != 0 || wait2 == 0 {
		t.Errorf("waits: %v %v", wait1, wait2)
	}
	if _, w := in.begin("b"); w != 0 {
		t.Errorf("another waits %v", w)
	}
	if _, w := in.begin("c"); w == 0 {
		t.Error("a third was let in")
	}
	end()
	if _, w := in.begin("a"); w != 0 {
		t.Errorf("waits %v after the end", w)
	}
}

func logsPath(h *testhost.Host, q url.Values) string {
	return "/machines/" + h.Token.HostID + "/logs?" + q.Encode()
}

func (p *browser) logs(h *testhost.Host, q url.Values) *webLogPage {
	p.f.t.Helper()
	var out webLogPage
	p.get(logsPath(h, q), &out)
	return &out
}

func TestLogs(t *testing.T) { synctest.Test(t, testLogs) }

func testLogs(t *testing.T) {
	waiting := make(chan struct{}, 10)
	f := newFleet(t, func(f *fleet) { f.hook = func() { waiting <- struct{}{} } })
	olive, stan := f.owner(), f.staff()
	h := f.joined(olive, "one")
	l := testhost.NewLog("worker")
	for i := range 3 {
		l.Add(time.Now(), fmt.Sprintf("\x1b[31mline %d\x1b[0m <b>", i))
	}
	if err := l.Push(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	l.Drop(4)
	l.Add(time.Now(), "after the gap")
	if err := l.Push(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	q := url.Values{"source": {"worker"}}
	p := olive.logs(h, q)
	if len(p.Lines) != 5 || p.Lines[0].Text != "line 0 <b>" || p.Lines[3].Missing != 4 || p.Lines[4].Text != "after the gap" || p.Older != "" {
		t.Fatalf("%+v", p)
	}
	if p := stan.logs(h, url.Values{"source": {"worker"}, "q": {"LINE 1"}}); len(p.Lines) != 1 {
		t.Errorf("a search found %+v", p.Lines)
	}
	m := stan.machine(h.Token.HostID)
	if len(m.Logs) != 1 || m.Logs[0].Name != "worker" || m.Logs[0].Bytes == 0 || m.Logs[0].Last == nil {
		t.Errorf("%+v", m.Logs)
	}

	// Following: the answer comes with the next line.
	q.Set("after", p.Newer)
	q.Set("wait", "1")
	got := make(chan *webLogPage, 1)
	go func() {
		var out webLogPage
		olive.get(logsPath(h, q), &out)
		got <- &out
	}()
	<-waiting
	l.Add(time.Now(), "news")
	if err := l.Push(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	if p := <-got; len(p.Lines) != 1 || p.Lines[0].Text != "news" {
		t.Errorf("%+v", p)
	}

	status, text := olive.request("GET", webPrefix+"/machines/"+h.Token.HostID+"/logs/download?source=worker", nil)
	if status != 200 || strings.Count(text, "\n") != 6 || !strings.Contains(text, "--- 4 lines are missing here ---") || strings.Contains(text, "\x1b") {
		t.Errorf("%d %q", status, text)
	}
	for _, bad := range []url.Values{{}, {"source": {"../../x"}}, {"source": {"a"}, "from": {"yesterday"}}, {"source": {"worker"}, "after": {"x"}},
		{"source": {"a"}, "q": {strings.Repeat("x", 201)}}} {
		olive.expect(400, "GET", logsPath(h, bad), nil, nil)
	}
	if p := olive.logs(h, url.Values{"source": {"nothing"}}); len(p.Lines) != 0 {
		t.Errorf("%+v", p)
	}
}

// A host whose owner turned the logs off says so.
func TestLogsOff(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.joined(olive, "one")
	if m := olive.machine(h.Token.HostID); m.SendsLogs != nil {
		t.Error("it says something before the first report")
	}
	for _, sends := range []bool{false, true} {
		h.SendsLogs = sends
		s, err := h.StatusFor(f.desired(h))
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Report(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		if m := olive.machine(h.Token.HostID); m.SendsLogs == nil || *m.SendsLogs != sends {
			t.Errorf("sends_logs = %v, want %v", m.SendsLogs, sends)
		}
	}
}

func TestRefusalsAreRecorded(t *testing.T) { synctest.Test(t, testRefusalsAreRecorded) }

func testRefusalsAreRecorded(t *testing.T) {
	f := newFleet(t)
	olive, otto, stan := f.owner(), f.signIn("otto"), f.staff()
	h := f.joined(olive, "one")
	id := h.Token.HostID
	stranger := f.newHost("stranger")
	want := func(event, reason, host, who string) {
		t.Helper()
		pass(time.Second)
		for _, e := range f.audit(store.AuditFilter{Events: []string{event}}) {
			var fields map[string]any
			if err := json.Unmarshal(e.Fields, &fields); err != nil {
				t.Fatal(err)
			}
			if fields["Reason"] == reason && e.HostID == host && strings.HasSuffix(e.Actor.Principal, who) && e.Actor.Peer == "127.0.0.1" && e.Outcome == store.Denied {
				return
			}
		}
		t.Errorf("no %s for %s by %s", event, reason, who)
	}
	otto.expect(403, "GET", "/fleet", nil, nil)
	want("fleet.access.refused", "staff_only", "", ",otto")
	otto.expect(404, "GET", "/machines/"+id, nil, nil)
	want("fleet.access.refused", "not_owner", id, ",otto")
	olive.expect(403, "POST", "/machines/"+id+"/values", map[string]any{"changes": map[string]any{"a": "x"}}, nil)
	want("fleet.access.refused", "staff_only", id, ",olive")
	forged := *olive
	forged.csrf = "x"
	forged.expect(403, "POST", "/logout", map[string]any{}, nil)
	want("fleet.access.refused", "bad_origin", "", ",olive")
	wantCode(t, stranger.Login(t.Context()), 401, errInvalidClient)
	want("fleet.assertion.refused", errInvalidClient, "", "unknown")
	good := h.Key
	h.Key = stranger.Key
	claims := h.Claims()
	h.Key = good
	claims["sub"], claims["iss"] = api.KeyThumbprint(h.Public()), api.KeyThumbprint(h.Public())
	form := h.ClientForm()
	form.Set("client_assertion", stranger.Sign(map[string]any{"alg": api.AssertionAlg}, claims))
	wantCode(t, h.PostToken(t.Context(), form), 401, errInvalidClient)
	want("fleet.assertion.refused", errInvalidClient, id, "unknown")
	resp, err := f.httpDo("GET", "/login/callback?state=x&code=y", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	want("fleet.session.refused", "expired", "", "unknown")
	stan.post("/machines/"+id+"/revoke", map[string]any{})
	for range 5 {
		_, err := h.Desired(t.Context(), "", 0)
		wantCode(t, err, 403, api.ErrHostRevoked)
	}
	want("fleet.access.refused", "revoked", id, "machine:"+id)
	if n := len(f.audit(store.AuditFilter{Events: []string{"fleet.access.refused"}, Actor: "machine:"})); n != 1 {
		t.Errorf("a revoked machine is recorded %d times", n)
	}
	// Owners see that it happened, and not from where.
	p := olive.auditPage("/machines/"+id+"/audit", url.Values{"event": {"fleet.access.refused"}, "actor": {"otto"}})
	if len(p.Entries) != 1 || p.Entries[0].Address != "" || p.Entries[0].Principal != "" || p.Entries[0].Who != "otto" {
		t.Errorf("%+v", p.Entries)
	}
}

// Many refusals do not fill the log. What was left out is counted.
func TestRefusalsAreLimited(t *testing.T) {
	f := newFleet(t)
	otto := f.signIn("otto")
	for range 60 {
		otto.expect(403, "GET", "/fleet", nil, nil)
	}
	kept := len(f.audit(store.AuditFilter{Events: []string{"fleet.access.refused"}}))
	if kept < refusalsBurst || kept > refusalsBurst+5 {
		t.Errorf("%d are in the log", kept)
	}
	if err := f.srv.pruneOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if log := f.audit(store.AuditFilter{Events: []string{"fleet.audit.omitted"}}); len(log) != 1 || log[0].Detail != fmt.Sprintf("%d of them.", 60-kept) {
		t.Errorf("%+v", log)
	}
}

func TestAuditPagesAndExport(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	for i := range 2*exportBatch + 100 {
		if err := f.srv.store.Audit(t.Context(), store.Service, store.UpdateOffered, "", fmt.Sprintf("number %d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	h := f.joined(f.owner(), "one")
	if err := trailOf(t, 3).Push(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	total := 2*exportBatch + 100
	q := url.Values{"event": {"fleet.update.offered"}, "page": {"3"}}
	p := stan.auditPage("/audit", q)
	if p.Total != total || p.All <= total || len(p.Entries) != p.Size || p.Entries[0].Detail != fmt.Sprintf("number %d", total-1-2*p.Size) {
		t.Errorf("%d of %d, %d entries, first %q", p.Total, p.All, len(p.Entries), p.Entries[0].Detail)
	}
	if !slices.Contains(p.MachineEvents, "zygote.applied") || len(p.Events) != len(store.Events) {
		t.Errorf("%q, %d", p.MachineEvents, len(p.Events))
	}
	status, text := stan.request("GET", webPrefix+"/audit/export", nil)
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if status != 200 || len(lines) != p.All {
		t.Fatalf("%d, %d lines of %d", status, len(lines), p.All)
	}
	seen := map[string]bool{}
	for _, l := range lines {
		var e webAuditEntry
		if err := json.Unmarshal([]byte(l), &e); err != nil || seen[e.ID] {
			t.Fatalf("%q: %v, or twice", l, err)
		}
		seen[e.ID] = true
	}
	for _, bad := range []string{"page=0", "page=x", "from=x", "to=2020", "q=" + strings.Repeat("x", 201)} {
		stan.expect(400, "GET", "/audit?"+bad, nil, nil)
	}
}

func TestLogLimitsAreConfigured(t *testing.T) {
	f := newFleet(t, func(f *fleet) { f.cfg.Logs.PerMachineMB, f.cfg.Logs.TotalMB = 1, 1 })
	olive := f.owner()
	h := f.joined(olive, "one")
	text := strings.Repeat("x", logstore.MaxLine-100)
	for i := range 40 {
		lines := make([]api.LogLine, 10)
		for j := range lines {
			lines[j] = api.LogLine{Time: time.Now(), Text: text}
		}
		if _, err := h.SendLogs(t.Context(), api.LogBatch{StreamID: "s", Source: "a", First: int64(i*10 + 1), Lines: lines}); err != nil {
			t.Fatal(err)
		}
	}
	if m := olive.machine(h.Token.HostID); m.Logs[0].Bytes > 1<<20 || m.Logs[0].Bytes < 1<<19 {
		t.Errorf("%d bytes are kept", m.Logs[0].Bytes)
	}
}

// The machine's owner does not see who ran a job there; staff do.
func TestLogsNameNoJobOwner(t *testing.T) {
	f := newFleet(t)
	olive, stan := f.owner(), f.staff()
	h := f.joined(olive, "one")
	lines := map[string]string{
		"slot1_1: Remote owner is alice@chtc.wisc.edu":                                              "slot1_1: Remote owner is a user",
		"slot1_1: Finished releasing claim <1.2.3.4:9618>#1#1#... (owner: 'o'brien@chtc.wisc.edu')": "slot1_1: Finished releasing claim <1.2.3.4:9618>#1#1#... (owner: 'a user')",
		"Unable to docker rmi htcondor.org/alice_at_chtc.wisc.edu/chtc-job/alpine-3":                "Unable to docker rmi htcondor.org/a-user/chtc-job/alpine-3",
		`Owner = "alice"`: `Owner = "a user"`,
		`time=2026-12-19T10:00:00Z level=INFO msg="job started" job=27.0 user=alice@chtc.wisc.edu slot=1`: `time=2026-12-19T10:00:00Z level=INFO msg="job started" job=27.0 user="a user" slot=1`,
		`RemoteUser = "alice \"al\" smith@chtc.wisc.edu"; AcctGroupUser='alice'`:                          `RemoteUser = "a user"; AcctGroupUser="a user"`,
		"requirements: (TARGET.Owner == \"alice\")":                                                       "requirements: (TARGET.Owner == \"a user\")",
		"OwnerIdleSeconds = 70 from /home/alice/x":                                                        "OwnerIdleSeconds = 70 from /home/alice/x",
	}
	l := testhost.NewLog("startd")
	var sent []string
	for line := range lines {
		sent = append(sent, line)
		l.Add(time.Now(), line)
	}
	if err := l.Push(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	q := url.Values{"source": {"startd"}}
	for _, p := range []*browser{olive, stan} {
		got := p.logs(h, q)
		if len(got.Lines) != len(sent) {
			t.Fatalf("%+v", got)
		}
		for i, line := range got.Lines {
			want := lines[sent[i]]
			if p == stan {
				want = sent[i]
			}
			if line.Text != want {
				t.Errorf("staff %v: %q, not %q", p == stan, line.Text, want)
			}
		}
	}
	if p := olive.logs(h, url.Values{"source": {"startd"}, "q": {"brien"}}); len(p.Lines) != 0 {
		t.Errorf("the owner's search found %+v", p.Lines)
	}
	if p := stan.logs(h, url.Values{"source": {"startd"}, "q": {"brien"}}); len(p.Lines) != 1 {
		t.Errorf("staff's search found %+v", p.Lines)
	}
	for _, p := range []*browser{olive, stan} {
		status, text := p.request("GET", webPrefix+"/machines/"+h.Token.HostID+"/logs/download?source=startd", nil)
		if named := strings.Contains(text, "o'brien") || strings.Contains(text, "alice@"); status != 200 || named != (p == stan) {
			t.Errorf("staff %v: %d %q", p == stan, status, text)
		}
	}
	// And so through the API, for tools
	for _, p := range []*browser{olive, stan} {
		r := f.reader(p)
		got, err := r.Logs(t.Context(), h.Token.HostID, fleetclient.LogQuery{Source: "startd"})
		if err != nil || len(got.Lines) != len(sent) {
			t.Fatalf("%v %+v", err, got)
		}
		var text strings.Builder
		if err := r.Download(t.Context(), h.Token.HostID, fleetclient.LogQuery{Source: "startd"}, &text); err != nil {
			t.Fatal(err)
		}
		for i, line := range got.Lines {
			if want := map[bool]string{false: lines[sent[i]], true: sent[i]}[p == stan]; line.Text != want {
				t.Errorf("staff %v through the API: %q, not %q", p == stan, line.Text, want)
			}
		}
		if named := strings.Contains(text.String(), "o'brien"); named != (p == stan) {
			t.Errorf("staff %v, the API's download: %q", p == stan, text.String())
		}
	}
}
