package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleettest"
)

// sentLogs returns what the service has of a source, one line in each.
func (w *world) sentLogs(source string) []string {
	var out []string
	for _, l := range w.fleet.Received().Logs[source] {
		out = append(out, l.Text)
	}
	return out
}

// allSent checks that the service has the whole audit trail.
func (w *world) allSent() {
	w.t.Helper()
	want := len(w.journal()) // which has it written
	time.Sleep(5 * time.Second)
	have, zygote := w.fleet.Received().Audit, 0
	for _, line := range have {
		if strings.Contains(line, `"app.zygote.`) {
			zygote++
		}
	}
	if zygote != want || want == 0 {
		w.t.Errorf("the service has %d of %d events", zygote, want)
	}
}

func lines(prefix string, from, to int) (out []string) {
	for i := from; i <= to; i++ {
		out = append(out, prefix+strconv.Itoa(i))
	}
	return out
}

func TestSends(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.docker.readTime = time.Second
		running(w)
		w.docker.say("ep", "hello")
		w.docker.say("vpn", strings.Repeat("é", 5000))
		time.Sleep(10 * time.Second)
		if got := w.sentLogs("ep"); !slices.Equal(got, []string{"hello"}) {
			t.Errorf("the service has %q", got)
		}
		if got := w.sentLogs("vpn"); len(got) != 1 || got[0] != strings.Repeat("é", 4096) {
			t.Errorf("the service has %d lines", len(got))
		}
		if got := strings.Join(w.sentLogs("agent"), "\n"); !strings.Contains(got, `msg=starting component=ep`) {
			t.Errorf("the agent's log is %s", got)
		}
		if st := w.fleet.Status(); !st.SendsLogs {
			t.Error("the status does not say that logs are sent")
		}
		w.allSent()
		w.docker.say("ep", "goodbye")
		w.end()
		// An orderly stop sends the rest.
		w.allSent()
		w.recorded("component.stopped ep", "agent.stopped")
		if got := w.sentLogs("ep"); !slices.Equal(got, []string{"hello", "goodbye"}) {
			t.Errorf("the service has %q", got)
		}
		if got := w.sentLogs("agent"); !strings.Contains(strings.Join(got, "\n"), "stopping component=ep") {
			t.Errorf("the agent's log ends with %q", got[len(got)-1])
		}
	})
}

func TestSendAcrossRestarts(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		n := 0
		w.fleet.Trouble(func(string) fleettest.Trouble {
			if n++; n%3 == 0 {
				return fleettest.Trouble{Status: 500, Keep: true}
			}
			return fleettest.Trouble{}
		})
		for i := 1; i <= 40; i++ {
			w.docker.say("ep", "line "+strconv.Itoa(i))
			time.Sleep(time.Duration(i%7) * time.Second)
			switch i {
			case 10, 25:
				w.kill()
				w.docker.say("ep", "line "+strconv.Itoa(i)+"b")
				w.start(0)
			case 18:
				w.want(sample("2"))
				w.until("version 2", time.Hour, func() bool { return w.runs("ep", "2") })
			}
		}
		w.fleet.Trouble(nil)
		time.Sleep(10 * time.Minute)
		want := slices.Concat(lines("line ", 1, 10), []string{"line 10b"}, lines("line ", 11, 25), []string{"line 25b"}, lines("line ", 26, 40))
		if got := w.sentLogs("ep"); !slices.Equal(got, want) {
			t.Errorf("the service has %q", got)
		}
		got := w.fleet.Received()
		if got.Gaps["ep"] != 0 || got.Streams["ep"] != 1 || got.Gaps["agent"] != 0 || got.Streams["agent"] != 1 {
			t.Errorf("gaps %v, streams %v", got.Gaps, got.Streams)
		}
		w.allSent()
		w.notRecorded("audit.lost", "logs.lost")
	})
}

func (w *world) size(dir string) (size int64) {
	w.t.Helper()
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		size += info.Size()
		return err
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return size
}

func TestSendFullBuffer(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.cfg.LogBufferMB = 4
		running(w)
		const total = 1000
		for i := range total {
			if i == 10 {
				time.Sleep(time.Minute)
				w.setOffline(true)
			}
			w.docker.say("ep", fmt.Sprintf("%d %s", i, strings.Repeat("x", 8000)))
			time.Sleep(time.Second)
		}
		if size := w.size(logsDir(w.cfg)); size > 4<<20+64<<10 || size < 3<<20 {
			t.Errorf("the logs take %d bytes", size)
		}
		w.setOffline(false)
		time.Sleep(90 * time.Minute)
		got := w.fleet.Received()
		sent := got.Logs["ep"]
		if len(sent) == 0 || !strings.HasPrefix(sent[len(sent)-1].Text, strconv.Itoa(total-1)+" ") {
			t.Fatalf("the service has %d lines, and not the last", len(sent))
		}
		if len(sent)+int(got.Gaps["ep"]) != total || got.Gaps["ep"] == 0 {
			t.Errorf("%d lines came, and %d are missing", len(sent), got.Gaps["ep"])
		}
		var lost int64
		for _, line := range got.Audit {
			if _, n, ok := strings.Cut(line, "Details = [Lines = "); ok {
				var lines int64
				if _, err := fmt.Sscan(strings.TrimRight(strings.Fields(n)[0], "];"), &lines); err != nil {
					t.Error(err)
				}
				lost += lines
			}
		}
		if lost != got.Gaps["ep"] {
			t.Errorf("%d lines are recorded as lost, and %d are missing", lost, got.Gaps["ep"])
		}
		if size := w.size(logsDir(w.cfg)); size > 400<<10 {
			t.Errorf("the logs still take %d bytes", size)
		}
		if got.Largest < api.MaxBatchBytes/16 {
			t.Errorf("the largest batch had %d bytes", got.Largest)
		}
		w.allSent()
		w.recorded("logs.lost ep no room")
		w.notRecorded("logs.lost agent", "audit.lost")
	})
}

func TestSendFlood(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		const total = 20000
		for i := range total {
			w.docker.say("ep", fmt.Sprintf("%d %s", i, strings.Repeat("x", 200)))
		}
		w.docker.say("vpn", "still here")
		time.Sleep(time.Minute)
		w.docker.say("ep", "calm")
		time.Sleep(time.Minute)
		if got := w.sentLogs("vpn"); !slices.Equal(got, []string{"still here"}) {
			t.Errorf("the other component's log is %q", got)
		}
		got := w.sentLogs("ep")
		i := slices.IndexFunc(got, func(s string) bool { return strings.HasPrefix(s, "[htc-zygote: ") })
		if i != len(got)-2 || got[len(got)-1] != "calm" {
			t.Fatalf("the log ends with %q", got[max(0, len(got)-3):])
		}
		var dropped int
		if _, err := fmt.Sscanf(got[i], "[htc-zygote: %d lines were dropped", &dropped); err != nil || dropped+i != total {
			t.Errorf("%d lines came, then %q", i, got[i])
		}
		if i*200 > logBurst || i*300 < logBurst/2 {
			t.Errorf("%d lines came", i)
		}
		w.recorded("logs.lost ep there were too many")
	})
}

func TestSendTrouble(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		time.Sleep(time.Minute)
		// batches returns how many the service was sent in that time.
		batches := func(d time.Duration) int {
			before := w.fleet.Received().Batches
			time.Sleep(d)
			return w.fleet.Received().Batches - before
		}
		answer := func(status int, after string) {
			w.fleet.Trouble(func(string) fleettest.Trouble { return fleettest.Trouble{Status: status, RetryAfter: after} })
		}
		check := func(what string, n, least, most int) {
			t.Helper()
			if n < least || n > most {
				t.Errorf("%s: %d batches", what, n)
			}
		}
		check("nothing to send", batches(time.Hour), 0, 2) // the agent's own log
		answer(http.StatusTooManyRequests, "900")
		w.docker.say("ep", "one")
		check("429", batches(14*time.Minute), 1, 1)
		answer(http.StatusServiceUnavailable, time.Now().Add(30*time.Minute).UTC().Format(http.TimeFormat))
		check("503", batches(25*time.Minute), 1, 1)
		answer(http.StatusTooManyRequests, "1000000000")
		check("far too long", batches(3*time.Hour), 2, 4)
		w.fleet.Trouble(nil)
		time.Sleep(2 * time.Hour)
		if got := w.sentLogs("ep"); !slices.Equal(got, []string{"one"}) {
			t.Errorf("the service has %q", got)
		}
		answer(http.StatusBadRequest, "")
		w.docker.say("ep", "two")
		check("400", batches(time.Hour), 5, 20)
		answer(http.StatusNotFound, "")
		time.Sleep(time.Hour)
		check("404", batches(10*time.Hour), 9, 22)
		// The audit trail does not wait for the logs, nor they for it.
		w.fleet.Trouble(func(path string) fleettest.Trouble {
			if path == api.AuditPath {
				return fleettest.Trouble{Status: http.StatusNotFound}
			}
			return fleettest.Trouble{}
		})
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Hour)
		if got := w.sentLogs("ep"); !slices.Equal(got, []string{"one", "two"}) {
			t.Errorf("the service has %q", got)
		}
		var plain, small bool
		w.fleet.Trouble(func(string) fleettest.Trouble {
			switch {
			case !plain:
				plain = true
				return fleettest.Trouble{Status: http.StatusUnsupportedMediaType}
			case !small:
				small = true
				return fleettest.Trouble{Status: http.StatusRequestEntityTooLarge}
			}
			return fleettest.Trouble{}
		})
		time.Sleep(2 * time.Hour)
		w.allSent()
	})
}

// While the service restarts, the proxy in front of it answers 404 for a few
// seconds. What waits goes soon after, not an hour later; a 404 of the service
// itself still holds it for an hour.
func TestSendThroughARestart(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		time.Sleep(time.Minute)
		w.fleet.Proxy("default backend - 404")
		w.docker.say("ep", "during")
		time.Sleep(10 * time.Second)
		w.fleet.Proxy("")
		w.until("the line", 10*time.Minute, func() bool { return slices.Equal(w.sentLogs("ep"), []string{"during"}) })
		if _, _, p := w.agent.sender.state(); p != "" {
			t.Errorf("the problem is %q", p)
		}
	})
}

func TestSendHoldsOnlyForTheService(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		least time.Duration
		most  time.Duration
	}{
		{"the service has no such thing", &apiError{status: http.StatusNotFound, ErrorResponse: api.ErrorResponse{Error: "not_found"}}, time.Hour, time.Hour},
		{"a proxy's page", &apiError{status: http.StatusNotFound}, 0, 2 * time.Second},
		{"a proxy's page, often", &apiError{status: http.StatusNotFound}, 0, 5 * time.Minute},
	} {
		s := &sender{audit: lane{limit: maxBatch}, logs: lane{limit: maxBatch}, acts: lane{limit: maxBatch}}
		if tc.name == "a proxy's page, often" {
			for range 30 {
				s.failed(&s.logs, tc.err)
			}
		}
		before := time.Now()
		if !s.failed(&s.logs, tc.err) {
			t.Errorf("%s: tried again at once", tc.name)
		}
		if d := s.logs.hold.Sub(before); d < tc.least || d > tc.most+time.Second {
			t.Errorf("%s: held for %v", tc.name, d)
		}
		if asked := !s.logs.asked.IsZero(); asked != (tc.least == time.Hour) {
			t.Errorf("%s: asked until %v", tc.name, s.logs.asked)
		}
	}
}

// Only the service's own 404 says that it has no such thing.
func TestNotTaken(t *testing.T) {
	theService := &apiError{status: http.StatusNotFound, ErrorResponse: api.ErrorResponse{Error: "not_found", Description: "there is nothing here"}}
	aProxy := &apiError{status: http.StatusNotFound}
	for _, tc := range []struct {
		err                 error
		notTaken, isPassing bool
	}{
		{theService, true, false},
		{fmt.Errorf("sending: %w", theService), true, false},
		{aProxy, false, true},
		{&apiError{status: http.StatusBadRequest, ErrorResponse: api.ErrorResponse{Error: "invalid_request"}}, false, false},
		{&apiError{status: http.StatusBadGateway}, false, true},
		{errors.New("cannot reach https://fleet.test: connection refused"), false, true},
	} {
		if notTaken(tc.err) != tc.notTaken {
			t.Errorf("%v: notTaken is %v", tc.err, !tc.notTaken)
		}
		if passing(tc.err) != tc.isPassing {
			t.Errorf("%v: passing is %v", tc.err, !tc.isPassing)
		}
	}
}

func TestSendGathers(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		time.Sleep(10 * time.Minute)
		before := w.fleet.Received().Batches
		for i := range 60 {
			w.docker.say("ep", strconv.Itoa(i))
			time.Sleep(time.Second)
		}
		if n := w.fleet.Received().Batches - before; n < 10 || n > 13 {
			t.Errorf("60 lines in %d batches", n)
		}
	})
}

func TestSendsAuditFirst(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		time.Sleep(10 * time.Minute)
		w.setOffline(true)
		w.docker.say("ep", "one")
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		var paths []string
		w.fleet.Trouble(func(path string) fleettest.Trouble {
			paths = append(paths, path)
			return fleettest.Trouble{}
		})
		w.setOffline(false)
		time.Sleep(time.Hour)
		w.fleet.Trouble(nil) // nobody writes to paths any more
		if i := slices.Index(paths, api.LogPath); i < 1 || paths[0] != api.AuditPath {
			t.Errorf("sent to %v", paths)
		}
	})
}

func TestSendHangs(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.mu.Lock()
		w.hangs = true
		w.mu.Unlock()
		w.docker.say("ep", "one")
		time.Sleep(time.Minute)
		w.want(sample("2"))
		w.until("version 2", time.Minute, func() bool { return w.runs("ep", "2") })
		began := time.Now()
		w.end()
		if took := time.Since(began); took > lastSend+time.Second {
			t.Errorf("the stop took %s", took)
		}
		w.recorded("component.stopped ep the agent is stopping")
	})
}

// An orderly stop sends what is left even if the last tries failed, so the
// service hears that the agent stopped: here the service is back a moment
// before the stop, as after a reboot while it was down. A wait that the
// service asked for still holds.
func TestSendAtStopAfterFailures(t *testing.T) {
	for _, asked := range []bool{false, true} {
		t.Run(fmt.Sprintf("asked=%v", asked), func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				running(w)
				time.Sleep(10 * time.Minute)
				if asked {
					w.fleet.Trouble(func(string) fleettest.Trouble {
						return fleettest.Trouble{Status: http.StatusServiceUnavailable, RetryAfter: "3600"}
					})
				} else {
					w.setOffline(true)
				}
				if err := w.agent.setPaused(true, "uid:1000"); err != nil {
					t.Fatal(err)
				}
				// Every try fails, and the next waits longer.
				time.Sleep(10 * time.Minute)
				w.fleet.Trouble(nil)
				w.setOffline(false)
				w.end()
				sent := w.fleet.Received().Audit
				last := sent[len(sent)-1]
				if stopped := strings.Contains(last, `"app.`+auditAgentStopped+`"`); stopped == asked {
					t.Errorf("the last record that the service has: %s", last)
				}
			})
		})
	}
}

func TestSendForgetful(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		for _, text := range lines("", 1, 9) {
			w.docker.say("ep", text)
		}
		time.Sleep(time.Minute)
		w.fleet.Forget(4)
		w.docker.say("ep", "10")
		if err := w.agent.setPaused(false, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		w.allSent()
		want := append(lines("", 1, 9), lines("", 4, 10)...)
		got := w.sentLogs("ep")
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("the service has had %q", got)
		}
		w.notRecorded("audit.lost")
	})
}

func TestSendRevoked(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		time.Sleep(time.Minute)
		w.docker.say("ep", "before")
		w.fleet.Revoke(true)
		w.until("the end", 10*time.Minute, func() bool { return len(w.docker.containers) == 0 })
		batches := w.fleet.Received().Batches
		time.Sleep(48 * time.Hour)
		if n := w.fleet.Received().Batches; n != batches {
			t.Errorf("%d batches after the revocation", n-batches)
		}
		w.end()
		w.start(0)
		w.recorded("host.revoked", "component.stopped ep the service has removed", "agent.stopped")
		w.fleet.Revoke(false)
		w.until("return", 20*time.Minute, func() bool { return w.runs("ep", "1") })
		time.Sleep(time.Minute)
		w.allSent()
		w.recorded("host.revoked", "agent.stopped", "host.enrolled")
		if got := w.sentLogs("ep"); !slices.Equal(got, []string{"before"}) {
			t.Errorf("the service has %q", got)
		}
	})
}

func TestSendHidesSecrets(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		n := 0
		w.fleet.PoolTokens(func() *api.PoolToken {
			n++
			return &api.PoolToken{Token: "pool-secret-" + strconv.Itoa(n), Expires: time.Now().Add(time.Hour)}
		})
		r := sample("1")
		r.Components[1].TokenFile = "/run/token/pool"
		w.want(r)
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") })
		w.docker.say("ep", "my token is pool-secret-1!")
		time.Sleep(40 * time.Minute) // there is a new one
		w.docker.say("ep", "was pool-secret-1, is pool-secret-2")
		w.agent.fleet.mu.Lock()
		access := w.agent.fleet.token
		w.agent.fleet.mu.Unlock()
		w.docker.say("ep", "and the other "+access)
		w.agent.trail.component(auditComponentAltered, &box{name: "ep"}, "it said "+access)
		time.Sleep(time.Minute)
		if got := w.sentLogs("ep"); !slices.Equal(got, []string{"my token is [removed]!", "was [removed], is [removed]", "and the other [removed]"}) {
			t.Errorf("the service has %q", got)
		}
		w.recorded("token.obtained sha256:", "token.obtained sha256:", "component.altered ep it said [removed]")
		w.end()
		for _, dir := range []string{logsDir(w.cfg), auditDir(w.cfg)} {
			err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				data, err := os.ReadFile(path) //nolint:gosec // ours
				if strings.Contains(string(data), "pool-secret") || strings.Contains(string(data), access) {
					t.Errorf("%s has a secret", path)
				}
				return err
			})
			if err != nil {
				t.Error(err)
			}
		}
	})
}

func TestSendLogsOff(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.docker.say("ep", "one")
		time.Sleep(time.Minute)
		w.end()
		before := w.fleet.Received()
		off := false
		w.cfg.SendLogs = &off
		w.start(0)
		w.until("start", 10*time.Minute, func() bool { return w.runs("ep", "1") })
		w.docker.say("ep", "private")
		time.Sleep(time.Hour)
		if now := w.fleet.Received(); len(now.Logs["ep"]) != 1 || len(now.Logs["agent"]) != len(before.Logs["agent"]) {
			t.Errorf("logs were sent: %v", now.Logs)
		}
		if _, err := os.Stat(logsDir(w.cfg)); !os.IsNotExist(err) {
			t.Errorf("logs are kept: %v", err)
		}
		if w.fleet.Status().SendsLogs {
			t.Error("the status says that logs are sent")
		}
		w.end()
		w.allSent()
		on := true
		w.cfg.SendLogs = &on
		w.start(0)
		w.until("start", 10*time.Minute, func() bool { return w.runs("ep", "1") })
		w.docker.say("ep", "two")
		time.Sleep(time.Minute)
		if got := w.sentLogs("ep"); !slices.Equal(got, []string{"one", "two"}) {
			t.Errorf("the service has %q", got)
		}
	})
}

func TestGate(t *testing.T) {
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	var g gate
	for g.pass(at, 1000) {
	}
	at = at.Add(-24 * time.Hour)
	g.pass(at, 1000)
	if at = at.Add(time.Minute); !g.pass(at, 1000) {
		t.Error("the gate stays shut")
	}
	// Somebody who always writes too much is not let in for a line at a time.
	turns, open := 0, true
	for range 60 * 100 {
		at = at.Add(10 * time.Millisecond)
		if now := g.pass(at, 1000); now != open {
			open = now
			turns++
		}
	}
	if turns < 3 || turns > 8 {
		t.Errorf("the gate moved %d times in a minute", turns)
	}
}

// spoolTest writes to a spool, a line a second.
type spoolTest struct {
	*testing.T
	cfg *Config
	at  time.Time
}

func newSpoolTest(t *testing.T) *spoolTest {
	return &spoolTest{T: t, cfg: &Config{stateDir: t.TempDir(), LogBufferMB: 4}, at: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (t *spoolTest) open() *spool {
	t.Helper()
	s, err := openSpool(t.cfg, func(string, int64) { t.Error("lines were dropped") })
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (t *spoolTest) add(s *spool, texts ...string) {
	t.Helper()
	for _, text := range texts {
		t.at = t.at.Add(time.Second)
		if err := s.add("ep", storedLine{Container: "c1", Time: t.at, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
}

func (t *spoolTest) batch(s *spool) *api.LogBatch {
	t.Helper()
	b, _, err := s.batch("ep", maxBatch, &secrets{})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSpool(tt *testing.T) {
	t := newSpoolTest(tt)
	s := t.open()
	if got := s.resume("ep", "c1"); !got.Equal(s.since) {
		t.Errorf("would read from %s", got)
	}
	t.add(s, "1", "2", "3")
	// The power fails in the middle of a line.
	file := s.sources["ep"].segments[0].path
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // ours
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"c":"c1","t":"2026-`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	s = t.open()
	if got := s.resume("ep", "c1"); !got.Equal(t.at.Add(1)) {
		t.Errorf("would read from %s", got)
	}
	t.add(s, "4")
	hidden := &secrets{}
	hidden.add("password")
	t.add(s, "a password that was not known then")
	b, _, err := s.batch("ep", maxBatch, hidden)
	if err != nil || len(b.Lines) != 5 || b.Lines[4].Text != "a [removed] that was not known then" {
		t.Errorf("batch %+v, %v", b, err)
	}
	if small, more, err := s.batch("ep", 60, hidden); err != nil || !more || len(small.Lines) != 1 {
		t.Errorf("batch %+v, %t, %v", small, more, err)
	}
	if b = t.batch(s); b.First != 1 || len(b.Lines) != 5 || b.Lines[3].Text != "4" {
		t.Errorf("batch %+v", b)
	}
	if ok, err := s.acknowledge(b, 6); !ok || err != nil {
		t.Error(ok, err)
	}
	if b = t.batch(s); b != nil {
		t.Errorf("batch %+v", b)
	}
}

// Less is on disk than the service has: the numbers cannot be used again.
func TestSpoolCutShort(tt *testing.T) {
	t := newSpoolTest(tt)
	s := t.open()
	t.add(s, "1", "2", "3", "4")
	b := t.batch(s)
	if ok, err := s.acknowledge(b, 5); !ok || err != nil {
		t.Error(ok, err)
	}
	file := s.sources["ep"].segments[0].path
	data, err := os.ReadFile(file) //nolint:gosec // ours
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(file, int64(strings.Index(string(data), "\n")+1)); err != nil {
		t.Fatal(err)
	}
	s = t.open()
	t.add(s, "5")
	if next := t.batch(s); next.StreamID == b.StreamID || next.First != 1 || next.Lines[0].Text != "5" {
		t.Errorf("batch %+v", next)
	}
}

func TestSpoolForgets(tt *testing.T) {
	t := newSpoolTest(tt)
	s := t.open()
	t.add(s, "5")
	// The service says that it has more than there is.
	b := t.batch(s)
	if ok, err := s.acknowledge(b, 100); ok || err != nil {
		t.Error(ok, err)
	}
	if next := t.batch(s); next.StreamID == b.StreamID || next.First != 1 || next.Lines[0].Text != "5" {
		t.Errorf("batch %+v", next)
	}
	if err := s.forget(func(string) bool { return false }); err != nil || len(s.sources) != 1 {
		t.Error("forgot lines that wait to be sent", err)
	}
	b = t.batch(s)
	if _, err := s.acknowledge(b, 2); err != nil {
		t.Error(err)
	}
	if err := s.forget(func(string) bool { return false }); err != nil || len(s.sources) != 0 {
		t.Error("kept a source that is gone", err)
	}
}

// Docker's problem and sending's go to the service, but neither they nor the
// counts of what waits to be sent bring a report each time they change.
func TestLocalProblemsReported(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		time.Sleep(time.Minute)
		if st := w.fleet.Status(); st.DockerProblem != "" || st.SendProblem != "" {
			t.Errorf("problems when there are none: %+v", st)
		}
		// talk says a line every five seconds for a while, and returns how
		// many reports came meanwhile.
		talk := func(d time.Duration) int {
			before := w.fleet.Reports()
			for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(5 * time.Second) {
				w.docker.say("ep", "line")
			}
			return w.fleet.Reports() - before
		}

		w.fleet.Trouble(func(string) fleettest.Trouble { return fleettest.Trouble{Status: http.StatusServiceUnavailable} })
		w.docker.say("ep", "first")
		w.until("the send problem", time.Minute, func() bool {
			st := w.fleet.Status()
			return st.SendProblem == "the service answered: trouble"
		})
		// Five minutes apart, and once at the start.
		if n := talk(30 * time.Minute); n > 8 {
			t.Errorf("%d reports in 30 minutes while lines wait", n)
		}
		if st := w.fleet.Status(); st.LogsWaiting < 300 {
			t.Errorf("%d lines wait", st.LogsWaiting)
		}

		// Every other batch fails, so the problem comes and goes with each.
		var batches int
		w.fleet.Trouble(func(string) fleettest.Trouble {
			batches++
			if batches%2 == 0 {
				return fleettest.Trouble{Status: http.StatusInternalServerError, Keep: true}
			}
			return fleettest.Trouble{}
		})
		if n := talk(30 * time.Minute); n > 40 {
			t.Errorf("%d reports in 30 minutes while the problem comes and goes", n)
		}

		w.fleet.Trouble(nil)
		w.until("no send problem", 10*time.Minute, func() bool {
			st := w.fleet.Status()
			return st.SendProblem == "" && st.LogsWaiting == 0 && st.AuditWaiting == 0
		})

		w.docker.mu.Lock()
		w.docker.down = true
		w.docker.mu.Unlock()
		w.until("the Docker problem", time.Minute, func() bool { return w.fleet.Status().DockerProblem == "cannot reach Docker" })
		w.docker.mu.Lock()
		w.docker.down = false
		w.docker.mu.Unlock()
		w.until("no Docker problem", time.Minute, func() bool { return w.fleet.Status().DockerProblem == "" })
	})
}

// A problem's text, which may name addresses and ports that differ with each
// attempt, brings no report; the problem coming or going does.
func TestProblemTextBringsNoReport(t *testing.T) {
	n := 0
	s := &sender{log: slog.New(slog.DiscardHandler), changed: func() { n++ }}
	s.report(errors.New("read tcp 192.0.2.23:52344->198.51.100.7:443: connection reset by peer"))
	s.report(errors.New("read tcp 192.0.2.23:52345->198.51.100.7:443: connection reset by peer"))
	s.report(errors.New("the service answered: trouble"))
	if n != 1 {
		t.Errorf("told %d times of one problem", n)
	}
	s.report(nil)
	s.report(nil)
	if n != 2 {
		t.Errorf("told %d times of a problem and its end", n)
	}
	if s.problem != "" {
		t.Errorf("the problem is %q", s.problem)
	}
}

// Docker's going away is reported soon, also on a machine that runs nothing,
// whose status does not change with it.
func TestDockerProblemReported(t *testing.T) {
	inWorld(t, func(_ *testing.T, w *world) {
		g := w.fleet.Want(api.Desired{})
		w.start(0)
		w.until("nothing to run", 10*time.Minute, func() bool { return w.settled(g) })
		time.Sleep(10 * time.Minute)
		w.docker.mu.Lock()
		w.docker.down = true
		w.docker.mu.Unlock()
		w.until("the Docker problem", time.Minute, func() bool { return w.fleet.Status().DockerProblem == "cannot reach Docker" })
		time.Sleep(2 * time.Minute)
		w.docker.mu.Lock()
		w.docker.down = false
		w.docker.mu.Unlock()
		w.until("no Docker problem", time.Minute, func() bool { return w.fleet.Status().DockerProblem == "" })
	})
}

// A source that begins to wait while another keeps having more takes its
// turn after it, and is not left waiting until the other has none.
func TestSendsTakeTurns(t *testing.T) {
	sp, err := openSpoolIn(t.TempDir(), 1<<20, nil)
	if err != nil {
		t.Fatal(err)
	}
	add := func(name string) {
		if err := sp.add(name, storedLine{Time: time.Now(), Text: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	s := &sender{spool: sp}
	add("agent")
	if !s.someLogs() || !slices.Equal(s.sources, []string{"agent"}) {
		t.Fatalf("%q", s.sources)
	}
	add("ep")
	add("vpn")
	if !s.someLogs() || !slices.Equal(s.sources, []string{"agent", "ep", "vpn"}) {
		t.Errorf("%q", s.sources)
	}
}
