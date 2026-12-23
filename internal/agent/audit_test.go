package agent

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/audit"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/docker"
)

// journal returns every record of the audit trail as "event subject: text",
// after it has checked the chain.
func (w *world) journal() (out []string) {
	w.t.Helper()
	path := filepath.Join(auditDir(w.cfg), "journal")
	_ = w.agent.trail.journal.Flush(w.t.Context()) // an error means that it is closed
	r, err := audit.NewReader(path, 1)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	for {
		l, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			w.t.Fatal(err)
		}
		text := func(name string) string {
			s, _ := l.Ad.EvaluateAttrString(name)
			return s
		}
		if name, ok := strings.CutPrefix(text("Type"), "app.zygote."); ok {
			out = append(out, strings.TrimSpace(fmt.Sprintf("%s %s %s%s", name, text("Subject"), text("Error"), text("Reason"))))
		} else if text("Type") == "" {
			w.t.Errorf("not a record: %s", l.Raw)
		}
	}
	files, err := filepath.Glob(path + "*")
	if err != nil {
		w.t.Fatal(err)
	}
	number := func(name string) int { // the one without a number is the newest
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, path+"."), ".zst"))
		if err != nil {
			return 1 << 30
		}
		return n
	}
	slices.SortFunc(files, func(a, b string) int { return number(a) - number(b) })
	if rep := audit.Verify(files...); !rep.OK() {
		w.t.Errorf("the chain is broken: %v", rep.Breaks)
	}
	return out
}

// raw returns the records of one event as they are written.
func (w *world) raw(event string) (out []string) {
	w.t.Helper()
	_ = w.agent.trail.journal.Flush(w.t.Context())
	r, err := audit.NewReader(filepath.Join(auditDir(w.cfg), "journal"), 1)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	for {
		l, err := r.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			w.t.Fatal(err)
		}
		if name, _ := l.Ad.EvaluateAttrString("Type"); name == "app."+event {
			out = append(out, string(l.Raw))
		}
	}
}

// recorded checks that the trail has these events in this order, whatever is
// between them.
func (w *world) recorded(want ...string) {
	w.t.Helper()
	have := w.journal()
	rest := have
	for _, one := range want {
		i := slices.IndexFunc(rest, func(s string) bool { return strings.HasPrefix(s, one) })
		if i < 0 {
			w.t.Errorf("no %q where it belongs in\n  %s", one, strings.Join(have, "\n  "))
			return
		}
		rest = rest[i+1:]
	}
}

func (w *world) notRecorded(what ...string) {
	w.t.Helper()
	have := w.journal()
	for _, one := range what {
		if i := slices.IndexFunc(have, func(s string) bool { return strings.HasPrefix(s, one) }); i >= 0 {
			w.t.Errorf("unexpected event: %s", have[i])
		}
	}
}

func TestAuditLife(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.fleet.PoolTokens(func() *api.PoolToken {
			return &api.PoolToken{Token: strings.Repeat("secret", 3), Expires: time.Now().Add(24 * time.Hour)}
		})
		running(w)
		w.until("settled", time.Minute, func() bool { return w.runs("ep", "1") })
		next := sample("2")
		w.fleet.Want(api.Desired{Release: w.signed(next), Values: map[string]string{"cores": "7"}})
		w.until("version 2", 2*time.Hour, func() bool { return w.runs("ep", "2") })
		time.Sleep(2 * time.Minute)
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("pause", 5*time.Minute, func() bool { return w.docker.running("ep") == nil && w.docker.running("vpn") == nil })
		w.end()
		w.recorded("key.created", "config.changed config", "agent.started", "host.enrolled", "instructions.received g",
			"release.accepted", "release.switched", "component.started vpn", "component.started ep", "release.proven",
			"instructions.received g", "release.accepted", "release.switched", "component.draining ep to be replaced",
			"component.stopped ep to be replaced",
			"component.started ep", "release.proven", "owner.paused", "component.draining ep paused by the owner",
			"component.stopped ep paused by the owner",
			"component.stopped vpn paused by the owner", "agent.stopped agent it was asked to stop")
		w.notRecorded("component.altered", "component.removed", "component.failed", "release.refused")
		// The release gives an hour; a pause, a minute.
		if drains := w.raw(auditComponentDraining); len(drains) != 2 || !strings.Contains(drains[0], "LimitSeconds = 3600]") ||
			!strings.Contains(drains[1], "LimitSeconds = 60]") {
			t.Errorf("not two drains, with the time each may take: %q", drains)
		}
		count := len(w.journal())
		// What lasts is not recorded again.
		w.start(0)
		time.Sleep(time.Minute)
		w.end()
		if now := w.journal(); len(now) != count+2 {
			t.Errorf("a start and a stop left\n  %s", strings.Join(now[count:], "\n  "))
		}
		w.cfg.Allow.HostPID = true
		w.start(0)
		w.end()
		w.recorded("agent.stopped", "agent.stopped", "config.changed config", "agent.started")
	})
}

func TestAuditOthers(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		tell := func(action string) {
			w.docker.mu.Lock()
			id := w.docker.running("ep").ID
			var fs []func(docker.Event)
			for _, f := range w.docker.watchers {
				fs = append(fs, f)
			}
			w.docker.mu.Unlock()
			for _, f := range fs {
				f(docker.Event{Action: action, ID: id})
			}
		}
		tell("update")
		tell("exec_create: idle")
		tell("exec_create: sh -c secret-argument")
		tell("kill")
		time.Sleep(time.Second)
		w.recorded("component.altered ep its limits", "component.altered ep a command was run in it: sh", "component.altered ep it was stopped or sent")
		if n := strings.Count(strings.Join(w.journal(), "\n"), "component.altered"); n != 3 {
			t.Errorf("%d events", n)
		}
		take := func() {
			w.docker.mu.Lock()
			defer w.docker.mu.Unlock()
			delete(w.docker.containers, w.docker.running("ep").ID)
		}
		take()
		w.until("another", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		w.recorded("component.removed ep somebody else removed it while the agent ran", "component.started ep")
		w.kill()
		take()
		w.start(0)
		w.until("another", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		w.recorded("component.removed ep somebody else removed it while the agent ran",
			"component.removed ep somebody else removed it while the agent did not run")
		// Nor is a crash at any point of a start somebody else's doing.
		before := len(w.journal())
		for crash := 1; crash < 8; crash++ {
			w.end()
			w.start(crash)
			time.Sleep(time.Minute)
			w.kill()
			w.start(0)
			w.until("another", 5*time.Minute, func() bool { return w.runs("ep", "1") })
		}
		// Nor one at any point of a replacement.
		for crash := 1; crash < 14; crash++ {
			w.docker.mu.Lock()
			w.session.crashAt = w.session.calls + crash
			w.docker.mu.Unlock()
			version := strconv.Itoa(crash%2 + 2)
			w.want(sample(version))
			time.Sleep(5 * time.Minute)
			w.kill()
			w.start(0)
			w.until("version "+version, time.Hour, func() bool { return w.runs("ep", version) })
		}
		// Nor a container that did not start.
		w.docker.mu.Lock()
		w.docker.noStart = 2 * stepLimit
		w.docker.mu.Unlock()
		w.want(sample("4"))
		time.Sleep(10 * time.Minute)
		w.docker.mu.Lock()
		w.docker.noStart = 0
		w.docker.mu.Unlock()
		if i := slices.IndexFunc(w.journal()[before:], func(s string) bool { return strings.HasPrefix(s, "component.removed") }); i >= 0 {
			t.Errorf("recorded %s", w.journal()[before+i])
		}
	})
}

func TestAuditFull(t *testing.T) {
	size := auditFileSize
	auditFileSize = 8 << 10
	defer func() { auditFileSize = size }()
	inWorldAlone(t, func(t *testing.T, w *world) {
		running(w)
		time.Sleep(10 * time.Minute)
		w.setOffline(true)
		for range 100 {
			for _, paused := range []bool{true, false} {
				if err := w.agent.setPaused(paused, "uid:1000"); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(6 * time.Minute)
		}
		w.setOffline(false)
		time.Sleep(time.Hour)
		have := w.journal()
		time.Sleep(time.Minute)
		sent := w.fleet.Received().Audit
		if !strings.Contains(sent[len(sent)-1], "Seq = ") || len(sent) < len(have) {
			t.Errorf("the service has %d records, of %d here", len(sent), len(have))
		}
		n := 0
		for _, line := range sent {
			if strings.Contains(line, `"app.zygote.audit.lost"`) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("the loss was recorded %d times", n)
		}
	})
}

func TestAuditTrouble(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.setOffline(true)
		time.Sleep(10 * time.Minute)
		w.notRecorded("service.unreachable")
		time.Sleep(time.Hour)
		w.end()
		w.start(0) // it is still gone, which is no news
		time.Sleep(time.Hour)
		w.setOffline(false)
		w.until("contact", 10*time.Minute, func() bool { return strings.Contains(strings.Join(w.journal(), "\n"), "service.reachable") })
		if n := strings.Count(strings.Join(w.journal(), "\n"), "service.unreachable"); n != 1 {
			t.Errorf("unreachable recorded %d times", n)
		}
		bad := sample("3")
		bad.Components[0].Image = "elsewhere.test/vpn@sha256:" + hash("x")
		w.want(bad)
		w.until("refusal", time.Minute, func() bool { return w.fleet.Status().Refused != "" })
		w.docker.mu.Lock()
		w.docker.dies[image("ep-4")] = time.Second
		w.docker.mu.Unlock()
		w.want(sample("4"))
		w.until("rollback", 3*time.Hour, func() bool { return w.fleet.Status().RolledBack })
		w.fleet.Revoke(true)
		w.until("the end", 10*time.Minute, func() bool { return len(w.docker.containers) == 0 })
		w.recorded("service.unreachable service cannot reach", "service.reachable", "release.refused", "release.accepted",
			"release.switched", "component.failed ep exited with status 1", "release.rolled_back", "host.revoked")
	})
}

func TestSecrets(t *testing.T) {
	var s secrets
	s.add("abc")
	s.add("token-1")
	if got := s.hide("abc token-1 token-12"); got != "abc [removed] [removed]2" {
		t.Error(got)
	}
	for i := range 2 * maxSecrets {
		s.add(fmt.Sprintf("secret-%03d", i))
	}
	if got := s.hide("secret-000 secret-399"); got != "secret-000 [removed]" || len(s.list) != maxSecrets {
		t.Error(got, len(s.list))
	}
	if got := tokenID("e30.eyJqdGkiOiJ4eXoifQ.AAAA"); got != "xyz" {
		t.Error(got)
	}
	if got := tokenID("plain"); !strings.HasPrefix(got, "sha256:") || len(got) != 23 {
		t.Error(got)
	}
	if got := cut("aé", 2); got != "a" {
		t.Errorf("%q", got)
	}
}
