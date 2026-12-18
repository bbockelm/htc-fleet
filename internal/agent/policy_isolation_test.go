package agent

import (
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/isolation"
	"github.com/bbockelm/htc-fleet/release"
)

// isolated is sample with ep on a zone that reaches the pool, cm.test.
func isolatedSample(version string) *release.Release {
	r := sample(version)
	r.Networks = append(r.Networks, release.Network{Name: "ep", Driver: "bridge", Options: map[string]string{"com.docker.network.bridge.name": "htc-ep0"}})
	r.Components[1].Network = "ep"
	r.Isolation = &release.Isolation{
		Zones: []release.Zone{{Name: "ep", Network: "ep", Reach: []release.Reach{
			{Resolvers: true}, {Host: "cm.test", Pool: true, Ports: []string{release.PoolPort}},
		}}},
		Supersedes: []string{"inet chtc_spark"},
	}
	return r
}

// component is what the service was last told of a component.
func (w *world) component(name string) api.ComponentStatus {
	if st := w.fleet.Status(); st != nil {
		for _, c := range st.Components {
			if c.Name == name {
				return c
			}
		}
	}
	return api.ComponentStatus{}
}

func indexOf(list []string, s string) int { return slices.Index(list, s) }

func TestIsolationBeforeNetworks(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.host.names["cm.test"] = []netip.Addr{netip.MustParseAddr("10.0.0.5")}
		g := w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		load, made := indexOf(w.docker.log, "nft load htc-ep0"), indexOf(w.docker.log, "network ep")
		if load < 0 || made < 0 || load > made {
			t.Errorf("the rules were not loaded before the network was made: %s", strings.Join(w.docker.log, ", "))
		}
		first := w.host.loads[0].rules
		if text := isolation.Text(first); !strings.Contains(text, "10.0.0.5") {
			t.Errorf("the first rules lack the pool's address:\n%s", text)
		}
		if !slices.Equal(first.Supersede, []string{"inet chtc_spark"}) {
			t.Errorf("nothing else ran, but the rules supersede %v", first.Supersede)
		}
		report, err := os.ReadFile(filepath.Join(w.cfg.runDir, "host", "isolation"))
		if err != nil || !regexp.MustCompile(`(?m)^Time = [0-9.]+$`).Match(report) ||
			!strings.Contains(string(report), `BlockedNets = "`+first.BlockedText()+`"`) || first.BlockedText() == "" {
			t.Errorf("report %q, %v", report, err)
		}
		if st := w.fleet.Status(); st.IsolationProblem != "" {
			t.Errorf("isolation problem %q", st.IsolationProblem)
		}
	})
}

func TestIsolationWaitsForRules(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.host.noLoad = "nftables is missing"
		w.want(isolatedSample("1"))
		w.start(0)
		w.until("a component waiting", 5*time.Minute, func() bool {
			st := w.fleet.Status()
			c := w.component("vpn")
			return st != nil && strings.Contains(st.IsolationProblem, "nftables is missing") &&
				c.State == "waiting" && strings.Contains(c.Error, "nftables is missing")
		})
		w.docker.mu.Lock()
		if len(w.docker.containers) != 0 || len(w.docker.networks) != 0 {
			t.Errorf("made %s before the rules were in", strings.Join(w.docker.log, ", "))
		}
		w.host.noLoad = ""
		w.docker.mu.Unlock()
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.fleet.Status().IsolationProblem == "" })
	})
}

func TestIsolationLostWhileRunning(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(isolatedSample("1"))
		w.start(0)
		report := filepath.Join(w.cfg.runDir, "host", "isolation")
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && fileExists(report) })
		w.docker.mu.Lock()
		w.host.rules, w.host.noLoad = nil, "the table is gone"
		w.docker.mu.Unlock()
		w.until("the report withdrawn", 3*time.Minute, func() bool {
			st := w.fleet.Status()
			return !fileExists(report) && strings.Contains(st.IsolationProblem, "the table is gone")
		})
		w.docker.mu.Lock()
		if !w.runs("ep", "1") {
			t.Error("ep stopped")
		}
		w.host.noLoad = ""
		w.docker.mu.Unlock()
		w.until("the report back", 3*time.Minute, func() bool { return fileExists(report) && w.fleet.Status().IsolationProblem == "" })
	})
}

func TestIsolationSupersedesOnceTheOldReleaseIsGone(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		g := w.want(isolatedSample("2"))
		w.until("version 2", 10*time.Minute, func() bool { return w.runs("ep", "2") && w.settled(g) })
		w.until("the old tables deleted", time.Minute, func() bool { return len(w.host.rules.Supersede) != 0 })
		if len(w.host.loads[0].rules.Supersede) != 0 {
			t.Errorf("the first load superseded while %v ran", w.host.loads[0].running)
		}
		for _, l := range w.host.loads {
			if len(l.rules.Supersede) != 0 && slices.ContainsFunc(l.running, func(s string) bool { return strings.Contains(s, "ep-1@") }) {
				t.Errorf("superseded while %v ran", l.running)
			}
		}
	})
}

func TestIsolationFollowsThePool(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.host.names["cm.test"] = []netip.Addr{netip.MustParseAddr("10.0.0.5")}
		w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") })
		w.host.names["cm.test"] = []netip.Addr{netip.MustParseAddr("10.0.0.6")}
		changed := time.Now()
		w.until("the new address", time.Minute, func() bool {
			return strings.Contains(isolation.Text(w.host.rules), "10.0.0.6")
		})
		if d := time.Since(changed); d > lookupEvery+isolation.Check {
			t.Errorf("the rules followed the pool after %s", d)
		}
		w.end()
		looked := w.host.looked["cm.test"]
		if want := int(time.Since(w.boot)/lookupEvery) + 3; looked > want {
			t.Errorf("looked up %d times in %s", looked, time.Since(w.boot))
		}
	})
}

func TestIsolationRequired(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.cfg.Allow.Isolation.Required = true
		w.want(sample("1"))
		w.start(0)
		w.until("a refusal", 5*time.Minute, func() bool {
			st := w.fleet.Status()
			return st != nil && strings.Contains(st.Refused, "has no isolation, which this machine requires")
		})
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if len(w.docker.log) != 0 {
			t.Errorf("did %v", w.docker.log)
		}
	})
}

func TestIsolationStaysWhileJobsDrain(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(isolatedSample("1"))
		w.start(0)
		report := filepath.Join(w.cfg.runDir, "host", "isolation")
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && fileExists(report) })
		w.job()
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("ep draining", time.Minute, func() bool {
			c := w.docker.running("ep")
			return c != nil && c.drained
		})
		time.Sleep(pauseGrace / 2) // longer than a report lasts
		synctest.Wait()
		if !fileExists(report) {
			t.Error("the report was withdrawn while a job drained")
		}
		w.finishJobs()
		w.until("everything stopped", 10*time.Minute, func() bool { return len(w.docker.containers) == 0 && !fileExists(report) })
	})
}
