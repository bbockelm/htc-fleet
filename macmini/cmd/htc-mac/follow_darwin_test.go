package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// follow-logs copies the logs that HTCondor's configuration names: the last
// lines of MasterLog, StartLog and CcbLog, then what the daemons, htc-ccb and
// the starters write.
func TestFollowLogs(t *testing.T) {
	dir := t.TempDir()
	logs := filepath.Join(dir, "log")
	bin := filepath.Join(dir, "condor", "bin")
	for _, d := range []string{logs, bin} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(bin, "condor_config_val"), "#!/bin/sh\n[ \"$*\" = \"MASTER_LOG STARTD_LOG\" ] || exit 1\n"+
		"[ \"$CONDOR_CONFIG\" = "+dir+"/etc/condor_config ] || exit 1\necho "+logs+"/MasterLog\necho "+logs+"/StartLog\n", 0o755)
	var master, start, ccb strings.Builder
	for i := range 60 {
		fmt.Fprintf(&master, "master %d\n", i)
		fmt.Fprintf(&start, "start %d\n", i)
		fmt.Fprintf(&ccb, "time=2026-12-22T10:00:00Z level=INFO msg=\"ccb %d\"\n", i)
	}
	writeFile(t, filepath.Join(logs, "MasterLog"), master.String(), 0o600)
	writeFile(t, filepath.Join(logs, "StartLog"), start.String(), 0o600)
	writeFile(t, filepath.Join(logs, "CcbLog"), ccb.String(), 0o600)
	writeFile(t, filepath.Join(logs, "CollectorRelayLog"), "time=2026-12-22T10:00:00Z level=WARN msg=\"forwarding to the collector failed\"\n", 0o600)
	writeFile(t, filepath.Join(logs, "StarterLog.slot1.old"), "old\n", 0o600)
	polls := 0
	alive := func() bool {
		polls++
		if polls == 2 {
			writeFile(t, filepath.Join(logs, "SlotType1Log.slot1"), "a job\n", 0o600)
		}
		return polls < 4
	}
	var out strings.Builder
	if err := follow(condorTools{dir: dir}, &out, time.Millisecond, alive); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"MasterLog: master 10\n", "MasterLog: master 59\nStartLog: start 40\n", "StartLog: start 59\n",
		"CcbLog: time=2026-12-22T10:00:00Z level=INFO msg=\"ccb 40\"\n", "CcbLog: time=2026-12-22T10:00:00Z level=INFO msg=\"ccb 59\"\n",
		"SlotType1Log.slot1: a job\n", "CollectorRelayLog: time=2026-12-22T10:00:00Z level=WARN msg=\"forwarding to the collector failed\"\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "master 9\n") || strings.Contains(got, "start 39\n") || strings.Contains(got, `"ccb 39"`) || strings.Contains(got, "old") {
		t.Errorf("copied more than it should have:\n%s", got)
	}
}

func TestStarterLogNames(t *testing.T) {
	for name, want := range map[string]bool{
		"StarterLog.slot1": true, "StarterLog.slot1_2": true, "SlotType1Log.slot1": true,
		"StarterLog.slot1.old": false, "StarterLog.slot1.20261222T100000": false,
		"StarterLog": false, "StartLog": false, "MasterLog": false, ".StarterLog.slot1": false,
	} {
		if starterLog.MatchString(name) != want {
			t.Errorf("%s: %t", name, !want)
		}
	}
}
