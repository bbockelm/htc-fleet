package setup

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCheckService(t *testing.T) {
	for in, want := range map[string]string{
		"https://fleet.example.org":           "https://fleet.example.org",
		"\thttps://fleet.example.org/\n":      "https://fleet.example.org",
		"https://fleet.example.org:8443/a/b/": "https://fleet.example.org:8443/a/b",
	} {
		if got, err := CheckService(in); err != nil || got != want {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "fleet.example.org", "http://fleet.example.org", "https://", "https://a@fleet.example.org",
		"https://fleet.example.org/?a=b", "https://fleet.example.org/#x", `https://fleet.example.org/" /x`, "https://fleet.example.org/a b"} {
		if got, err := CheckService(bad); err == nil {
			t.Errorf("%q: accepted as %q", bad, got)
		}
	}
}

func TestStatus(t *testing.T) {
	notRunning := "Distribution: not running\nStep: importing the distribution\nOwner: away\nSettings:\n  Problem: no\n"
	if got := Doing(notRunning); got != "Importing the distribution." {
		t.Errorf("Doing: %q", got)
	}
	if got := Doing(""); got != "Starting the htc-wsl service." {
		t.Errorf("Doing with no answer: %q", got)
	}
	again := "Distribution: running\nJobs running: 0\nRestart: waiting for jobs to finish, for new settings\n"
	if got := Doing(again); got != "Starting the distribution again, for its settings." {
		t.Errorf("Doing: %q", got)
	}
	if Ready(again, 0) {
		t.Error("ready while it is about to start again")
	}
	if !Ready("Distribution: running\nJobs running: 2\nRestart: waiting for jobs to finish, for new settings\n", 0) {
		t.Error("not ready while jobs keep it from starting again")
	}
	if Ready("Distribution: running\n", 1) {
		t.Error("ready while htc-zygote does not answer")
	}
	if got := Report(notRunning); strings.Join(got, "|") != "Distribution: not running|Step: importing the distribution|Owner: away" {
		t.Errorf("Report: %q", got)
	}
	if Enrolled("Distribution: running\nNot enrolled yet. To enroll: htc-wsl enroll\n") || !Enrolled("Distribution: running\nHost: abc\n") {
		t.Error("Enrolled")
	}
}

func TestAddress(t *testing.T) {
	fleetd := "https://fleet.example.org"
	for line, want := range map[string]string{
		"    https://fleet.example.org/device?user_code=ABCD-EFGH": "https://fleet.example.org/device?user_code=ABCD-EFGH",
		"https://fleet.example.org/device":                         "https://fleet.example.org/device",
		"    https://fleet.example.org.evil.example/device":        "",
		"    https://other.example.org/device":                     "",
		"open https://fleet.example.org/device now":                "",
		"    (an address not under FLEETD_URL)":                    "",
		"    http://fleet.example.org/device":                      "",
	} {
		got, ok := Address(line, fleetd)
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q, %v", line, got, ok)
		}
	}
	if _, ok := Address("https://fleet.example.org/device", ""); ok {
		t.Error("an address without FLEETD_URL")
	}
}

// fakeClock moves time forward by each look.
type fakeClock struct{ now time.Time }

func waiter(statuses ...string) (*Waiter, *[]string) {
	clock := &fakeClock{now: time.Unix(0, 0)}
	var said []string
	i := 0
	w := &Waiter{
		Status: func(context.Context) (string, int) {
			clock.now = clock.now.Add(time.Minute)
			s := statuses[min(i, len(statuses)-1)]
			i++
			if strings.HasPrefix(s, "ready\n") {
				return strings.TrimPrefix(s, "ready\n"), 0
			}
			return s, 1
		},
		Say:     func(s string) { said = append(said, s) },
		Warn:    func(s string) { said = append(said, s) },
		Every:   time.Millisecond,
		Limit:   10 * time.Minute,
		Problem: 3 * time.Minute,
		Now:     func() time.Time { return clock.now },
	}
	return w, &said
}

func TestWait(t *testing.T) {
	w, said := waiter("", "Distribution: not running\nStep: importing the distribution\n", "ready\nDistribution: running\nJobs running: 0\n")
	status, err := w.Wait(t.Context())
	if err != nil || !strings.HasPrefix(status, "Distribution: running") {
		t.Fatalf("%q, %v", status, err)
	}
	if strings.Join(*said, "|") != "  Starting the htc-wsl service. (1 min 0 s)|  Importing the distribution. (2 min 0 s)" {
		t.Errorf("said %q", *said)
	}

	// A problem that a person must fix ends it at once.
	w, _ = waiter("Distribution: not running\nProblem: WSL is off\nWhat to do: turn it on\n")
	_, err = w.Wait(t.Context())
	var ns *NotStarted
	if !errors.As(err, &ns) || ns.Advice != "turn it on" || !strings.Contains(err.Error(), "What to do: turn it on") {
		t.Errorf("%v", err)
	}

	// The same problem for too long.
	w, said = waiter("Distribution: not running\nProblem: no disk\n")
	_, err = w.Wait(t.Context())
	if !errors.As(err, &ns) || ns.Problem != "no disk" || err.Error() != "the distribution did not start: no disk" {
		t.Errorf("%v", err)
	}
	if (*said)[0] != "  Problem, trying again: no disk" {
		t.Errorf("said %q", *said)
	}

	// Nothing for the whole time.
	w, _ = waiter("Distribution: not running\n")
	_, err = w.Wait(t.Context())
	if err == nil || err.Error() != "the distribution did not start in 10 minutes" {
		t.Errorf("%v", err)
	}
}
