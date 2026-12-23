package agent

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/server"
	fleetstore "github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/release"
)

// realFleet puts the service itself in the place of the world's. It assigns r
// to the machine, which belongs to Olive. The function returned reads the web
// API as her.
func (w *world) realFleet(r *release.Release) func(path string, out any) {
	t := w.t
	t.Helper()
	repo := t.TempDir()
	write := func(name string, v any) {
		data, err := json.Marshal(v)
		if err == nil {
			err = os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o700)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(repo, name), data, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	write("releases/1.json", w.signed(r))
	write("profiles/default.json", map[string]any{"release": r.Name + "/" + r.Version})
	write("fleet.json", map[string]any{"default_profile": "default"})
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-q", "-m", "x"}} {
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.org", //nolint:gosec // a test's own arguments
			"-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("client-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		DataDir: t.TempDir(), PublicURL: w.cfg.Service, Git: config.Git{Repository: repo}, ReleaseKeys: w.cfg.ReleaseKeys,
		OIDC: config.OIDC{Issuer: "https://idp.test", ClientID: "fleet", ClientSecretFile: secret, StaffGroups: []string{"staff"}, EnrollGroups: []string{"members"}},
	}
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(t.Context(), cfg, server.Options{Logger: slog.New(slog.NewTextHandler(t.Output(), nil)), PollInterval: 1000 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
	})
	srv.Sync(t.Context())

	db, err := fleetstore.Open(filepath.Join(cfg.DataDir, fleetstore.FileName), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.UseKeys(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	olive := fleetstore.Actor{Principal: "https://idp.test,olive", Name: "Olive"}
	key, err := PublicKey(w.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Register(t.Context(), olive, key, "one", "default"); err != nil {
		t.Fatal(err)
	}
	groups := []string{"members"}
	session, err := db.CreateSession(t.Context(), olive, groups, fleetstore.Sent{Groups: groups})
	if err != nil {
		t.Fatal(err)
	}
	w.service = srv.Handler()
	return func(path string, out any) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, cfg.PublicURL+"/web/v1"+path, nil)
		req.AddCookie(&http.Cookie{Name: "__Host-fleet_session", Value: session}) //nolint:gosec // a request's cookie
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
}

// From a component's report to the numbers on its owner's page, through the
// service itself.
func TestContributionReachesTheOwner(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		read := w.realFleet(reporting())
		w.reportOut("JobsDone = 0\n")
		w.start(0)
		w.until("version 1", 10*time.Minute, func() bool { return w.runs("ep", "1") })
		time.Sleep(2 * time.Minute) // on trial
		w.activity(StateReady)
		time.Sleep(time.Hour)
		w.reportOut("CpusBusy = 1\nJobsDone = 1\nBytesIn = 5000\n")
		w.activity(StateWorking)
		time.Sleep(2 * time.Hour)
		w.kill()
		w.start(0)
		w.reportOut("JobsDone = 3\nJobsCut = 1\nBytesIn = 7000\nJobsBlockedBy = owner\n")
		w.activity(StateOwner)
		time.Sleep(30 * time.Minute)
		synctest.Wait()

		type totals struct {
			States         map[string]int64
			CPUCoreSeconds int64 `json:"cpu_core_s"`
			JobsDone       int64 `json:"jobs_done"`
			JobsCut        int64 `json:"jobs_cut"`
		}
		var list struct {
			Machines []struct {
				ID     string
				Now    struct{ State, Why string }
				Totals totals
			}
		}
		read("/machines/activity?period=24h", &list)
		if len(list.Machines) != 1 {
			t.Fatalf("machines %+v", list)
		}
		m := list.Machines[0]
		near := func(what string, got int64, want time.Duration) {
			t.Helper()
			if off := time.Duration(got)*time.Second - want; off.Abs() > 4*time.Minute {
				t.Errorf("%s: %v, want about %v", what, time.Duration(got)*time.Second, want)
			}
		}
		near("ready", m.Totals.States[StateReady], time.Hour)
		near("working", m.Totals.States[StateWorking], 2*time.Hour)
		near("cores", m.Totals.CPUCoreSeconds, 2*time.Hour)
		near("owner", m.Totals.States[StateOwner], 30*time.Minute)
		if m.Now.State != StateOwner || m.Now.Why != "the owner is using the machine" || m.Totals.JobsDone != 3 || m.Totals.JobsCut != 1 {
			t.Errorf("machine %+v", m)
		}
		var one struct {
			Spans []struct{ State string }
			Hours []totals
		}
		read("/machines/"+m.ID+"/activity?period=24h", &one)
		if n := len(one.Spans); n < 3 || one.Spans[n-1].State != StateOwner || one.Spans[n-2].State != StateWorking || one.Spans[n-3].State != StateReady {
			t.Errorf("spans %+v", one.Spans)
		}
		var jobs int64
		for _, h := range one.Hours {
			jobs += h.JobsDone
		}
		if jobs != 3 {
			t.Errorf("%d jobs by the hour", jobs)
		}
		if _, n := w.agent.sampler.spool.waiting(); n > 2 {
			t.Errorf("%d records wait", n)
		}
	})
}
