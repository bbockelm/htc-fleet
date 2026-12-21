package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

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
	installs  []string
	running   string // the service that the agent answers for
	enrolled  bool
	connected []int
	events    []agent.EnrollEvent
}

func (m *fakeMachine) connector(out io.Writer) *connector {
	return &connector{
		load: func() (*agent.Config, error) {
			if m.service == "" {
				return nil, errors.New("no settings")
			}
			return &agent.Config{Service: m.service}, nil
		},
		keys: func() ([]string, error) { return []string{"key"}, nil },
		install: func(_ context.Context, service string, _ []string) error {
			m.installs = append(m.installs, service)
			m.service, m.running, m.enrolled = service, service, false
			return nil
		},
		status: func(context.Context) (*agent.Overview, error) {
			if m.running == "" {
				return nil, errors.New("not running")
			}
			return &agent.Overview{Service: m.running, Enrolled: m.enrolled}, nil
		},
		connect: func(_ context.Context, uid int) (io.ReadCloser, error) {
			m.connected = append(m.connected, uid)
			var b bytes.Buffer
			for _, ev := range m.events {
				_ = json.NewEncoder(&b).Encode(ev)
			}
			return io.NopCloser(&b), nil
		},
		out: out,
	}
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
		{"enrolled here", fakeMachine{service: "https://fleet.test", running: "https://fleet.test", enrolled: true},
			"https://fleet.test", 0, false, "is connected to https://fleet.test", ""},
		{"enrolled elsewhere", fakeMachine{service: "https://old.test", running: "https://old.test", enrolled: true},
			"https://fleet.test", 0, false, "", "connected to https://old.test"},
		{"not https", fakeMachine{}, "http://fleet.test", 0, false, "", "not an https address"},
		{"refused", fakeMachine{events: []agent.EnrollEvent{{Note: "Trying again."}, {Fail: "the request was turned down"}}},
			"https://fleet.test", 1, true, "Trying again.", "turned down"},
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

// Settings of the administrator's that name another service win, and connect
// says so instead of enrolling there.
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
