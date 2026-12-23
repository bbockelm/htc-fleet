//go:build unix

package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/config"
)

func TestParseArgs(t *testing.T) {
	name, err := parseArgs([]string{"-local-name", "COLLECTOR_RELAY", "-sock", "collector_relay", "-f"})
	if err != nil || name != "COLLECTOR_RELAY" {
		t.Errorf("parseArgs = %q, %v", name, err)
	}
	if _, err := parseArgs([]string{"-local-name"}); err == nil {
		t.Error("a flag without its value")
	}
	if _, err := parseArgs([]string{"-x"}); err == nil {
		t.Error("an unknown flag")
	}
}

func TestSessions(t *testing.T) {
	s := &sessions{lifetime: time.Minute}
	t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	first := s.get(t0)
	if first == nil || s.get(t0.Add(59*time.Second)) != first {
		t.Error("a new cache within the lifetime")
	}
	second := s.get(t0.Add(time.Minute))
	if second == first || s.get(t0.Add(90*time.Second)) != second {
		t.Error("the same cache after the lifetime")
	}
}

func TestTargets(t *testing.T) {
	for _, tc := range []struct {
		set       map[string]string
		upstreams []string
		brokers   []string
		err       string
	}{
		{set: map[string]string{}, err: "COLLECTOR_HOST names no collector"},
		{set: map[string]string{"COLLECTOR_HOST": "cm.example.org", "OUTBOUND_CCB_ADDRESS": "<127.0.0.1:9618?sock=ccb>"},
			upstreams: []string{"cm.example.org:9618"}},
		{set: map[string]string{"COLLECTOR_HOST": "cm.example.org", "USE_OUTBOUND_CCB": "True", "OUTBOUND_CCB_ADDRESS": "<127.0.0.1:9618?sock=ccb>"},
			upstreams: []string{"cm.example.org:9618"}, brokers: []string{"<127.0.0.1:9618?sock=ccb>"}},
		{set: map[string]string{"COLLECTOR_HOST": "cm.example.org", "USE_OUTBOUND_CCB": "True"},
			err: "OUTBOUND_CCB_ADDRESS names no broker"},
	} {
		cfg := config.NewEmptyWithOptions(config.ConfigOptions{SkipDefaults: true, NoEnvOverrides: true, NoLocalAccess: true})
		for k, v := range tc.set {
			cfg.Set(k, v)
		}
		u, b, err := targets(cfg)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%v: %v", tc.set, err)
			}
			continue
		}
		if err != nil || !slices.Equal(u, tc.upstreams) || !slices.Equal(b, tc.brokers) {
			t.Errorf("%v: %q %q %v", tc.set, u, b, err)
		}
	}
}
