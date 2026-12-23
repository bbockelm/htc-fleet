package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/internal/collectorrelay"
	"github.com/bbockelm/htc-fleet/release"
)

// The slot of a Mac whose jobs' directory HTCondor refused, as the collector had it.
func brokenSlot() map[string]any {
	return map[string]any{"State": "Owner", "Activity": "Idle", "Cpus": 0.0, "GPUs": 1.0,
		"SlotBrokenReason": "Execute directory /private/var/htc-mac/execute is invalid"}
}

func idleSlot() map[string]any {
	return map[string]any{"State": "Unclaimed", "Activity": "Idle", "Cpus": 12.0, "GPUs": 1.0}
}

func busySlot(activity string) map[string]any {
	return map[string]any{"State": "Claimed", "Activity": activity, "Cpus": 12.0, "GPUs": 1.0}
}

func TestReport(t *testing.T) {
	away := guardSeen{fresh: true, ready: true, idle: 3600}
	for _, tc := range []struct {
		name      string
		ads       []map[string]any
		err       error
		relay     string
		seen      guardSeen
		free      int64
		whileIn   bool
		blockedBy []string
		reason    string
		cpus      int64
		gpus      int64
	}{
		{name: "ready", ads: []map[string]any{idleSlot()}, seen: away, free: 50000},
		{name: "a job runs", ads: []map[string]any{busySlot("Busy")}, seen: away, free: 50000, cpus: 12, gpus: 1},
		{name: "a job leaves", ads: []map[string]any{busySlot("Retiring")}, seen: guardSeen{fresh: true, back: true},
			blockedBy: []string{"owner"}, reason: "somebody is using this Mac", cpus: 12, gpus: 1},
		{name: "a claimed slot without a job", ads: []map[string]any{busySlot("Idle")}, seen: away, free: 50000},
		{name: "broken slot", ads: []map[string]any{brokenSlot()}, seen: guardSeen{fresh: true, back: true, loggedIn: true},
			blockedBy: []string{"fault"}, reason: "HTCondor cannot use this Mac: Execute directory /private/var/htc-mac/execute is invalid"},
		{name: "broken slot while away", ads: []map[string]any{idleSlot(), brokenSlot()}, seen: away, free: 50000,
			blockedBy: []string{"fault"}, reason: "HTCondor cannot use this Mac: Execute directory /private/var/htc-mac/execute is invalid"},
		{name: "owner back", ads: []map[string]any{idleSlot()}, seen: guardSeen{fresh: true, back: true},
			blockedBy: []string{"owner"}, reason: "somebody is using this Mac"},
		{name: "logged in", ads: []map[string]any{idleSlot()}, seen: guardSeen{fresh: true, back: true, loggedIn: true},
			blockedBy: []string{"owner"}, reason: "somebody is logged in"},
		{name: "logged in, allowed", ads: []map[string]any{idleSlot()}, seen: guardSeen{fresh: true, back: true, loggedIn: true}, whileIn: true,
			blockedBy: []string{"owner"}, reason: "somebody is using this Mac"},
		{name: "not unused for long enough", ads: []map[string]any{idleSlot()}, seen: guardSeen{fresh: true, idle: 300}, free: 50000,
			blockedBy: []string{"owner"}, reason: "jobs start once this Mac has been unused for 15 minutes; it has been for 5 minutes"},
		{name: "unused for just long enough, little disk", ads: []map[string]any{idleSlot()}, seen: guardSeen{fresh: true, idle: 900}, free: 9999,
			blockedBy: []string{"disk"}, reason: "9999 MB of disk is free for jobs; they need 10000 MB"},
		{name: "metered", ads: []map[string]any{idleSlot()}, seen: guardSeen{fresh: true, idle: 3600, metered: true}, free: 50000,
			blockedBy: []string{"metered"}, reason: "the network is metered"},
		{name: "a job runs on, metered", ads: []map[string]any{busySlot("Busy")}, seen: guardSeen{fresh: true, idle: 3600, metered: true}, free: 50000,
			blockedBy: []string{"metered"}, reason: "the network is metered", cpus: 12, gpus: 1},
		{name: "metered, not unused for long enough", ads: []map[string]any{idleSlot()}, seen: guardSeen{fresh: true, idle: 300, metered: true}, free: 50000,
			blockedBy: []string{"owner"}, reason: "jobs start once this Mac has been unused for 15 minutes; it has been for 5 minutes"},
		{name: "an empty reason", ads: []map[string]any{{"State": "Unclaimed", "Activity": "Idle", "SlotBrokenReason": ""}}, seen: away, free: 50000},
		{name: "little disk", ads: []map[string]any{idleSlot()}, seen: guardSeen{fresh: true, idle: 3600}, free: 9999,
			blockedBy: []string{"disk"}, reason: "9999 MB of disk is free for jobs; they need 10000 MB"},
		{name: "not ready otherwise", ads: []map[string]any{idleSlot()}, seen: guardSeen{fresh: true, idle: 3600}, free: 10000,
			blockedBy: []string{"starting"}, reason: "this Mac is getting ready for jobs"},
		{name: "no guard", ads: []map[string]any{idleSlot()}, seen: guardSeen{back: true},
			blockedBy: []string{"unseen"}, reason: "whether somebody uses this Mac cannot be seen"},
		{name: "no startd", err: errNoStartd, seen: away, blockedBy: []string{"fault"}, reason: "HTCondor has not started"},
		{name: "no startd, and why", err: noStartd{why: "the startd exited with status 4"}, seen: away,
			blockedBy: []string{"fault"}, reason: "HTCondor has not started: the startd exited with status 4"},
		{name: "no answer", err: errors.New("condor_status: exit status 1: timed out"), seen: away,
			blockedBy: []string{"fault"}, reason: "HTCondor does not answer"},
		{name: "no slots", ads: []map[string]any{}, seen: away, blockedBy: []string{"fault"}, reason: "HTCondor offers nothing of this Mac"},
		{name: "the collector refuses", ads: []map[string]any{idleSlot()}, relay: "the pool's collector refuses", seen: guardSeen{fresh: true, back: true},
			blockedBy: []string{"fault"}, reason: "the pool's collector refuses"},
		{name: "the collector refuses a running job's ads", ads: []map[string]any{busySlot("Busy")}, relay: "the pool's collector refuses", seen: away, free: 50000,
			blockedBy: []string{"fault"}, reason: "the pool's collector refuses", cpus: 12, gpus: 1},
		{name: "a broken slot before the collector", ads: []map[string]any{brokenSlot()}, relay: "the pool's collector refuses", seen: away,
			blockedBy: []string{"fault"}, reason: "HTCondor cannot use this Mac: Execute directory /private/var/htc-mac/execute is invalid"},
	} {
		c := &config{IdleSeconds: 900, FreeDiskMB: 10000, WhileLoggedIn: tc.whileIn}
		text := judgeReport(c, tc.ads, tc.err, tc.relay, tc.seen, tc.free).String()
		got, err := release.ParseReport(text)
		if err != nil {
			t.Errorf("%s: %v\n%s", tc.name, err, text)
			continue
		}
		want := release.Report{JobsBlockedBy: tc.blockedBy, JobsReason: tc.reason, CpusBusy: tc.cpus, GpusBusy: tc.gpus}
		if !slices.Equal(got.JobsBlockedBy, want.JobsBlockedBy) || got.JobsReason != want.JobsReason ||
			got.CpusBusy != want.CpusBusy || got.GpusBusy != want.GpusBusy {
			t.Errorf("%s: %+v, want %+v\n%s", tc.name, got, want, text)
		}
	}
}

// What HTCondor says goes into the report as one line, whatever it holds.
func TestReportQuotesHTCondor(t *testing.T) {
	ad := brokenSlot()
	ad["SlotBrokenReason"] = "a \"quoted\"\nreason"
	text := judgeReport(&config{}, []map[string]any{ad}, nil, "", guardSeen{}, 0).String()
	got, err := release.ParseReport(text)
	if err != nil || got.JobsReason != "HTCondor cannot use this Mac: a 'quoted' reason" {
		t.Errorf("%+v %v\n%s", got, err, text)
	}
}

func TestRelayTrouble(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	well := func() collectorrelay.State {
		return collectorrelay.State{Started: ago(time.Hour), Updated: ago(30 * time.Second),
			Received: map[string]time.Time{collectorrelay.FamilyStartd: ago(time.Minute), collectorrelay.FamilyMaster: ago(4 * time.Minute)},
			Upstreams: []collectorrelay.UpstreamState{{Address: "cm.example.org:9618", Ads: map[string]collectorrelay.AdState{
				collectorrelay.FamilyStartd: {LastSuccess: ago(time.Minute)}, collectorrelay.FamilyMaster: {LastSuccess: ago(4 * time.Minute)}}}}}
	}
	failing := func(family string, since time.Duration) func(*collectorrelay.State) {
		return func(s *collectorrelay.State) {
			s.Upstreams[0].Ads[family] = collectorrelay.AdState{Failures: 3, FailingSince: ago(since),
				LastError: "cm.example.org:9618 did not accept UPDATE_STARTD_AD: permission denied"}
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*collectorrelay.State)
		err    error
		want   string
	}{
		{name: "well", change: func(*collectorrelay.State) {}},
		{name: "no file", err: os.ErrNotExist, want: "the collector relay has not started"},
		{name: "unreadable", err: errors.New("bad"), want: "the collector relay's state cannot be read"},
		{name: "stale", change: func(s *collectorrelay.State) { s.Updated = ago(10 * time.Minute) },
			want: "the collector relay has not run since 2026-12-23 11:50Z"},
		{name: "a failure just now", change: failing(collectorrelay.FamilyStartd, time.Minute)},
		{name: "refused", change: failing(collectorrelay.FamilyStartd, 5*time.Minute),
			want: "the pool's collector cm.example.org:9618 has not taken the startd's ads since 2026-12-23 11:55Z: cm.example.org:9618 did not accept UPDATE_STARTD_AD: permission denied"},
		{name: "the master's refused", change: failing(collectorrelay.FamilyMaster, 5*time.Minute),
			want: "the pool's collector cm.example.org:9618 has not taken the master's ads since 2026-12-23 11:55Z: cm.example.org:9618 did not accept UPDATE_STARTD_AD: permission denied"},
		{name: "a quiet startd", change: func(s *collectorrelay.State) { s.Received[collectorrelay.FamilyStartd] = ago(30 * time.Minute) },
			want: "the startd has sent no ads since 2026-12-23 11:30Z"},
		{name: "a startd that never sent", change: func(s *collectorrelay.State) { delete(s.Received, collectorrelay.FamilyStartd) },
			want: "the startd has sent no ads since 2026-12-23 11:00Z"},
		{name: "a new relay", change: func(s *collectorrelay.State) { s.Started, s.Received = ago(time.Minute), nil }},
	} {
		st := collectorrelay.State{}
		if tc.change != nil {
			st = well()
			tc.change(&st)
		}
		if got := relayTrouble(st, tc.err, now); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestReadSeen(t *testing.T) {
	file := filepath.Join(t.TempDir(), "owner")
	now := time.Now()
	if s := readSeen(file, now); s.fresh {
		t.Errorf("without the guard's report: %+v", s)
	}
	writeFile(t, file, "OwnerIdleSeconds = 1200\nOwnerBack = false\nOwnerLoggedIn = true\nMacReady = true\nJobMemoryMb = 0\nGuardTime = 1\n", 0o644)
	if s := readSeen(file, now); s != (guardSeen{fresh: true, loggedIn: true, ready: true, idle: 1200}) {
		t.Errorf("away: %+v", s)
	}
	writeFile(t, file, "OwnerIdleSeconds = 0\nOwnerBack = true\nOwnerLoggedIn = false\nMacReady = false\n", 0o644)
	if s := readSeen(file, now); s != (guardSeen{fresh: true, back: true}) {
		t.Errorf("back: %+v", s)
	}
	writeFile(t, file, "OwnerIdleSeconds = 1200\nOwnerBack = false\nOwnerLoggedIn = false\nNetworkMetered = true\nMacReady = false\n", 0o644)
	if s := readSeen(file, now); s != (guardSeen{fresh: true, metered: true, idle: 1200}) {
		t.Errorf("metered: %+v", s)
	}
	if s := readSeen(file, time.Now().Add(10*time.Second)); s.fresh {
		t.Errorf("a report of 10 seconds ago: %+v", s)
	}
}

// fakeCondor is a package's directory with tools that stand in for
// HTCondor's: condor_config_val names the startd's address file, and
// condor_status records its arguments and prints what is in status.json.
func fakeCondor(t *testing.T) (dir string) {
	t.Helper()
	dir = t.TempDir()
	bin := filepath.Join(dir, "condor", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil { //nolint:gosec // as the package has it
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(bin, "condor_config_val"), "#!/bin/sh\n[ \"$CONDOR_CONFIG\" = "+dir+"/etc/condor_config ] || exit 1\n"+
		"case \"$*\" in\n"+
		"STARTD_ADDRESS_FILE) echo "+dir+"/startd_address;;\n"+
		"'MASTER_LOG STARTD_LOG') echo "+dir+"/MasterLog; echo "+dir+"/StartLog;;\n"+
		"*) exit 1;;\nesac\n", 0o755)
	writeFile(t, filepath.Join(bin, "condor_status"), "#!/bin/sh\necho \"$@\" > "+dir+"/args\ncat "+dir+"/status.json\n", 0o755)
	return dir
}

func TestReportAsksTheStartd(t *testing.T) {
	dir := fakeCondor(t)
	tools := condorTools{dir: dir}
	if _, err := tools.slots(t.Context()); !errors.Is(err, errNoStartd) || errors.As(err, new(noStartd)) {
		t.Errorf("without the startd's address: %v", err)
	}
	writeFile(t, filepath.Join(dir, "MasterLog"), "12/22/26 17:30:32 The STARTD (pid 4242) exited with status 4\n", 0o600)
	writeFile(t, filepath.Join(dir, "StartLog"), "12/22/26 17:30:32 ERROR \"no\" at line 1 in file x.cpp\n", 0o600)
	var e noStartd
	if _, err := tools.slots(t.Context()); !errors.Is(err, errNoStartd) || !errors.As(err, &e) ||
		!strings.HasPrefix(e.why, "the startd exited with status 4 at ") || !strings.HasSuffix(e.why, `; its last error: ERROR "no" at line 1 in file x.cpp`) {
		t.Errorf("without the startd's address, with the logs: %v", err)
	}
	address := "<192.168.1.5:9618?addrs=192.168.1.5-9618&sock=startd_1_2>"
	writeFile(t, filepath.Join(dir, "startd_address"), address+"\n$CondorVersion: 25.0.0 $\n", 0o644)
	writeFile(t, filepath.Join(dir, "status.json"), `[{"State": "Owner", "Cpus": 0, "GPUs": 1,
		"SlotBrokenReason": "Execute directory /private/var/htc-mac/execute is invalid"}]`, 0o644)
	ads, err := tools.slots(t.Context())
	if err != nil || len(ads) != 1 || ads[0]["SlotBrokenReason"] != "Execute directory /private/var/htc-mac/execute is invalid" {
		t.Errorf("%v %v", ads, err)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args")) //nolint:gosec // the test's own file
	if want := "-direct " + address + " -json -attributes State,Activity,Cpus,GPUs,SlotBrokenReason\n"; string(args) != want {
		t.Errorf("condor_status %s, want %s", args, want)
	}
	writeFile(t, filepath.Join(dir, "status.json"), "", 0o644)
	if ads, err := tools.slots(t.Context()); err != nil || len(ads) != 0 {
		t.Errorf("without slots: %v %v", ads, err)
	}
	writeFile(t, filepath.Join(dir, "status.json"), "not JSON", 0o644)
	if _, err := tools.slots(t.Context()); err == nil || errors.Is(err, errNoStartd) {
		t.Errorf("with output that is not JSON: %v", err)
	}
}

// logAt is a time as HTCondor's logs have it.
func logAt(t time.Time) string { return t.In(time.Local).Format("01/02/06 15:04:05") + " " }

// The master's log and the startd's say why the startd does not run.
func TestStartdTrouble(t *testing.T) {
	at := time.Date(2026, 12, 22, 17, 30, 31, 0, time.UTC)
	started := logAt(at) + "Started DaemonCore process \"/opt/htc-mac/condor/sbin/condor_startd\", pid and pgroup = 4242\n"
	exited := logAt(at.Add(time.Second)) + "The STARTD (pid 4242) exited with status 4\n" +
		logAt(at.Add(time.Second)) + "restarting /opt/htc-mac/condor/sbin/condor_startd in 3600 seconds\n"
	banner := logAt(at) + "******************************************************\n" +
		logAt(at) + "** condor_startd (CONDOR_STARTD) STARTING UP\n"
	failed := logAt(at.Add(time.Second)) + "ERROR \"Execute directory /private/var/htc-mac/execute is invalid\" at line 123 in file startd_main.cpp\n"
	for _, tc := range []struct {
		name, master, startd, want string
	}{
		{name: "nothing", want: ""},
		{name: "started, and nothing since", master: started, startd: banner, want: ""},
		{name: "an exit and an error", master: started + exited, startd: banner + failed,
			want: "the startd exited with status 4 at 2026-12-22 17:30Z, and starts again at 18:30Z; " +
				"its last error: ERROR \"Execute directory /private/var/htc-mac/execute is invalid\" at line 123 in file startd_main.cpp"},
		{name: "an exit near midnight", master: logAt(at.Add(6*time.Hour)) + "The STARTD (pid 7) exited with status 4\n" +
			logAt(at.Add(6*time.Hour)) + "restarting /opt/htc-mac/condor/sbin/condor_startd in 3600 seconds\n",
			want: "the startd exited with status 4 at 2026-12-22 23:30Z, and starts again at 2026-12-23 00:30Z"},
		{name: "a signal", master: started + logAt(at) + "The STARTD (pid 4242) died due to signal 6 (Abort trap)\n",
			want: "the startd died due to signal 6 (Abort trap) at 2026-12-22 17:30Z"},
		{name: "the last of several exits", master: strings.Repeat(started+exited, 3) + started +
			logAt(at.Add(time.Hour)) + "The STARTD (pid 4243) exited with status 1\n",
			want: "the startd exited with status 1 at 2026-12-22 18:30Z"},
		{name: "an error before the last start", startd: banner + failed + banner, want: ""},
		{name: "an exit before the master started", master: started + exited + logAt(at) + "** condor_master (CONDOR_MASTER) STARTING UP\n" + started, want: ""},
		{name: "a log without times", master: "The STARTD (pid 4242) exited with status 4\nrestarting condor_startd in 10 seconds\n",
			startd: "ERROR: no\n", want: "the startd exited with status 4, and starts again 10 seconds later; its last error: ERROR: no"},
		{name: "another daemon", master: "The SCHEDD (pid 1) exited with status 4\nrestarting condor_schedd in 10 seconds\n", want: ""},
		{name: "a long error", startd: "ERROR \"" + strings.Repeat("é", 200) + "\"\n",
			want: "its last error: ERROR \"" + strings.Repeat("é", 50) + "..."},
	} {
		if got := startdTrouble(tc.master, tc.startd); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
	// The longest is whole in the report.
	long := startdTrouble(logAt(at)+"The STARTD (pid 4242) exited with status 99 (daemon will not restart automatically)"+strings.Repeat("!", 100)+"\n"+
		logAt(at)+"restarting /opt/htc-mac/condor/sbin/condor_startd in 99999999 seconds\n", "ERROR "+strings.Repeat("x", 500)+"\n")
	text := judgeReport(&config{}, nil, noStartd{why: long}, "", guardSeen{}, 0).String()
	if got, err := release.ParseReport(text); err != nil || len(got.JobsReason) > release.MaxReason ||
		!strings.HasPrefix(got.JobsReason, "HTCondor has not started: the startd exited") || !strings.HasSuffix(got.JobsReason, "xxx...") {
		t.Errorf("%+v %v\n%s", got, err, text)
	}
}

// Only the end of a log is read, and only a log that is a plain file.
func TestTail(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "StartLog")
	if got := tail(log); got != "" {
		t.Errorf("without the log: %q", got)
	}
	writeFile(t, log, "first\nsecond\n", 0o600)
	if got := tail(log); got != "first\nsecond\n" {
		t.Errorf("a short log: %q", got)
	}
	writeFile(t, log, strings.Repeat("a line of the log\n", 2*tailBytes/18)+"the last\n", 0o600)
	got := tail(log)
	if len(got) > tailBytes || !strings.HasPrefix(got, "a line of the log\n") || !strings.HasSuffix(got, "\nthe last\n") {
		t.Errorf("a long log: %d bytes, %q...", len(got), got[:min(len(got), 40)])
	}
	secret := filepath.Join(dir, "secret")
	writeFile(t, secret, "ERROR is a secret\n", 0o600)
	link := filepath.Join(dir, "MasterLog")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	if got := tail(link); got != "" {
		t.Errorf("a link: %q", got)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := tail(fifo); got != "" {
		t.Errorf("a pipe: %q", got)
	}
}

// The report of a Mac whose settings are wrong says so, as a fault.
func TestReportOfWrongSettings(t *testing.T) {
	b := newBench(t, config{})
	writeFile(t, filepath.Join(b.dir, "etc", siteDir, siteConf), "HTC_MAC_IDLE_SECONDS = soon\n", 0o644)
	cmd := exec.Command(filepath.Join(b.dir, "bin", "htc-mac"), "report") //nolint:gosec,noctx // the test's own build
	cmd.Env = bare()
	out, err := cmd.CombinedOutput()
	got, perr := release.ParseReport(string(out))
	if err != nil || perr != nil || !slices.Equal(got.JobsBlockedBy, []string{"fault"}) ||
		!strings.HasPrefix(got.JobsReason, "this Mac's settings are wrong: ") || !strings.Contains(got.JobsReason, "HTC_MAC_IDLE_SECONDS") {
		t.Errorf("%v %v %+v\n%s", err, perr, got, out)
	}
}

func TestPoolName(t *testing.T) {
	for name, want := range map[string]string{
		"F4HP7QL65F":                       "F4HP7QL65F-scavenge",
		"lab-mac-12":                       "lab-mac-12-scavenge",
		"lab-mac-12.example.edu":           "lab-mac-12-scavenge",
		"Brian’s MacBook Pro":              "BriansMacBookPro-scavenge",
		"":                                 "mac-scavenge",
		".local":                           "mac-scavenge",
		"mac_1; rm -rf /\n":                "mac1rm-rf-scavenge",
		"NETWORK_HOSTNAME = x\nSTART=True": "NETWORKHOSTNAMExSTARTTrue-scavenge",
	} {
		if got := poolName(name); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
	if name := poolName(macName()); name == "mac-scavenge" {
		t.Error("this Mac has no name")
	}
}
