package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	adBefore = "MyAddress = \"<192.168.0.22:9618?addrs=192.168.0.22-9618&noUDP>\"\nSharedPortCommandSinfuls = \"<192.168.0.22:9618>\"\n"
	adAfter  = "MyAddress = \"<192.168.0.22:9618?CCBID=172.27.0.2:9618%3faddrs%3d172.27.0.2-9618#2&addrs=192.168.0.22-9618&noUDP>\"\n"
	registeredLine  = "12/22/26 19:50:55 CCBListener: registered with CCB server 172.27.0.2:9618 as ccbid 172.27.0.2:9618#2\n"
)

// newWait is a ccbWait on files in a directory of its own, whose condor_master
// runs for as many polls as alive allows.
func newWait(t *testing.T, alive func(polls int) bool) (*ccbWait, *strings.Builder, *int) {
	t.Helper()
	dir := t.TempDir()
	var out strings.Builder
	hups, polls := 0, 0
	w := &ccbWait{
		ready: filepath.Join(dir, "ready.conf"),
		ad:    filepath.Join(dir, "shared_port_ad"),
		log:   filepath.Join(dir, "SharedPortLog"),
		hop:   "wss://ccb.example.org/ccb/tunnel",
		out:   &out,
		alive: func() bool { polls++; return alive(polls) },
		hup:   func() error { hups++; return nil },
	}
	return w, &out, &hups
}

func appendTo(t *testing.T, name, text string) {
	t.Helper()
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func readConf(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name) //nolint:gosec // the test's own file
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// The shared port registers with the pool's CCB: await-ccb has condor_master
// read its configuration, which has the shared port write its address, then
// writes ready.conf and has the master start the startd.
func TestAwaitCCB(t *testing.T) {
	var w *ccbWait
	var hups *int
	w, out, hups := newWait(t, func(polls int) bool {
		switch polls {
		case 3:
			appendTo(t, w.log, "12/22/26 19:50:45 CCBListener: connection to CCB server 172.27.0.2:9618 failed\n12/22/26 19:50:55 CCBListener: registered ")
		case 4:
			if *hups != 0 {
				t.Errorf("a HUP for half a line")
			}
			appendTo(t, w.log, "with CCB server 172.27.0.2:9618 as ccbid 172.27.0.2:9618#2\n")
		case 5:
			if *hups != 1 {
				t.Errorf("%d HUPs for the shared port's registration, not 1", *hups)
			}
			writeFile(t, w.ad, adAfter, 0o600)
		}
		return polls < 20
	})
	// An earlier run's lines and address.
	writeFile(t, w.log, registeredLine, 0o600)
	writeFile(t, w.ad, adBefore, 0o600)
	writeFile(t, w.ready, "HTC_MAC_READY_DAEMONS =\n", 0o644)
	if err := w.run(time.Millisecond, time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := readConf(t, w.ready); got != readyConf {
		t.Errorf("ready.conf holds %q", got)
	}
	if *hups != 2 {
		t.Errorf("%d HUPs, not 2", *hups)
	}
	want := "waiting for the pool's CCB, through the tunnel to wss://ccb.example.org/ccb/tunnel, to start the startd\n" +
		"registered with the pool's CCB; starting the startd\n"
	if out.String() != want {
		t.Errorf("said:\n%s", out)
	}
}

// Until the address names the CCB, the startd does not start; await-ccb says
// again that it waits, and ends with condor_master.
func TestAwaitCCBWaits(t *testing.T) {
	w, out, hups := newWait(t, func(polls int) bool { return polls < 5 })
	writeFile(t, w.ad, adBefore, 0o600)
	if err := w.run(time.Millisecond, 0); err != nil {
		t.Fatal(err)
	}
	if got := readConf(t, w.ready); got != "" || *hups != 0 {
		t.Errorf("ready.conf holds %q after %d HUPs", got, *hups)
	}
	if n := strings.Count(out.String(), "still waiting for the pool's CCB, through the tunnel to wss://ccb.example.org/ccb/tunnel"); n != 4 {
		t.Errorf("said %d times that it still waits:\n%s", n, out)
	}
}

// A link, or a second name of another file, is not the shared port's address
// or its log.
func TestAwaitCCBReadsOnlyItsFiles(t *testing.T) {
	var w *ccbWait
	w, _, hups := newWait(t, func(polls int) bool {
		if polls == 2 {
			appendTo(t, filepath.Join(filepath.Dir(w.log), "other.log"), registeredLine)
		}
		return polls < 5
	})
	dir := filepath.Dir(w.ad)
	writeFile(t, filepath.Join(dir, "other"), adAfter, 0o600)
	if err := os.Symlink(filepath.Join(dir, "other"), w.ad); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "other.log"), w.log); err != nil {
		t.Fatal(err)
	}
	if err := w.run(time.Millisecond, time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := readConf(t, w.ready); got != "" || *hups != 0 {
		t.Errorf("with links: ready.conf holds %q after %d HUPs", got, *hups)
	}
	if err := os.Remove(w.ad); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "other"), w.ad); err != nil {
		t.Fatal(err)
	}
	if adNamesCCB(w.ad) {
		t.Error("read the address from a second name of another file")
	}
}

// A new log, after HTCondor rotates it, is read from its start.
func TestAwaitCCBFollowsTheLogsRotation(t *testing.T) {
	var w *ccbWait
	w, _, hups := newWait(t, func(polls int) bool {
		if polls == 2 {
			if err := os.Rename(w.log, w.log+".old"); err != nil {
				t.Fatal(err)
			}
			writeFile(t, w.log, registeredLine, 0o600)
		}
		return polls < 5
	})
	writeFile(t, w.log, strings.Repeat("12/22/26 19:50:00 an earlier line\n", 100), 0o600)
	if err := w.run(time.Millisecond, time.Hour); err != nil {
		t.Fatal(err)
	}
	if *hups != 1 {
		t.Errorf("%d HUPs after the rotation, not 1", *hups)
	}
}
