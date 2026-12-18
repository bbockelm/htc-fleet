package server

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/bbockelm/htc-fleet/api"
)

// logBuffer keeps what the service logs.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// lines returns the lines that contain all of words.
func (b *logBuffer) lines(words ...string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for line := range strings.Lines(b.buf.String()) {
		found := true
		for _, w := range words {
			found = found && strings.Contains(line, w)
		}
		if found {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return out
}

func withLog(b *logBuffer) func(*fleet) {
	return func(f *fleet) { f.opts.Logger = slog.New(slog.NewTextHandler(b, nil)) }
}

func TestMachineEventsLogged(t *testing.T) {
	var logs logBuffer
	f := newFleet(t, withLog(&logs))
	h := f.joined(f.staff(), "one")
	id := h.Token.HostID
	s, err := h.StatusFor(f.desired(h))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if got := logs.lines("level=INFO", `msg="machine event"`, "host="+id, "label=one", "hostname=one", `event="First report."`); len(got) != 1 {
		t.Errorf("the first report: %q", got)
	}
	s.Refused = "release r 2: this machine's settings do not allow it: main: writing to /run/x is not allowed"
	s.Components[0].State, s.Components[0].Error = "failed", "exit 1"
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`event="Refused its configuration: release r 2`, `event="Component main failed: exit 1"`} {
		if got := logs.lines("level=WARN", `msg="machine event"`, "host="+id, "label=one", want); len(got) != 1 {
			t.Errorf("%s: %q", want, got)
		}
	}
	// The same report again changes nothing.
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if got := logs.lines(`msg="machine event"`, "host="+id); len(got) != 3 {
		t.Errorf("after the same report: %q", got)
	}
}

// A host whose reports flap brings only so many lines to the log.
func TestMachineEventsBounded(t *testing.T) {
	var logs logBuffer
	f := newFleet(t, withLog(&logs))
	h := f.joined(f.staff(), "one")
	s, err := h.StatusFor(f.desired(h))
	if err != nil {
		t.Fatal(err)
	}
	reports := 0
	for i := range 40 {
		s.Refused = ""
		if i%2 == 0 {
			s.Refused = "no"
		}
		if err := h.Report(t.Context(), s); err != nil {
			break // the limit of reports
		}
		reports++
	}
	logged := logs.lines(`msg="machine event"`)
	if reports < 25 || len(logged) > 20 {
		t.Errorf("%d reports, %d lines logged", reports, len(logged))
	}
	// The events are all kept.
	if m := f.staff().machine(h.Token.HostID); len(m.Events) < 25 {
		t.Errorf("%d events kept", len(m.Events))
	}
	f.srv.statusLimit, f.srv.eventLogLimit = newLimiter(30, 30), newLimiter(6, 20)
	s.Refused = "at last"
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if got := logs.lines(`msg="machine event"`, "unlogged_before="); len(got) != 1 {
		t.Errorf("the count of lines left out: %q", got)
	}
}

func TestEventsSayWhatIsBad(t *testing.T) {
	old := &api.Status{Components: []api.ComponentStatus{{Name: "a", State: "running"}}, Machine: api.Machine{Zygote: "v1"}}
	now := &api.Status{Refused: "no", RolledBack: true, OwnerPaused: true, UpdateError: "disk full", Machine: api.Machine{Zygote: "v2"},
		Components: []api.ComponentStatus{{Name: "a", State: "failed"}}}
	bad := map[string]bool{}
	for _, e := range events(old, now) {
		bad[e.Text] = e.Bad
	}
	want := map[string]bool{
		"Refused its configuration: no": true, "Rolled back to the previous release because the new one failed.": true,
		"Paused by the owner.": false, "htc-zygote changed from v1 to v2.": false, "Could not update htc-zygote: disk full": true,
		"Component a failed": true,
	}
	for text, b := range want {
		if got, ok := bad[text]; !ok || got != b {
			t.Errorf("%s: %t, %t", text, got, ok)
		}
	}
	if len(bad) != len(want) {
		t.Errorf("events: %v", bad)
	}
}

// A refusal is tied to the commit that assigned what was refused.
func TestRefusalNamesTheCommit(t *testing.T) {
	var logs logBuffer
	f := newFleet(t, withLog(&logs))
	stan := f.staff()
	h := f.joined(stan, "one")
	id := h.Token.HostID
	first := f.desired(h)
	assigned := f.commit(map[string]any{"releases/2.json": testRelease("2"),
		"profiles/default.json": profile{"release": "r/2", "values": profile{"a": "a1"}, "owner_may_set": []string{"b"}}})
	f.srv.Sync(t.Context())
	d := f.desired(h)
	if d.Generation == first.Generation {
		t.Fatal("the commit changed nothing")
	}
	s, err := h.StatusFor(first)
	if err != nil {
		t.Fatal(err)
	}
	s.Refused = "release r 2: this machine's settings do not allow it: main: writing to /run/x is not allowed"
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if got := logs.lines("level=WARN", `msg="machine event"`, "host="+id, "label=one", "commit="+assigned, `event="Refused its configuration: release r 2`); len(got) != 1 {
		t.Errorf("the refusal: %q", got)
	}
	var c struct {
		Commit   string
		Refusals []webRefusal
	}
	stan.get("/configuration", &c)
	if c.Commit != assigned || len(c.Refusals) != 1 || c.Refusals[0].ID != id || c.Refusals[0].Commit != assigned ||
		!strings.Contains(c.Refusals[0].Reason, "/run/x") {
		t.Errorf("configuration: %+v", c)
	}
	// A later commit that does not change the machine leaves it with the
	// commit that did.
	later := f.commit(map[string]any{"profiles/other.json": profile{"release": "r/1", "values": profile{"a": "a3"}}})
	f.srv.Sync(t.Context())
	if f.desired(h).Generation != d.Generation {
		t.Fatal("the machine changed")
	}
	stan.get("/configuration", &c)
	if c.Commit != later || len(c.Refusals) != 1 || c.Refusals[0].Commit != assigned {
		t.Errorf("after a later commit: %+v", c)
	}
	// Once it accepts, it is no longer listed.
	if s, err = h.StatusFor(d); err != nil {
		t.Fatal(err)
	}
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	stan.get("/configuration", &c)
	if len(c.Refusals) != 0 {
		t.Errorf("after it accepted: %+v", c.Refusals)
	}
	// A rollback is one too.
	s.RolledBack = true
	if err := h.Report(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if got := logs.lines("level=WARN", "commit="+assigned, `event="Rolled back`); len(got) != 1 {
		t.Errorf("the rollback: %q", got)
	}
}
