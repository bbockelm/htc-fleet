package agent

import (
	"context"
	"fmt"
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
		w.host.names["cm.test"] = []netip.Addr{netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("2001:db8::5")}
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
		if text := isolation.Text(first); !strings.Contains(text, "10.0.0.5") || !strings.Contains(text, "2001:db8::5") {
			t.Errorf("the first rules lack the pool's address:\n%s", text)
		}
		if !slices.Equal(first.Supersede, []string{"inet chtc_spark"}) {
			t.Errorf("nothing else ran, but the rules supersede %v", first.Supersede)
		}
		report, err := os.ReadFile(filepath.Join(w.cfg.runDir, "host", "isolation"))
		if err != nil || !regexp.MustCompile(`(?m)^Time = [0-9.]+$`).Match(report) ||
			!strings.Contains(string(report), "\nBlockedNets = \""+first.BlockedText()+"\"\n") || first.BlockedText() == "" ||
			!strings.Contains(string(report), "\nGateways = \"192.168.1.1\"\n") ||
			!strings.Contains(string(report), "\nBlockedNets6 = \""+first.BlockedText6()+"\"\n") || !strings.Contains(first.BlockedText6(), "fe80::1/128") ||
			!strings.HasSuffix(string(report), "\nGateways6 = \"fe80::1%eth0\"\n") {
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
		// Without a release to go back to, it waits.
		time.Sleep(isolationTrial + time.Minute)
		synctest.Wait()
		w.docker.mu.Lock()
		if st, c := w.fleet.Status(), w.component("vpn"); st.RolledBack || st.Refused != "" || c.State != "waiting" {
			t.Errorf("status %+v, vpn %+v", st, c)
		}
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
		// A job keeps the old ep running while the new rules are loaded.
		w.job()
		g := w.want(isolatedSample("2"))
		w.until("the first load", 10*time.Minute, func() bool { return len(w.host.loads) != 0 })
		if l := w.host.loads[0]; len(l.rules.Supersede) != 0 || !slices.ContainsFunc(l.running, func(s string) bool { return strings.Contains(s, "ep-1@") }) {
			t.Errorf("the first load: supersedes %v, while %v ran", l.rules.Supersede, l.running)
		}
		w.finishJobs()
		w.until("version 2", 10*time.Minute, func() bool { return w.runs("ep", "2") && w.settled(g) })
		w.until("the old tables deleted", time.Minute, func() bool { return len(w.host.rules.Supersede) != 0 })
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

// isolatedTwo is isolatedSample("2") with its zone on bridge htc-ep1.
func isolatedTwo() *release.Release {
	r := isolatedSample("2")
	r.Networks[1].Options["com.docker.network.bridge.name"] = "htc-ep1"
	return r
}

// TestIsolationKeepsTheDrainingRelease: while the containers of an isolated
// release drain, its bridges stay isolated next to those of the new one.
func TestIsolationKeepsTheDrainingRelease(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.job()
		w.want(isolatedTwo())
		w.until("both bridges while ep 1 drains", time.Minute, func() bool {
			c := w.docker.running("ep")
			return c != nil && c.drained && w.host.rules != nil &&
				slices.Equal(w.host.rules.Bridges, []string{"htc-ep1", "htc-ep0"})
		})
		w.finishJobs()
		w.until("only version 2's bridge", 10*time.Minute, func() bool {
			return w.runs("ep", "2") && slices.Equal(w.host.rules.Bridges, []string{"htc-ep1"})
		})
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		for _, u := range w.host.uncovered("htc-ep0", "htc-ep1") {
			t.Error(u)
		}
	})
}

// TestIsolationKeepsTheFailedRelease: on the way back to the previous
// release, the bridges of the failed one stay isolated while its containers
// drain.
func TestIsolationKeepsTheFailedRelease(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		b := isolatedTwo()
		b.Components = append(b.Components, release.Component{Name: "x", Image: image("x-2"), Network: "ep"})
		w.docker.mu.Lock()
		w.docker.dies[image("x-2")] = time.Second
		w.docker.mu.Unlock()
		w.want(b)
		w.until("ep 2", 10*time.Minute, func() bool { return w.runs("ep", "2") })
		w.job()
		w.until("ep 2 draining after the rollback", 10*time.Minute, func() bool {
			c := w.docker.running("ep")
			return w.fleet.Status().RolledBack && c != nil && c.drained && strings.Contains(c.Image, "ep-2@")
		})
		w.until("only version 1's bridge", 10*time.Minute, func() bool {
			return w.runs("ep", "1") && w.host.rules != nil && slices.Equal(w.host.rules.Bridges, []string{"htc-ep0"})
		})
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		both := slices.ContainsFunc(w.host.loads, func(l fakeLoad) bool {
			return slices.Equal(l.rules.Bridges, []string{"htc-ep0", "htc-ep1"})
		})
		if !both {
			t.Error("the rules never had the bridges of both releases")
		}
		for _, u := range w.host.uncovered("htc-ep0", "htc-ep1") {
			t.Error(u)
		}
	})
}

// TestIsolationEndsWithTheIsolatedRelease: after a switch to a release
// without isolation, the table stays while the old containers drain, without
// superseding anything, and is deleted once they are gone. Nothing of the old
// isolation is kept or reported after that.
func TestIsolationEndsWithTheIsolatedRelease(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.host.names["cm.test"] = []netip.Addr{netip.MustParseAddr("10.0.0.5")}
		w.want(isolatedSample("1"))
		w.start(0)
		report := filepath.Join(w.cfg.runDir, "host", "isolation")
		marker := tableMarker(w.cfg.stateDir)
		w.until("superseding", 10*time.Minute, func() bool {
			return w.runs("ep", "1") && w.host.rules != nil && len(w.host.rules.Supersede) != 0 && fileExists(report)
		})
		w.job()
		n := len(w.host.loads)
		g := w.want(sample("2"))
		w.until("ep 1 draining", time.Minute, func() bool {
			c := w.docker.running("ep")
			return c != nil && c.drained
		})
		w.docker.mu.Lock()
		w.host.names["cm.test"] = []netip.Addr{netip.MustParseAddr("10.0.0.6")}
		w.docker.mu.Unlock()
		w.until("the new address while ep 1 drains", time.Minute, func() bool {
			return w.runs("ep", "1") && strings.Contains(isolation.Text(w.host.rules), "10.0.0.6")
		})
		if !fileExists(report) || !fileExists(marker) {
			t.Error("the report or the marker is gone while ep 1 drains")
		}
		w.finishJobs()
		w.until("version 2 and no table", 10*time.Minute, func() bool {
			return w.runs("ep", "2") && w.settled(g) && len(w.host.removes) == 1
		})
		w.docker.mu.Lock()
		if slices.ContainsFunc(w.host.removes[0], func(s string) bool { return strings.Contains(s, "ep-1@") }) {
			t.Errorf("the table was deleted while %v ran", w.host.removes[0])
		}
		for _, l := range w.host.loads[n:] {
			if len(l.rules.Supersede) != 0 {
				t.Errorf("deleted %v while %v ran", l.rules.Supersede, l.running)
			}
		}
		if fileExists(report) || fileExists(marker) || w.host.rules != nil {
			t.Errorf("after the isolation: report %t, marker %t, rules %v", fileExists(report), fileExists(marker), w.host.rules)
		}
		loads := len(w.host.loads)
		w.host.noLoad, w.host.names["cm.test"] = "nftables is missing", []netip.Addr{netip.MustParseAddr("10.0.0.7")}
		w.docker.mu.Unlock()
		time.Sleep(time.Hour)
		synctest.Wait()
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if st := w.fleet.Status(); st.IsolationProblem != "" {
			t.Errorf("a release without isolation reports %q", st.IsolationProblem)
		}
		if len(w.host.loads) != loads || len(w.host.removes) != 1 {
			t.Errorf("%d loads and %d deletions more", len(w.host.loads)-loads, len(w.host.removes)-1)
		}
	})
}

// TestIsolationTableGoesWithEverything: once nothing runs, the table goes,
// and a release without isolation on the same bridge runs without it.
func TestIsolationTableGoesWithEverything(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.host.rules != nil })
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("no table", 10*time.Minute, func() bool { return len(w.docker.containers) == 0 && w.host.rules == nil })
		b := isolatedSample("2")
		b.Isolation = nil
		g := w.want(b)
		// Otherwise version 1 may run again first, with its table.
		w.until("version 2 assigned", time.Minute, func() bool {
			s := w.agent.store.get()
			return s.Desired != nil && s.Desired.Generation == g
		})
		if err := w.agent.setPaused(false, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("version 2", 10*time.Minute, func() bool { return w.runs("ep", "2") })
		n := len(w.host.loads)
		time.Sleep(time.Hour)
		synctest.Wait()
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if len(w.host.removes) != 1 || len(w.host.removes[0]) != 0 || w.host.rules != nil || len(w.host.loads) != n {
			t.Errorf("deletions %v, rules %v, %d loads under version 2", w.host.removes, w.host.rules, len(w.host.loads)-n)
		}
	})
}

// TestIsolationStaysWhileJobsAreLeft: the table stays while containers of
// jobs that could not be removed run on.
func TestIsolationStaysWhileJobsAreLeft(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.job()
		w.docker.mu.Lock()
		w.docker.noRemove = true
		w.docker.mu.Unlock()
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("only the job left", 10*time.Minute, func() bool { return len(w.docker.containers) == 1 && w.docker.jobs() == 1 })
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		w.docker.mu.Lock()
		if len(w.host.removes) != 0 || w.host.rules == nil {
			t.Errorf("the table was deleted while %v ran", w.host.removes)
		}
		w.docker.noRemove = false
		w.docker.mu.Unlock()
		w.until("no table", 10*time.Minute, func() bool { return len(w.docker.containers) == 0 && w.host.rules == nil })
	})
}

// TestIsolationTableGoesAtStart: a table that an earlier run loaded goes when
// the agent starts and finds nothing isolated, and none goes on a machine that
// never had one.
func TestIsolationTableGoesAtStart(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.end()
		marker := tableMarker(w.cfg.stateDir)
		if len(w.host.removes) != 0 || fileExists(marker) {
			t.Fatalf("deleted a table that was never loaded: %v", w.host.removes)
		}
		// As an earlier run of an isolated release leaves it.
		if err := os.WriteFile(marker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		w.host.rules = &isolation.Rules{Bridges: []string{"htc-ep0"}}
		w.start(0)
		w.until("no table", 10*time.Minute, func() bool { return len(w.host.removes) == 1 && w.host.rules == nil })
		if fileExists(marker) {
			t.Error("the marker stays")
		}
	})
}

// TestIsolationStaysAfterLeaving: when the agent leaves its containers
// running, as for an update of itself, the report and the rules stay.
func TestIsolationStaysAfterLeaving(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(isolatedSample("1"))
		w.start(0)
		report := filepath.Join(w.cfg.runDir, "host", "isolation")
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && fileExists(report) })
		w.kill()
		time.Sleep(time.Minute)
		synctest.Wait()
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if !w.runs("ep", "1") || !fileExists(report) || w.host.rules == nil || len(w.host.removes) != 0 {
			t.Errorf("after leaving: ep runs %t, report %t, rules %t, deletions %d",
				w.runs("ep", "1"), fileExists(report), w.host.rules != nil, len(w.host.removes))
		}
	})
}

// TestIsolationAfterRestartWhileDraining: an agent that starts while an
// isolated release drains toward one without isolation keeps the isolation
// until the old containers are gone.
func TestIsolationAfterRestartWhileDraining(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.host.names["cm.test"] = []netip.Addr{netip.MustParseAddr("10.0.0.5")}
		g := w.want(isolatedSample("1"))
		w.start(0)
		report := filepath.Join(w.cfg.runDir, "host", "isolation")
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && fileExists(report) && w.settled(g) })
		w.job()
		w.want(sample("2"))
		w.until("ep 1 draining", time.Minute, func() bool {
			c := w.docker.running("ep")
			return c != nil && c.drained
		})
		w.kill()
		w.docker.mu.Lock()
		w.host.names["cm.test"] = []netip.Addr{netip.MustParseAddr("10.0.0.6")}
		w.docker.mu.Unlock()
		w.start(0)
		w.until("the new address while ep 1 drains", time.Minute, func() bool {
			return w.runs("ep", "1") && strings.Contains(isolation.Text(w.host.rules), "10.0.0.6") && fileExists(report)
		})
		w.finishJobs()
		w.until("version 2 and no table", 10*time.Minute, func() bool {
			return w.runs("ep", "2") && w.host.rules == nil && !fileExists(report)
		})
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		// Version 2 has no isolation: its ep is on Docker's bridge.
		for _, u := range w.host.uncovered("htc-ep0") {
			t.Error(u)
		}
	})
}

// TestIsolationGoesAfterTheNextReleaseStarts: a release without isolation
// that follows an isolated one may start before the old table is deleted. The
// table goes once nothing of the old release runs.
func TestIsolationGoesAfterTheNextReleaseStarts(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		hold := make(chan struct{})
		w.docker.mu.Lock()
		if on := w.host.running(); !slices.Contains(on, "ep "+image("ep-1")+" on htc-ep0") {
			t.Errorf("ep 1 is not seen on its bridge: %v", on)
		}
		w.host.holdRemove = hold
		w.docker.mu.Unlock()
		w.want(sample("2"))
		w.until("version 2 before the deletion", 10*time.Minute, func() bool {
			return w.runs("ep", "2") && w.host.rules != nil && len(w.host.removes) == 0
		})
		close(hold)
		w.until("no table", 10*time.Minute, func() bool { return len(w.host.removes) == 1 && w.host.rules == nil })
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		gone := w.host.removes[0]
		if !slices.ContainsFunc(gone, func(s string) bool { return strings.Contains(s, "ep-2@") }) ||
			slices.ContainsFunc(gone, func(s string) bool { return strings.Contains(s, "ep-1@") }) {
			t.Errorf("deleted while %v ran", gone)
		}
		for _, u := range w.host.uncovered("htc-ep0") {
			t.Error(u)
		}
	})
}

// TestIsolationFirstRulesHaveTheirHosts: the first rules of a new release
// have the addresses of its own hosts.
func TestIsolationFirstRulesHaveTheirHosts(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.host.names["cm.test"] = []netip.Addr{netip.MustParseAddr("10.0.0.5")}
		w.host.names["cm2.test"] = []netip.Addr{netip.MustParseAddr("10.0.0.7")}
		w.host.slow["cm2.test"] = 2 * isolation.Check // passes come meanwhile
		w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") })
		n := len(w.host.loads)
		b := isolatedSample("2")
		b.Isolation.Zones[0].Reach[1].Host = "cm2.test"
		w.want(b)
		w.until("version 2", 10*time.Minute, func() bool { return w.runs("ep", "2") })
		w.docker.mu.Lock()
		defer w.docker.mu.Unlock()
		if len(w.host.loads) == n {
			t.Fatal("no rules for version 2")
		}
		for _, l := range w.host.loads[n:] {
			if !strings.Contains(isolation.Text(l.rules), "10.0.0.7") {
				t.Errorf("rules without cm2.test's address while %v ran", l.running)
			}
		}
	})
}

// TestIsolationLookupOfAnotherWant: a lookup made for what was wanted before
// is not kept.
func TestIsolationLookupOfAnotherWant(t *testing.T) {
	a := &isolated{key: "a", releases: []isolatedRelease{{key: "a", rel: isolatedSample("1")}}}
	b := &isolated{key: "b", releases: []isolatedRelease{{key: "b", rel: isolatedSample("2")}}}
	i := &isolator{names: map[string][]netip.Addr{}, changed: make(chan struct{}, 1), wake: func() {}}
	i.lookup = func(context.Context, string) []netip.Addr {
		i.set(b) // while a's lookup is under way
		return []netip.Addr{netip.MustParseAddr("10.0.0.5")}
	}
	i.set(a)
	if i.lookUp(t.Context()) || i.looked != nil || len(i.names) != 0 {
		t.Fatalf("kept a lookup for a: looked %v, names %v", i.looked, i.names)
	}
	i.lookup = func(context.Context, string) []netip.Addr { return []netip.Addr{netip.MustParseAddr("10.0.0.6")} }
	if !i.lookUp(t.Context()) || i.looked != b || !slices.Equal(i.names["cm.test"], []netip.Addr{netip.MustParseAddr("10.0.0.6")}) {
		t.Errorf("looked %v, names %v", i.looked, i.names)
	}
}

// TestIsolationSpecOfTwoReleases: the goal's zone wins on a shared bridge, the
// names of zones stay unique, each release reaches its pool, and only the
// goal supersedes.
func TestIsolationSpecOfTwoReleases(t *testing.T) {
	a, b, c := isolatedSample("1"), isolatedTwo(), isolatedSample("3")
	b.Isolation.Zones[0].Reach[1].Host = "cm2.test"
	b.Isolation.Supersedes = []string{"inet htc_other"}
	names := map[string][]netip.Addr{"cm.test": {netip.MustParseAddr("10.0.0.5")}, "cm2.test": {netip.MustParseAddr("10.0.0.7")}}
	want := &isolated{key: "a", supersede: true, releases: []isolatedRelease{{"a", a}, {"b", b}, {"c", c}}}
	spec, err := specOf(want, names, isolation.Network{Gateways: []isolation.Gateway{{Interface: "eth0", Addr: netip.MustParseAddr("192.168.1.1")}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var zones []string
	for _, z := range spec.Zones {
		zones = append(zones, z.Name+" "+strings.Join(z.Bridges, ","))
	}
	if !slices.Equal(zones, []string{"ep htc-ep0", "ep-2 htc-ep1"}) || !slices.Equal(spec.Supersede, []string{"inet chtc_spark"}) {
		t.Errorf("zones %v, supersede %v", zones, spec.Supersede)
	}
	r, err := isolation.Compile(spec)
	if err != nil {
		t.Fatal(err)
	}
	if text := isolation.Text(r); !strings.Contains(text, "10.0.0.5") || !strings.Contains(text, "10.0.0.7") {
		t.Errorf("a pool is not reached:\n%s", text)
	}
	want.key, want.supersede = "", false
	if spec, err = specOf(want, names, isolation.Network{}, nil); err != nil || len(spec.Supersede) != 0 {
		t.Errorf("without the goal: supersede %v, %v", spec.Supersede, err)
	}
}

// TestIsolationTrialFails: a new release whose isolation does not come into
// effect fails after isolationTrial, and the previous one returns.
func TestIsolationTrialFails(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.docker.mu.Lock()
		w.host.noLoad = "nftables is missing"
		w.docker.mu.Unlock()
		switched := time.Now()
		w.want(isolatedSample("2"))
		w.until("a rollback", 10*time.Minute, func() bool { return w.fleet.Status().RolledBack })
		if d := time.Since(switched); d < isolationTrial || d > isolationTrial+time.Minute {
			t.Errorf("gave up after %s", d)
		}
		w.until("version 1 again", 10*time.Minute, func() bool {
			st := w.fleet.Status()
			return w.runs("ep", "1") && st.IsolationProblem == "" && strings.Contains(st.Refused, "nftables is missing")
		})
	})
}

// TestIsolationTrialFailsWhereImpossible: on a host that cannot isolate at
// all, a new release with isolation fails at once.
func TestIsolationTrialFailsWhereImpossible(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.docker.mu.Lock()
		w.host.noLoadErr = fmt.Errorf("loading: %w", isolation.ErrUnsupported)
		w.docker.mu.Unlock()
		switched := time.Now()
		w.want(isolatedSample("2"))
		w.until("a rollback", 10*time.Minute, func() bool { return w.fleet.Status().RolledBack })
		if d := time.Since(switched); d >= isolationTrial/2 {
			t.Errorf("gave up after %s", d)
		}
		w.until("version 1 again", 10*time.Minute, func() bool { return w.runs("ep", "1") })
	})
}

// stopAllOf runs stopAll as htc-zygote remove does, after the agent.
func stopAllOf(w *world) error {
	err := stopAll(w.t.Context(), w.cfg, &session{fakeDocker: w.docker, dead: make(chan struct{})}, true, w.host)
	// stopAll removes the network without its driver, which the fake
	// Docker refuses to let pass.
	w.docker.problems = slices.DeleteFunc(w.docker.problems, func(p string) bool { return p == "network jobs removed without vpn" })
	return err
}

func TestStopAllDeletesTheTable(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.host.rules != nil })
		w.kill()
		if err := stopAllOf(w); err != nil {
			t.Fatal(err)
		}
		if len(w.host.removes) != 1 || len(w.host.removes[0]) != 0 || fileExists(tableMarker(w.cfg.stateDir)) {
			t.Errorf("deletions %v, marker %t", w.host.removes, fileExists(tableMarker(w.cfg.stateDir)))
		}
	})
}

func TestStopAllWithoutATable(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		running(w)
		w.kill()
		w.host.noRemove = "nf_tables is not in this kernel"
		if err := stopAllOf(w); err != nil {
			t.Fatal(err)
		}
		if len(w.host.removes) != 0 {
			t.Errorf("deletions %v", w.host.removes)
		}
	})
}

func TestStopAllKeepsTheTableOfWhatRuns(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.host.rules != nil })
		w.kill()
		w.docker.noStop = "the container cannot be stopped"
		err := stopAllOf(w)
		if err == nil || !strings.Contains(err.Error(), "cannot be stopped") || !strings.Contains(err.Error(), "isolation table stays") {
			t.Errorf("error %v", err)
		}
		if len(w.host.removes) != 0 || w.host.rules == nil || !fileExists(tableMarker(w.cfg.stateDir)) {
			t.Errorf("deletions %v, marker %t", w.host.removes, fileExists(tableMarker(w.cfg.stateDir)))
		}
	})
}

// TestIsolationTrialSurvivesABriefFailure: a new release fails only when its
// isolation has been out of effect, with a problem, for isolationTrial without
// a break, however long its trial has lasted.
func TestIsolationTrialSurvivesABriefFailure(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.job()
		w.want(isolatedTwo())
		w.until("version 2's rules while ep 1 drains", time.Minute, func() bool {
			c := w.docker.running("ep")
			return c != nil && c.drained && w.host.rules != nil && slices.Contains(w.host.rules.Bridges, "htc-ep1")
		})
		time.Sleep(5 * time.Minute)
		lose := func(why string) {
			w.docker.mu.Lock()
			w.host.rules, w.host.noLoad = nil, why
			w.docker.mu.Unlock()
		}
		lose("netlink: device or resource busy")
		time.Sleep(6 * time.Second)
		w.docker.mu.Lock()
		w.host.noLoad = ""
		w.docker.mu.Unlock()
		w.until("the rules back", time.Minute, func() bool { return w.host.rules != nil })
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if st := w.fleet.Status(); st.RolledBack {
			t.Fatalf("rolled back after a brief failure: %s", st.Refused)
		}
		lose("nftables is gone")
		lost := time.Now()
		w.until("a rollback", 10*time.Minute, func() bool { return w.fleet.Status().RolledBack })
		if d := time.Since(lost); d < isolationTrial || d > isolationTrial+time.Minute {
			t.Errorf("gave up %s after the rules were lost", d)
		}
		w.docker.mu.Lock()
		w.host.noLoad = ""
		w.docker.mu.Unlock()
		w.finishJobs()
	})
}

// TestIsolationTableDeletionRetried: a deletion of the table that fails is
// tried again, and its failure is the isolation problem meanwhile.
func TestIsolationTableDeletionRetried(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.docker.mu.Lock()
		w.host.noRemove = "netlink: operation not permitted"
		w.docker.mu.Unlock()
		if err := w.agent.setPaused(true, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("the failure reported", 10*time.Minute, func() bool {
			return len(w.docker.containers) == 0 && strings.Contains(w.fleet.Status().IsolationProblem, "operation not permitted")
		})
		w.docker.mu.Lock()
		if w.host.rules == nil {
			t.Error("the table went")
		}
		w.host.noRemove = ""
		w.docker.mu.Unlock()
		w.until("the table deleted", time.Minute, func() bool {
			return w.host.rules == nil && len(w.host.removes) == 1 && w.fleet.Status().IsolationProblem == ""
		})
		if fileExists(tableMarker(w.cfg.stateDir)) {
			t.Error("the marker stays")
		}
		b := isolatedSample("2")
		b.Isolation = nil
		w.want(b)
		if err := w.agent.setPaused(false, "uid:1000"); err != nil {
			t.Fatal(err)
		}
		w.until("version 2 without the table", 10*time.Minute, func() bool { return w.runs("ep", "2") && w.host.rules == nil })
	})
}

// TestIsolationDeletionFailureIsNotTheNextOnes: a deletion of the table that
// failed does not count against the isolation of a release that comes next,
// however long its hosts take to look up.
func TestIsolationDeletionFailureIsNotTheNextOnes(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		g := w.want(isolatedSample("1"))
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") && w.settled(g) })
		w.docker.mu.Lock()
		w.host.noRemove = "busy"
		w.host.names["cm3.test"] = []netip.Addr{netip.MustParseAddr("10.0.0.8")}
		w.host.slow["cm3.test"] = 3 * time.Minute
		w.docker.mu.Unlock()
		plain := isolatedSample("2")
		plain.Isolation = nil
		g = w.want(plain)
		w.until("version 2 with the deletion failing", 10*time.Minute, func() bool {
			return w.runs("ep", "2") && w.settled(g) && strings.Contains(w.fleet.Status().IsolationProblem, "busy")
		})
		v3 := isolatedSample("3")
		v3.Isolation.Zones[0].Reach[1].Host = "cm3.test"
		w.want(v3)
		w.until("version 3 or a rollback", 15*time.Minute, func() bool {
			return w.fleet.Status().RolledBack || w.runs("ep", "3") && strings.Contains(isolation.Text(w.host.rules), "10.0.0.8")
		})
		if st := w.fleet.Status(); st.RolledBack {
			t.Errorf("rolled back: %s", st.Refused)
		}
	})
}
