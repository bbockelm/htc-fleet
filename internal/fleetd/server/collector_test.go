package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/internal/fleetd/mint"
)

// fleetIdentity is htc-fleetd's at the collector: outside the pool's trust
// domain, and allowed DAEMON there only.
const fleetIdentity = "fleetd@fleet-collector.example.org"

// TestAdvertiseToCollector advertises to HTCondor's collector, with a token
// of the pool's for an identity that only the collector allows.
func TestAdvertiseToCollector(t *testing.T) {
	if testing.Short() {
		t.Skip("starts HTCondor")
	}
	if _, err := exec.LookPath("condor_status"); err != nil {
		t.Skip("no condor_status")
	}
	pool := htcondor.SetupCondorHarnessWithConfig(t, "DAEMON_LIST = MASTER, COLLECTOR\nCOLLECTOR.ALLOW_DAEMON = "+fleetIdentity+"\n")

	// A signing key that the collector reads, and tokens made with it.
	key := filepath.Join(pool.GetPasswordDir(), "fleetcm")
	must(t, mint.CreateKey(key))
	tokens := func(identity string) string {
		m := &mint.Minter{KeyFile: key, TrustDomain: pool.GetTrustDomain(), Identity: "{host}@fleet-collector.example.org",
			Scopes: []string{"DAEMON"}, Lifetime: time.Hour}
		tok, err := m.Mint(identity)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		must(t, os.WriteFile(filepath.Join(dir, "collector"), []byte(tok.Raw+"\n"), 0o600))
		return dir
	}
	condorConfig := filepath.Join(t.TempDir(), "condor_config")
	must(t, os.WriteFile(condorConfig, []byte("SEC_CLIENT_AUTHENTICATION_METHODS = IDTOKENS\n"), 0o600))

	f := newFleet(t, withPools)
	olive, stan := f.owner(), f.staff()
	here, there := f.joined(olive, "here"), f.joined(olive, "there")
	stan.post("/machines/"+there.Token.HostID+"/profile", map[string]any{"profile": "there"})
	reportWith(f, here, nil)
	reportWith(f, there, nil)

	advertiserFor := func(tokenDir string) (*advertiser, func() []error) {
		cfg := *f.srv.cfg
		cfg.Audit.CondorConfig = condorConfig
		cfg.Advertise = config.Advertise{Collectors: []string{pool.GetCollectorAddr()}, Interval: config.Duration(5 * time.Minute), TokenDir: tokenDir}
		a, err := newAdvertiser(f.srv, &cfg)
		if err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var all []error
		send := a.send
		a.send = func(ctx context.Context, ads []*classad.ClassAd, cmd commands.CommandType) []error {
			errs := send(ctx, ads, cmd)
			mu.Lock()
			defer mu.Unlock()
			all = append(all, errs...)
			return errs
		}
		return a, func() []error {
			mu.Lock()
			defer mu.Unlock()
			out := all
			all = nil
			return out
		}
	}
	status := func(myType string) []string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "condor_status", "-any", "-constraint", `MyType == "`+myType+`"`, //nolint:gosec // the test's own arguments
			"-af", "Name", "FleetState", "ClassAdLifetime", "FleetPool")
		cmd.Env = append(os.Environ(), "CONDOR_CONFIG="+pool.GetConfigFile())
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("condor_status: %v\n%s", err, out)
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if lines[0] == "" {
			return nil
		}
		slices.Sort(lines)
		return lines
	}
	waitFor := func(myType string, want []string) {
		t.Helper()
		var got []string
		for range 50 {
			if got = status(myType); slices.Equal(got, want) {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		pool.PrintCollectorLog()
		t.Fatalf("the collector has %q, want %q", got, want)
	}

	// Another identity of the pool's is refused.
	other, _ := advertiserFor(tokens("other"))
	other.round(t.Context(), true)
	time.Sleep(time.Second)
	if got := status(HostAdType); len(got) != 0 {
		t.Fatalf("another identity advertised %q", got)
	}

	a, errs := advertiserFor(tokens("fleetd"))
	a.round(t.Context(), true)
	for _, err := range errs() {
		if err != nil {
			t.Fatal(err)
		}
	}
	waitFor(HostAdType, []string{here.Token.HostID + " running 900 undefined"})
	waitFor(SelfAdType, []string{fleetAddr + " undefined 900 undefined"})

	olive.post("/machines/"+here.Token.HostID+"/revoke", map[string]any{})
	a.round(t.Context(), false)
	for _, err := range errs() {
		if err != nil {
			t.Fatal(err)
		}
	}
	waitFor(HostAdType, nil)
}
