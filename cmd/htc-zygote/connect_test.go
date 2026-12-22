package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/internal/agent"
)

func TestServiceAddress(t *testing.T) {
	for in, want := range map[string]string{
		"https://fleet.example.org":            "https://fleet.example.org",
		"https://fleet.example.org/":           "https://fleet.example.org",
		"https://fleet.example.org:8443/fleet": "https://fleet.example.org:8443/fleet",
		"https://[2001:db8::1]":                "https://[2001:db8::1]",
	} {
		if got, err := serviceAddress(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{
		"", "fleet.example.org", "http://fleet.example.org", "HTTPS://fleet.example.org", "file:///etc/passwd", "https://",
		"https:fleet.example.org", "https://user@fleet.example.org", "https://fleet.example.org/?x=1", "https://fleet.example.org/#x",
		"https://fleet.example.org/a b", "https://fleet.example.org/'$(id)'", `https://fleet.example.org/"`, "https://fleet.example.org/\\",
		"https://fleet.example.org/\n", "https://fleet.example.org/%27", "https://fleet.example.org;id",
	} {
		if got, err := serviceAddress(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

// fakeMachine is a machine as connect sees it.
type fakeMachine struct {
	service   string // in the settings; empty if there are none
	from      string // where the settings set it
	installs  []string
	running   string // the service that the agent answers for
	enrolled  bool
	state     string // the service of the state, if it is not that of the settings
	elsewhere string // what the agent says it is enrolled with, while the settings name a service that has yet to answer
	waits     string // the service whose staff the machine waits for
	unsaid    bool   // the agent does not say where it waits
	unreached bool   // the service does not answer
	connected []int
	events    []agent.EnrollEvent
	silent    bool // the agent says nothing until the request ends
}

func (m *fakeMachine) connector(out io.Writer) *connector {
	return &connector{
		lock: func(context.Context) (func(), error) { return func() {}, nil },
		load: func() (settingsNow, error) {
			if m.service == "" {
				return settingsNow{}, errors.New("no settings")
			}
			return settingsNow{service: m.service, from: cmp.Or(m.from, agent.InstallConf+":3")}, nil
		},
		enrolled: func() (string, bool, error) {
			return cmp.Or(m.state, m.service), m.enrolled, nil
		},
		waiting: func() (string, error) { return m.waits, nil },
		probe: func(_ context.Context, service string) error {
			if m.unreached {
				return errors.New("cannot reach " + service + ": no such host")
			}
			return nil
		},
		keys: func(context.Context, string) ([]string, error) { return []string{"key"}, nil },
		install: func(_ context.Context, service string, _ []string) error {
			m.installs = append(m.installs, service)
			m.service, m.running = service, service
			m.enrolled = m.enrolled && m.state == service
			return nil
		},
		status: func(context.Context) (*agent.Overview, error) {
			if m.running == "" {
				return nil, errors.New("not running")
			}
			o := &agent.Overview{Service: m.running, Enrolled: m.enrolled && m.elsewhere == "", EnrolledElsewhere: m.elsewhere, WaitsAt: m.waits}
			if m.waits != "" && m.unsaid {
				o.WaitsAt, o.Awaiting = "", &agent.Awaiting{HostID: "h"}
			}
			return o, nil
		},
		connect: func(ctx context.Context, uid int) (io.ReadCloser, error) {
			m.connected = append(m.connected, uid)
			if m.silent {
				return io.NopCloser(&blocked{ctx}), nil
			}
			var b bytes.Buffer
			for _, ev := range m.events {
				_ = json.NewEncoder(&b).Encode(ev)
			}
			return io.NopCloser(&b), nil
		},
		out:    out,
		follow: time.Second,
	}
}

// blocked is a body that says nothing until its request ends.
type blocked struct{ ctx context.Context }

func (b *blocked) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func TestConnect(t *testing.T) {
	code := agent.EnrollEvent{Code: &agent.DeviceCode{UserCode: "BCDF-GHJK", VerificationURI: "https://fleet.test/authorize"}}
	for _, c := range []struct {
		name     string
		m        fakeMachine
		address  string
		installs int
		connects bool
		out      string
		fail     string
	}{
		{"new", fakeMachine{events: []agent.EnrollEvent{code}}, "https://fleet.test/", 1, true, "the code BCDF-GHJK", ""},
		{"set up, not enrolled", fakeMachine{service: "https://fleet.test", running: "https://fleet.test", events: []agent.EnrollEvent{code}},
			"https://fleet.test", 0, true, "BCDF-GHJK", ""},
		{"set up for another, not enrolled", fakeMachine{service: "https://old.test", running: "https://old.test", events: []agent.EnrollEvent{code}},
			"https://fleet.test", 1, true, "BCDF-GHJK", ""},
		{"set up for another, agent not running", fakeMachine{service: "https://old.test", events: []agent.EnrollEvent{code}},
			"https://fleet.test", 1, true, "BCDF-GHJK", ""},
		{"enrolled here", fakeMachine{service: "https://fleet.test", running: "https://fleet.test", enrolled: true},
			"https://fleet.test", 0, false, "is connected to https://fleet.test", ""},
		{"enrolled elsewhere", fakeMachine{service: "https://old.test", running: "https://old.test", enrolled: true},
			"https://fleet.test", 0, false, "", "connected to https://old.test"},
		{"enrolled elsewhere, agent not running", fakeMachine{service: "https://old.test", enrolled: true},
			"https://fleet.test", 0, false, "", "connected to https://old.test"},
		{"enrolled elsewhere by its state, agent not running", fakeMachine{service: "https://fleet.test", state: "https://old.test", enrolled: true},
			"https://fleet.test", 0, false, "", "connected to https://old.test"},
		{"enrolled elsewhere, the settings' service yet to answer", fakeMachine{service: "https://new.test", running: "https://new.test",
			state: "https://old.test", elsewhere: "https://old.test", enrolled: true},
			"https://fleet.test", 0, false, "", "connected to https://old.test"},
		{"enrolled elsewhere, the settings' service yet to answer, the same", fakeMachine{service: "https://new.test", running: "https://new.test",
			state: "https://old.test", elsewhere: "https://old.test", enrolled: true},
			"https://new.test", 0, false, "", "waits for https://new.test to answer, and stays connected to https://old.test"},
		{"enrolled with a fleet that cannot be told", fakeMachine{state: "", enrolled: true},
			"https://fleet.test", 0, false, "", "connected to a fleet"},
		{"waits for another's staff", fakeMachine{service: "https://old.test", running: "https://old.test", waits: "https://old.test"},
			"https://fleet.test", 0, false, "", "waits for approval at old.test"},
		{"waits for another's staff, agent not running", fakeMachine{service: "https://old.test", waits: "https://old.test"},
			"https://fleet.test", 0, false, "", "waits for approval at old.test"},
		{"waits for staff of its state's service", fakeMachine{service: "https://fleet.test", running: "https://fleet.test", waits: "https://old.test"},
			"https://fleet.test", 0, false, "", "waits for approval at old.test"},
		{"waits for another's staff, by an agent that does not say where", fakeMachine{service: "https://old.test", running: "https://old.test",
			waits: "https://old.test", unsaid: true}, "https://fleet.test", 0, false, "", "waits for approval at old.test"},
		{"waits for this fleet's staff", fakeMachine{service: "https://fleet.test", running: "https://fleet.test", waits: "https://fleet.test"},
			"https://fleet.test", 0, false, "already waits for approval at fleet.test", ""},
		{"waits for this fleet's staff, agent not running", fakeMachine{service: "https://fleet.test", waits: "https://fleet.test"},
			"https://fleet.test", 0, false, "already waits for approval at fleet.test", ""},
		{"the administrator's", fakeMachine{service: "https://admin.test", from: "/etc/htc-zygote/config.d/50-site.conf:2", running: "https://admin.test"},
			"https://fleet.test", 0, false, "", "settings name another fleet, which they keep: https://admin.test, in /etc/htc-zygote/config.d/50-site.conf:2"},
		{"the administrator's, the same", fakeMachine{service: "https://fleet.test", from: "/etc/htc-zygote/config.d/50-site.conf:2", running: "https://fleet.test",
			events: []agent.EnrollEvent{code}}, "https://fleet.test", 0, true, "BCDF-GHJK", ""},
		{"kept by install", fakeMachine{service: "https://old.test", from: agent.FromState, running: "https://old.test", events: []agent.EnrollEvent{code}},
			"https://fleet.test", 1, true, "BCDF-GHJK", ""},
		{"unreachable", fakeMachine{service: "https://old.test", running: "https://old.test", unreached: true},
			"https://typo.test", 0, false, "", "cannot reach https://typo.test: no such host; nothing on this machine was changed"},
		{"not https", fakeMachine{}, "http://fleet.test", 0, false, "", "not an https address"},
		{"trying again", fakeMachine{events: []agent.EnrollEvent{{Note: "Trying again."}, {Fail: "the request was turned down"}}},
			"https://fleet.test", 1, true, "Trying again.", ""},
		{"refused", fakeMachine{events: []agent.EnrollEvent{{Fail: "the request was turned down"}}}, "https://fleet.test", 1, true, "", "turned down"},
		{"silent", fakeMachine{silent: true}, "https://fleet.test", 1, true, "goes on connecting by itself", ""},
		{"agent stops", fakeMachine{}, "https://fleet.test", 1, true, "", "the agent stopped"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			m := c.m
			err := m.connector(&out).run(t.Context(), c.address, 501)
			if c.fail == "" && err != nil || c.fail != "" && (err == nil || !strings.Contains(err.Error(), c.fail)) {
				t.Errorf("error %v, want %q", err, c.fail)
			}
			if len(m.installs) != c.installs || (len(m.connected) > 0) != c.connects || c.connects && m.connected[0] != 501 {
				t.Errorf("installed %q, connected %v", m.installs, m.connected)
			}
			if !strings.Contains(out.String(), c.out) {
				t.Errorf("said %q, want %q", out.String(), c.out)
			}
		})
	}
}

// Settings that install does not own and that name another service win,
// and connect says so instead of enrolling there.
func TestConnectKeepsTheAdministratorsService(t *testing.T) {
	m := &fakeMachine{service: "https://admin.test", running: "https://admin.test"}
	c := m.connector(io.Discard)
	c.install = func(context.Context, string, []string) error { return nil }
	if err := c.run(t.Context(), "https://fleet.test", 501); err == nil || !strings.Contains(err.Error(), "https://admin.test") {
		t.Errorf("%v", err)
	}
	if len(m.connected) != 0 {
		t.Errorf("connected")
	}
}

// Nothing is written before the checks: neither for an administrator's
// settings, nor a machine connected elsewhere, nor a service that does not
// answer.
func TestConnectChangesNothingWhenItRefuses(t *testing.T) {
	for name, m := range map[string]*fakeMachine{
		"administrator": {service: "https://admin.test", from: "/etc/htc-zygote/htc-zygote.conf:1"},
		"elsewhere":     {service: "https://old.test", enrolled: true},
		"waits":         {service: "https://old.test", waits: "https://old.test"},
		"unreached":     {service: "https://old.test", unreached: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := m.connector(io.Discard)
			asked := 0
			c.keys = func(context.Context, string) ([]string, error) {
				asked++
				return nil, nil
			}
			if err := c.run(t.Context(), "https://fleet.test", 501); err == nil {
				t.Errorf("connected")
			}
			if asked != 0 || len(m.installs) != 0 || len(m.connected) != 0 {
				t.Errorf("keys %d, installed %q, connected %v", asked, m.installs, m.connected)
			}
		})
	}
}
