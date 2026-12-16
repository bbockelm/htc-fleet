package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/release"
)

// timed is a store whose time the test sets.
type timed struct {
	*Store
	t  *testing.T
	at time.Time
}

func openTimed(t *testing.T) *timed {
	t.Helper()
	x := &timed{t: t, at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	var err error
	if x.Store, err = Open(filepath.Join(t.TempDir(), "x.db"), func() time.Time { return x.at }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = x.Close() })
	return x
}

func (x *timed) host(label string) string {
	x.t.Helper()
	key, err := release.GenerateKey()
	if err != nil {
		x.t.Fatal(err)
	}
	h, err := x.Register(x.t.Context(), Actor{Principal: "stan", Name: "Stan"}, key.PublicKey(), label, "p")
	if err != nil {
		x.t.Fatal(err)
	}
	return h.ID
}

func (x *timed) note(a Actor, e Event, host, detail string) {
	x.t.Helper()
	x.at = x.at.Add(time.Second)
	if err := x.Audit(x.t.Context(), a, e, host, detail, Fields{"N": 1}); err != nil {
		x.t.Fatal(err)
	}
}

func (x *timed) find(f AuditFilter) string {
	x.t.Helper()
	if f.Limit == 0 {
		f.Limit = 1000
	}
	log, err := x.AuditLog(x.t.Context(), f)
	if err != nil {
		x.t.Fatal(err)
	}
	n, err := x.CountAudit(x.t.Context(), f)
	if err != nil || (f.Offset == 0 && f.After == nil && f.Limit == 1000 && n != len(log)) {
		x.t.Errorf("%+v: counted %d of %d (%v)", f, n, len(log), err)
	}
	var out []string
	for _, e := range log {
		out = append(out, e.Detail)
	}
	return strings.Join(out, " ")
}

// records makes the lines of a journal.
func records(t *testing.T, at time.Time, events ...audit.AppEvent) (stream string, lines []string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "J")
	j, err := audit.Open(audit.Options{Path: path, Host: "h", Subsys: "ZYGOTE", Now: func() time.Time { return at }})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Time.IsZero() {
			e.Time = at
		}
		j.RecordApp(t.Context(), e)
	}
	stream = j.Stats().StreamID
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path) //nolint:gosec // in a test's directory
	if err != nil {
		t.Fatal(err)
	}
	return stream, strings.Split(strings.TrimSpace(string(data)), "\n")
}

func asIs(s string, n int) string { return s[:min(len(s), n)] }

var plenty = TrailLimits{PerHost: 1 << 30, Total: 1 << 30}

func event(name, actor, outcome string, at time.Time) audit.AppEvent {
	e := audit.NewAppEvent(name, actor)
	e.Outcome, e.Time, e.Details = outcome, at, map[string]any{"Image": "busybox"}
	return e
}

func TestAuditFilters(t *testing.T) {
	x := openTimed(t)
	one, two := x.host("lab one"), x.host("lab two")
	x.at = x.at.Add(time.Hour)
	start := x.at
	ann, bob := Actor{Principal: "https://idp,ann", Name: "Ann", Peer: "192.0.2.7"}, Actor{Principal: "bob", Name: ""}
	x.note(ann, MachineRenamed, one, "n1")
	x.note(bob, MachineProfile, two, "n2")
	x.note(ann, AccessRefused, two, "n3")
	x.note(Service, CommitAccepted, "", "n4 100%_x")
	stream, lines := records(t, x.at, event("zygote.applied", "agent", "success", x.at), event("zygote.allow.refused", "root", "denied", start.Add(-50*time.Hour)))
	if _, err := x.TakeTrail(t.Context(), one, stream, 1, lines, plenty, asIs); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		f    AuditFilter
		want string
	}{
		{AuditFilter{Source: "service", From: start}, "n4 100%_x n3 n2 n1"},
		{AuditFilter{Source: "service", From: start, Ascending: true}, "n1 n2 n3 n4 100%_x"},
		{AuditFilter{Source: "service", From: start, Limit: 2, Offset: 1}, "n3 n2"},
		{AuditFilter{Source: "service", From: start, Sort: "actor", Ascending: true}, "n3 n1 n2 n4 100%_x"},
		{AuditFilter{Source: "service", From: start, Sort: "event", Ascending: true}, "n3 n4 100%_x n2 n1"},
		{AuditFilter{Source: "service", From: start, Sort: "nonsense'; DROP TABLE audit"}, "n4 100%_x n3 n2 n1"},
		{AuditFilter{Source: "service", From: start, HostID: two}, "n3 n2"},
		{AuditFilter{Source: "service", From: start, Host: "TWO"}, "n3 n2"},
		{AuditFilter{Source: "service", From: start, Host: one}, "n1"},
		{AuditFilter{Source: "service", From: start, Actor: "ann"}, "n3 n1"},
		{AuditFilter{Source: "service", From: start, Events: []string{MachineRenamed.Name, MachineProfile.Name}}, "n2 n1"},
		{AuditFilter{Source: "service", From: start, Text: "ann 192.0.2.7 refused"}, "n3"},
		{AuditFilter{Source: "service", From: start, Text: "100%_"}, "n4 100%_x"},
		{AuditFilter{Source: "service", From: start, Text: "1%x"}, ""},
		{AuditFilter{Source: "service", From: start, Failed: true}, "n3"},
		{AuditFilter{Source: "service", From: start.Add(2 * time.Second), To: start.Add(3 * time.Second)}, "n2"},
		{AuditFilter{Events: []string{"zygote.applied"}}, "Image: busybox"},
		{AuditFilter{Source: "machine", Failed: true}, "Image: busybox"},
		{AuditFilter{Source: "neither"}, ""},
	} {
		if got := x.find(c.f); got != c.want {
			t.Errorf("%+v: %q, want %q", c.f, got, c.want)
		}
	}
	// An actor without a name is not sorted before all others.
	if got := x.find(AuditFilter{Source: "service", From: start, Sort: "host", Ascending: true, HostID: one}); got != "n1" {
		t.Errorf("by host: %q", got)
	}
	names, err := x.MachineEvents(t.Context(), "", 100)
	if err != nil || !slices.Contains(names, "zygote.applied") || !slices.Contains(names, "zygote.allow.refused") || !slices.IsSorted(names) {
		t.Errorf("events = %q %v", names, err)
	}
	if names, err := x.MachineEvents(t.Context(), two, 100); err != nil || len(names) != 0 {
		t.Errorf("events of another = %q %v", names, err)
	}
	// Going on after an entry leaves none out, though many have one time.
	for range 25 {
		if err := x.Audit(t.Context(), Service, TokenMinted, one, "same", nil); err != nil {
			t.Fatal(err)
		}
	}
	all, err := x.AuditLog(t.Context(), AuditFilter{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	var walked []AuditEntry
	f := AuditFilter{Limit: 3}
	for {
		part, err := x.AuditLog(t.Context(), f)
		if err != nil {
			t.Fatal(err)
		}
		walked = append(walked, part...)
		if len(part) < f.Limit {
			break
		}
		f.After = &part[len(part)-1]
	}
	if len(walked) != len(all) {
		t.Fatalf("walked past %d of %d", len(walked), len(all))
	}
	for i := range all {
		if all[i].ID != walked[i].ID || all[i].FromMachine != walked[i].FromMachine {
			t.Fatalf("entry %d differs", i)
		}
	}
}

func TestTrail(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	one, two := x.host("one"), x.host("two")
	events := make([]audit.AppEvent, 6)
	for i := range events {
		events[i] = event("zygote.applied", "agent", "success", x.at.Add(time.Duration(i-10)*time.Hour))
	}
	events[5].Time = x.at.Add(48 * time.Hour) // from a clock that is wrong
	stream, lines := records(t, x.at, events...)
	take := func(host string, first int64, lines []string, lim TrailLimits) *TrailResult {
		t.Helper()
		res, err := x.TakeTrail(ctx, host, stream, first, lines, lim, asIs)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if r := take(one, 1, lines[:3], plenty); r.Next != 4 || r.Kept != 3 {
		t.Fatalf("%+v", r)
	}
	if r := take(one, 1, lines, plenty); r.Next != int64(len(lines))+1 || r.Kept != len(lines)-3 || len(r.Broken) != 0 {
		t.Fatalf("%+v", r)
	}
	log, err := x.AuditLog(ctx, AuditFilter{Source: "machine", Limit: 100})
	if err != nil || len(log) != len(lines) {
		t.Fatalf("%d of %d: %v", len(log), len(lines), err)
	}
	for _, e := range log {
		if e.Raw != lines[e.Seq-1] || e.HostID != one || !e.FromMachine || e.At.After(x.at) || e.Received.IsZero() {
			t.Errorf("%+v", e)
		}
	}
	if late := log[0]; !late.Claimed.Equal(x.at.Add(48*time.Hour)) || !late.At.Equal(x.at) {
		t.Errorf("%+v", late)
	}
	// Another content for a record that is there does not replace it.
	changed := slices.Clone(lines)
	changed[1] = strings.Replace(changed[1], "ZYGOTE", "zygote", 1)
	if changed[1] == lines[1] {
		t.Fatal("nothing was changed")
	}
	if r := take(one, 1, changed, plenty); len(r.Broken) != 1 || r.Kept != 0 {
		t.Errorf("%+v", r)
	}
	// The other machine's trail is its own, even if it claims the same journal.
	if r := take(two, 1, lines[:1], plenty); r.Next != 2 {
		t.Errorf("%+v", r)
	}
	if _, err := x.db.ExecContext(ctx, "UPDATE trail SET raw = 'x'"); err == nil {
		t.Error("a trail can be changed")
	}
	// Revoked machines write no more.
	if err := x.Revoke(ctx, Service, two); err != nil {
		t.Fatal(err)
	}
	if _, err := x.TakeTrail(ctx, two, stream, 2, lines[1:], plenty, asIs); err != ErrRevoked { //nolint:errorlint // returned as it is
		t.Errorf("revoked: %v", err)
	}
}

// What is too old goes, and the count with it. Where the journal is stays
// known.
func TestOldTrail(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	one := x.host("one")
	stream, lines := records(t, x.at, event("zygote.applied", "agent", "success", x.at))
	if _, err := x.TakeTrail(ctx, one, stream, 1, lines, plenty, asIs); err != nil {
		t.Fatal(err)
	}
	x.at = x.at.Add(time.Hour)
	if err := x.Prune(ctx, Lifetimes{Trail: time.Minute, RoutineAudit: time.Hour, Approval: time.Hour}); err != nil {
		t.Fatal(err)
	}
	var rows, used int64
	if err := x.db.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM trail), (SELECT SUM(bytes) FROM trail_usage)").Scan(&rows, &used); err != nil || rows != 0 || used != 0 {
		t.Errorf("%d rows, %d bytes, %v", rows, used, err)
	}
	if r, err := x.TakeTrail(ctx, one, stream, 1, lines, plenty, asIs); err != nil || r.Kept != 0 || r.Next != int64(len(lines))+1 {
		t.Errorf("after removing: %+v %v", r, err)
	}
}

// One machine's records go before those of others.
func TestTrailLimits(t *testing.T) {
	x := openTimed(t)
	lim := TrailLimits{PerHost: 60_000, Total: 100_000}
	usage := func() (total int64, hosts map[string]int) {
		t.Helper()
		if err := x.db.QueryRowContext(t.Context(), "SELECT SUM("+rowSizeSQL+") FROM trail").Scan(&total); err != nil {
			t.Fatal(err)
		}
		var counted int64
		if err := x.db.QueryRowContext(t.Context(), "SELECT SUM(bytes) FROM trail_usage").Scan(&counted); err != nil || counted != total {
			t.Errorf("%d bytes, counted %d, %v", total, counted, err)
		}
		hosts = map[string]int{}
		log, err := x.AuditLog(t.Context(), AuditFilter{Source: "machine", Limit: 10_000})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range log {
			hosts[e.HostID]++
		}
		return total, hosts
	}
	fill := func(host string, n int) *TrailResult {
		t.Helper()
		events := make([]audit.AppEvent, n)
		for i := range events {
			events[i] = event("zygote.applied", "agent", "success", x.at)
		}
		stream, lines := records(t, x.at, events...)
		r, err := x.TakeTrail(t.Context(), host, stream, 1, lines, lim, asIs)
		if err != nil || r.Next != int64(len(lines))+1 {
			t.Fatalf("%+v %v", r, err)
		}
		return r
	}
	small, a, b := x.host("small"), x.host("a"), x.host("b")
	fill(small, 5)
	_, before := usage()
	if r := fill(a, 200); len(r.Trimmed) != 1 || r.Trimmed[0] != a {
		t.Errorf("trimmed %v", r.Trimmed)
	}
	if total, _ := usage(); total > lim.PerHost+5*1000 {
		t.Errorf("%d bytes", total)
	}
	if r := fill(b, 200); !slices.Contains(r.Trimmed, b) || slices.Contains(r.Trimmed, small) {
		t.Errorf("trimmed %v", r.Trimmed)
	}
	total, hosts := usage()
	if total > lim.Total || hosts[small] != before[small] || hosts[a] == 0 || hosts[b] == 0 {
		t.Errorf("%d bytes, %v", total, hosts)
	}
}

// A database from before is brought up to date, and keeps its audit log.
func TestFirstVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := connect(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	sqlText, err := os.ReadFile("testdata/first-version.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{string(sqlText), "INSERT INTO audit (at, actor, actor_name, action, host_id, detail) VALUES (1000, 'ann', 'Ann', 'revoked the machine', 'h-1', 'why')"} {
		if _, err := old.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second time there is nothing to do
		s, err := Open(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		log, err := s.AuditLog(t.Context(), AuditFilter{Limit: 10})
		if err != nil || len(log) != 1 || log[0].Action != "revoked the machine" || log[0].Outcome != Success {
			t.Errorf("%+v %v", log, err)
		}
		if _, err := s.db.ExecContext(t.Context(), "DELETE FROM audit"); err == nil {
			t.Error("an old entry can be deleted")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// Only routine entries are ever deleted, and not before the journal has them.
func TestRoutineEntriesEnd(t *testing.T) {
	x := openTimed(t)
	x.note(Service, SignedIn, "", "first")
	x.note(Service, CommitAccepted, "", "change")
	x.note(Service, SignedIn, "", "second")
	log, err := x.Unjournaled(t.Context(), 0, 10)
	if err != nil || len(log) != 3 {
		t.Fatalf("%+v %v", log, err)
	}
	prune := func() {
		t.Helper()
		if err := x.Prune(t.Context(), Lifetimes{RoutineAudit: time.Hour}); err != nil {
			t.Fatal(err)
		}
	}
	x.at = x.at.Add(2 * time.Hour)
	prune()
	if got := x.find(AuditFilter{}); got != "second change first" {
		t.Errorf("%q", got)
	}
	if err := x.SetJournaled(t.Context(), Journaled{Entry: log[1].ID, Stream: "s", Seq: 2}); err != nil {
		t.Fatal(err)
	}
	prune()
	if got := x.find(AuditFilter{}); got != "second change" {
		t.Errorf("%q", got)
	}
}

// A change that fails leaves no entry, and one that panics no lock.
func TestChangeThatFails(t *testing.T) {
	x := openTimed(t)
	if err := x.SetLabel(t.Context(), Service, "h-none", "x"); err == nil {
		t.Error("renamed a machine that is not there")
	}
	func() {
		defer func() { _ = recover() }()
		_ = x.tx(t.Context(), func(tx *sql.Tx) error {
			if err := x.audit(t.Context(), tx, Service, MachineRenamed, "", "x", nil); err != nil {
				t.Error(err)
			}
			panic("x")
		})
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if n, err := x.CountUnjournaled(ctx, 0); err != nil || n != 0 {
		t.Errorf("%d %v", n, err)
	}
	x.note(Service, MachineRenamed, "", "works")
}

func TestEventsAreDistinct(t *testing.T) {
	seen := map[string]bool{}
	for _, e := range Events {
		if seen[e.Name] || !strings.HasPrefix(e.Name, "fleet.") || e.Text == "" || !slices.Contains([]string{Success, Failure, Denied}, e.Outcome) {
			t.Errorf("%+v", e)
		}
		seen[e.Name] = true
	}
}

func TestEnrollmentIsRecorded(t *testing.T) {
	x := openTimed(t)
	ctx := t.Context()
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	lim := EnrollLimits{CodeLifetime: time.Minute, ApprovalLifetime: time.Hour, MaxPerSource: 5, MaxTotal: 5, PollSeconds: 5}
	e, device, err := x.Enroll(ctx, key.PublicKey(), api.Machine{Hostname: "spark"}, "192.0.2.1", "192.0.2.1", lim)
	if err != nil {
		t.Fatal(err)
	}
	h, err := x.Claim(ctx, Actor{Principal: "p"}, e.UserCode, "l", "p", true, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := x.IssueAccess(ctx, h.ID, "192.0.2.1", time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := x.Seen(ctx, h, "192.0.2.1"); err != nil {
			t.Fatal(err)
		}
	}
	log, err := x.Unjournaled(ctx, 0, 10)
	var names []string
	for _, v := range log {
		names = append(names, v.Event)
		if len(v.Fields) > 0 && !json.Valid(v.Fields) {
			t.Errorf("%s", v.Fields)
		}
		for _, secret := range []string{device, e.UserCode} {
			if strings.Contains(fmt.Sprintf("%+v %s", v, v.Fields), secret) {
				t.Errorf("%s has a code", v.Event)
			}
		}
	}
	if err != nil || !slices.Equal(names, []string{"fleet.enrollment.started", "fleet.machine.authorized", "fleet.enrollment.finished"}) {
		t.Errorf("%q %v", names, err)
	}
}
