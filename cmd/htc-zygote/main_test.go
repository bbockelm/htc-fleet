package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/agent"
	"github.com/htcondor/htc-fleet/release"
)

// Settings that move the agent's files elsewhere stop every command before
// anything is touched; others that cannot be used stop what runs.
func TestSettingsFor(t *testing.T) {
	moved := fmt.Errorf("x: %w", &agent.MovedError{File: "f", Name: "state_dir", Value: `"/srv"`, Fixed: "/var/lib/htc-zygote"})
	for _, command := range []string{"run", "status", "pause", "logs", "remove", "enroll"} {
		for i, loaded := range []error{moved, errors.New("bad")} {
			isMoved := i == 0
			refused := false
			cfg, err := settingsFor(command, "linux", func() { t.Error("noted the start") }, func() (*agent.Config, error) { return nil, loaded },
				func(error) error { refused = true; return nil })
			wantRefused := command == "run" && !isMoved
			goesOn := !isMoved && command != "run" && command != "enroll"
			if refused != wantRefused || (err == nil) != goesOn || (cfg != nil) != goesOn {
				t.Errorf("%s, %v: refused %v, %v %v", command, loaded, refused, cfg, err)
			}
		}
	}
}

// On a Mac the agent notes its start before it reads the settings.
func TestSettingsOnAMac(t *testing.T) {
	for _, command := range []string{"run", "status"} {
		var did []string
		_, err := settingsFor(command, "darwin", func() { did = append(did, "start") },
			func() (*agent.Config, error) { did = append(did, "load"); return &agent.Config{}, nil }, nil)
		want := []string{"start", "load"}
		if command != "run" {
			want = want[1:]
		}
		if err != nil || !slices.Equal(did, want) {
			t.Errorf("%s: %v, %v; want %v", command, did, err, want)
		}
	}
}

func TestShowEnrollment(t *testing.T) {
	until := time.Date(2026, 12, 30, 9, 30, 0, 0, time.Local)
	code := agent.EnrollEvent{Code: &agent.DeviceCode{UserCode: "BCDF-GHJK", VerificationURI: "https://fleet.test/authorize", ExpiresIn: 900}}
	accepted := agent.EnrollEvent{Awaiting: &agent.Approval{Owner: "Olive Owner", Until: until}}
	for _, c := range []struct {
		name   string
		events []agent.EnrollEvent
		want   []string // in this order
		fail   string
	}{
		{"by its owner alone", []agent.EnrollEvent{code, {Done: true}},
			[]string{"BCDF-GHJK", "Waiting. The code is good for 15 minutes.", "This machine is enrolled."}, ""},
		{"approved by staff", []agent.EnrollEvent{code, accepted, {Done: true}},
			[]string{"Waiting. The code is good for 15 minutes.", "Accepted by Olive Owner. Waiting for staff to approve it.",
				"They have until Dec 30 09:30.", "This machine is enrolled."}, ""},
		{"turned down", []agent.EnrollEvent{code, accepted, {Fail: "staff turned this machine down"}},
			[]string{"Accepted by Olive Owner."}, "staff turned this machine down"},
		{"no longer watched", []agent.EnrollEvent{code, accepted},
			[]string{"Accepted by Olive Owner.", "Stopped watching. The machine goes on waiting"}, ""},
		{"the agent stops", []agent.EnrollEvent{code}, []string{"BCDF-GHJK"}, "the agent stopped"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var in, out bytes.Buffer
			enc := json.NewEncoder(&in)
			for _, ev := range c.events {
				if err := enc.Encode(ev); err != nil {
					t.Fatal(err)
				}
			}
			err := showEnrollment(context.Background(), &out, json.NewDecoder(&in))
			if c.fail == "" && err != nil || c.fail != "" && (err == nil || !strings.Contains(err.Error(), c.fail)) {
				t.Errorf("got %v, want %q", err, c.fail)
			}
			text := out.String()
			for _, w := range c.want {
				i := strings.Index(text, w)
				if i < 0 {
					t.Fatalf("no %q in:\n%s", w, out.String())
				}
				text = text[i+len(w):]
			}
		})
	}
}

func TestDescribeSettings(t *testing.T) {
	var out bytes.Buffer
	describe(&out, &agent.Overview{Service: "https://fleet.test", Enrolled: true, SettingsFile: agent.ConfigFile,
		Settings: map[string]string{"FLEETD_URL": agent.FromState, "FLEET_RELEASE_KEYS": "/etc/htc-zygote/config.d/00-install.conf:3",
			"ZYGOTE_ALLOW_GPUS": "/etc/htc-zygote/config.d/50-site.conf:1", "ZYGOTE_SEND_LOGS": agent.FromDefault}})
	for _, want := range []string{"FLEETD_URL          htc-zygote install", "FLEET_RELEASE_KEYS  /etc/htc-zygote/config.d/00-install.conf:3",
		"ZYGOTE_ALLOW_GPUS   /etc/htc-zygote/config.d/50-site.conf:1", "ZYGOTE_SEND_LOGS    default"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
	if strings.Index(out.String(), "FLEETD_URL") > strings.Index(out.String(), "ZYGOTE_SEND_LOGS") {
		t.Errorf("not in order:\n%s", out.String())
	}
}

func TestDescribeAllowLacks(t *testing.T) {
	var out bytes.Buffer
	lacks := "allow in /etc/htc-zygote/config.json lacks these entries of the built-in policy: binds /run/htc-ep (writable)."
	describe(&out, &agent.Overview{Service: "https://fleet.test", Enrolled: true, Release: "r 1", AllowLacks: lacks,
		Status: api.Status{Refused: "release r 2: this machine's settings do not allow it: guard: writing to /run/htc-ep is not allowed"}})
	lines := strings.Split(out.String(), "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[1], "Not applied: ") || lines[2] != lacks {
		t.Errorf("got\n%s", out.String())
	}
}

func TestDescribeAwaiting(t *testing.T) {
	until := time.Date(2026, 12, 30, 9, 30, 0, 0, time.Local)
	for _, c := range []struct {
		name string
		w    *agent.Awaiting
		want string
	}{
		{"before the service said more", &agent.Awaiting{HostID: "h"}, "Waiting for staff to approve this machine. Nothing runs until they do."},
		{"waiting", &agent.Awaiting{HostID: "h", Owner: "Olive Owner", Until: until},
			"Accepted by Olive Owner. Waiting for staff to approve this machine. Nothing runs until they do. They have until Dec 30 09:30."},
		{"turned down", &agent.Awaiting{HostID: "h", Owner: "Olive Owner", Ended: api.HostRefused}, "Staff turned this machine down."},
		{"lapsed", &agent.Awaiting{HostID: "h", Owner: "Olive Owner", Ended: api.HostLapsed}, "Staff did not approve this machine in time."},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			describe(&out, &agent.Overview{Service: "https://fleet.test", Awaiting: c.w, ServiceProblem: "it is down"})
			first, _, _ := strings.Cut(out.String(), "\n")
			if !strings.HasPrefix(first, c.want) {
				t.Errorf("%q", first)
			}
			if problem := strings.Contains(out.String(), "Service: it is down"); problem != (c.w.Ended == "") {
				t.Errorf("the service's problem is shown: %v", problem)
			}
		})
	}
}

// A machine whose settings name a service that has yet to answer says where
// it is enrolled, and why the service does not answer.
func TestDescribeEnrolledElsewhere(t *testing.T) {
	var out bytes.Buffer
	describe(&out, &agent.Overview{Service: "https://new.test", EnrolledElsewhere: "https://old.test", ServiceProblem: "it is down"})
	first, _, _ := strings.Cut(out.String(), "\n")
	if first != "Enrolled with https://old.test. The settings name https://new.test, which has yet to answer; until it does, what runs goes on." ||
		!strings.Contains(out.String(), "Service: it is down") {
		t.Errorf("%s", out.String())
	}
}

// On a Mac the agent does not run from a file that others can change.
func TestCheckSelf(t *testing.T) {
	mine := filepath.Join(t.TempDir(), "htc-zygote")
	if err := os.WriteFile(mine, []byte("x"), 0o700); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(mine, link); err != nil {
		t.Fatal(err)
	}
	var asked string
	refuse := func(path string) error { asked = path; return errors.New("others can change it") }
	if err := checkSelf("linux", mine, refuse); err != nil {
		t.Errorf("linux: %v", err)
	}
	if err := checkSelf("darwin", link, refuse); err == nil || !strings.Contains(err.Error(), "others can change it") {
		t.Errorf("darwin: %v", err)
	}
	if want, _ := filepath.EvalSymlinks(mine); asked != want {
		t.Errorf("checked %q, not %q", asked, want)
	}
	if err := checkSelf("darwin", mine, func(string) error { return nil }); err != nil {
		t.Errorf("root's: %v", err)
	}
	// Against the machine: a file of the test's own is not root's.
	if runtime.GOOS == "darwin" && os.Geteuid() != 0 {
		if err := checkSelf("darwin", mine, agent.CheckOwnedByRoot); err == nil {
			t.Error("a program of the user's own was accepted")
		}
	}
}

// stop-jobs does nothing after a clean exit, or while an update is on trial,
// which the guard looks after; it touches neither Docker nor the state then.
func TestStopJobsLeavesCleanEnds(t *testing.T) {
	env := func(vars map[string]string) func(string) string {
		return func(name string) string { return vars[name] }
	}
	type call struct {
		why        string
		crashed    bool
		invocation string
	}
	var calls []call
	stop := func(_ context.Context, why string, crashed bool, invocation string) (bool, error) {
		calls = append(calls, call{why, crashed, invocation})
		return false, nil
	}
	for _, vars := range []map[string]string{
		{"SERVICE_RESULT": "success", "EXIT_CODE": "exited", "EXIT_STATUS": "0"},
		{"SERVICE_RESULT": "signal", "EXIT_CODE": "killed", "EXIT_STATUS": "KILL", "INVOCATION_ID": "7"},
		{},
	} {
		if err := stopJobs(t.Context(), env(vars), stop); err != nil {
			t.Error(err)
		}
	}
	want := []call{
		{"htc-zygote ended without exiting cleanly (signal: killed KILL)", true, "7"},
		{"htc-zygote stop-jobs was run", false, ""},
	}
	if !slices.Equal(calls, want) {
		t.Errorf("calls %+v, want %+v", calls, want)
	}
}

func TestDescribeActivity(t *testing.T) {
	at := time.Now()
	var out bytes.Buffer
	describe(&out, &agent.Overview{Service: "https://fleet.test", Enrolled: true, Release: "r 1",
		Activity: &agent.Activity{State: agent.StateWorking, Why: "jobs have 4 cores", Reports: []agent.ComponentReport{
			{Component: "ep", At: at, Report: release.Report{JobsDone: 12, JobsCut: 1, BytesIn: 2_500_000, BytesOut: 512}},
			{Component: "other", Error: "report exited with status 1"},
		}}})
	for _, want := range []string{"Running r 1.\nNow running jobs: jobs have 4 cores.\n",
		"ep         12             1              2.5 MB   512 B", "other      cannot be read: report exited with status 1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
	out.Reset()
	describe(&out, &agent.Overview{Service: "https://fleet.test", Enrolled: true, Status: api.Status{OwnerPaused: true},
		Activity: &agent.Activity{State: agent.StatePaused, Why: "paused by the owner"}})
	if strings.Contains(out.String(), "Now") {
		t.Errorf("paused twice:\n%s", out.String())
	}
}

func TestStatusShowsReleaseKeys(t *testing.T) {
	issued := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	var out bytes.Buffer
	describe(&out, &agent.Overview{Service: "https://fleet.test", Enrolled: true, Release: "r 1", ReleaseKeys: []agent.ReleaseKey{
		{ID: "aaaaaaaaaaaaaaaa", From: "/etc/htc-zygote/config.d/00-install.conf:2", Signs: "any release"},
		{ID: "bbbbbbbbbbbbbbbb", EndorsedBy: "aaaaaaaaaaaaaaaa", Issued: &issued, Signs: "releases named example-* until 2028-01-02", Note: "Example"},
		{ID: "cccccccccccccccc", EndorsedBy: "aaaaaaaaaaaaaaaa", Issued: &issued, Signs: "nothing", Problem: "was withdrawn on 2027-01-02"},
	}})
	for _, want := range []string{
		"aaaaaaaaaaaaaaaa  /etc/htc-zygote/config.d/00-install.conf:2  any release",
		"bbbbbbbbbbbbbbbb  endorsed by aaaaaaaaaaaaaaaa on 2027-01-02  releases named example-* until 2028-01-02 (Example)",
		"cccccccccccccccc  endorsed by aaaaaaaaaaaaaaaa on 2027-01-02  nothing: the endorsement was withdrawn on 2027-01-02",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in\n%s", want, out.String())
		}
	}
}
