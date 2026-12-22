// Package setup is what the setup program runs with htc-wsl: "htc-wsl
// prepare", the checks and steps of install.ps1 that come before the MSI, and
// "htc-wsl connect", which waits for the distribution and starts enrolling the
// PC for the person at the screen.
package setup

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// CheckService checks the address of a fleet that a person typed, and returns
// it without a final slash. It must be https, with a host, and plain enough
// to pass on unquoted.
func CheckService(s string) (string, error) {
	s = strings.TrimSpace(s)
	u, err := url.Parse(s)
	switch {
	case err != nil || !strings.HasPrefix(s, "https://") || u.Host == "" || u.Opaque != "":
		return "", fmt.Errorf("%q is not an https address, such as https://fleet.example.org", s)
	case u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return "", fmt.Errorf("%q has more than a host and a path", s)
	}
	for _, r := range s {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~:/[]", r) {
			return "", fmt.Errorf("%q has a character that a fleet's address does not: %q", s, r)
		}
	}
	return strings.TrimRight(s, "/"), nil
}

// Field returns a line of "htc-wsl status", such as Problem, or "".
func Field(status, name string) string {
	for l := range strings.SplitSeq(status, "\n") {
		if v, ok := strings.CutPrefix(l, name+": "); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func hasLine(status, prefix string) bool {
	for l := range strings.SplitSeq(status, "\n") {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}

// Doing says what is happening, from "htc-wsl status".
func Doing(status string) string {
	switch {
	case !hasLine(status, "Distribution: "):
		return "Starting the htc-wsl service."
	case hasLine(status, "Distribution: running") && hasLine(status, "Restart: "):
		return "Starting the distribution again, for its settings."
	case hasLine(status, "Distribution: running"):
		return "Starting htc-zygote in the distribution."
	}
	if step := Field(status, "Step"); step != "" {
		return strings.ToUpper(step[:1]) + step[1:] + "."
	}
	return "Starting the distribution."
}

// Ready reports whether the distribution is up, from how "htc-wsl status"
// ended and what it said: htc-zygote answers, and the distribution is not
// about to start again for its settings while no job keeps it.
func Ready(status string, code int) bool {
	return code == 0 && (!hasLine(status, "Restart: ") || !hasLine(status, "Jobs running: 0"))
}

// Enrolled reports whether "htc-wsl status" says that the PC is enrolled.
func Enrolled(status string) bool {
	return !hasLine(status, "Not enrolled yet")
}

// Waiter waits for the distribution as install.ps1 does.
type Waiter struct {
	// Status runs "htc-wsl status" and returns what it said and its exit
	// code.
	Status func(ctx context.Context) (string, int)
	Say    func(string)
	Warn   func(string)

	Every   time.Duration // between two looks
	Limit   time.Duration // for it all
	Problem time.Duration // for the same problem
	Now     func() time.Time
}

// NewWaiter has install.ps1's times.
func NewWaiter(status func(context.Context) (string, int), say, warn func(string)) *Waiter {
	return &Waiter{Status: status, Say: say, Warn: warn, Every: 5 * time.Second, Limit: 10 * time.Minute,
		Problem: 3 * time.Minute, Now: time.Now}
}

// NotStarted is why the distribution did not start.
type NotStarted struct {
	Status  string // what "htc-wsl status" said last
	Problem string
	Advice  string // what to do, if a person must fix it
	Limit   time.Duration
}

func (e *NotStarted) Error() string {
	switch {
	case e.Advice != "":
		return fmt.Sprintf("the distribution cannot start: %s\nWhat to do: %s", e.Problem, e.Advice)
	case e.Problem != "":
		return "the distribution did not start: " + e.Problem
	}
	return fmt.Sprintf("the distribution did not start in %d minutes", int(e.Limit.Minutes()))
}

// Wait waits until the distribution is up, and returns what "htc-wsl status"
// said then. It says what happens as it goes. It returns a *NotStarted when
// the distribution does not start in time, when a person must fix
// something, or when the same problem lasts too long.
func (w *Waiter) Wait(ctx context.Context) (string, error) {
	start := w.Now()
	deadline := start.Add(w.Limit)
	shown, shownAt := "", start
	problem, problemSince := "", start
	status := ""
	for w.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return status, ctx.Err()
		case <-time.After(w.Every):
		}
		var code int
		status, code = w.Status(ctx)
		if Ready(status, code) {
			return status, nil
		}
		if advice := Field(status, "What to do"); advice != "" {
			return status, &NotStarted{Status: status, Problem: Field(status, "Problem"), Advice: advice}
		}
		now := Field(status, "Problem")
		switch {
		case now != problem:
			problem, problemSince = now, w.Now()
			if problem != "" {
				w.Warn("  Problem, trying again: " + problem)
			}
		case problem != "" && w.Now().Sub(problemSince) >= w.Problem:
			return status, &NotStarted{Status: status, Problem: problem}
		}
		if doing := Doing(status); doing != shown || w.Now().Sub(shownAt) >= 15*time.Second {
			w.Say(fmt.Sprintf("  %s (%s)", doing, elapsed(w.Now().Sub(start))))
			shown, shownAt = doing, w.Now()
		}
	}
	return status, &NotStarted{Status: status, Problem: Field(status, "Problem"), Limit: w.Limit}
}

func elapsed(d time.Duration) string {
	s := int(d.Seconds())
	if s < 60 {
		return fmt.Sprintf("%d s", s)
	}
	return fmt.Sprintf("%d min %d s", s/60, s%60)
}

// Report is the part of "htc-wsl status" to send for help: what comes
// before the settings.
func Report(status string) []string {
	var out []string
	for l := range strings.SplitSeq(status, "\n") {
		if strings.HasPrefix(l, "Settings:") {
			break
		}
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

var addressRE = regexp.MustCompile(`^\s*(https://[^\s"'<>]+)\s*$`)

// Address returns the address on a line of "htc-wsl enroll" where the owner
// enters the code, if the line is that address and it is under fleetd.
func Address(line, fleetd string) (string, bool) {
	m := addressRE.FindStringSubmatch(line)
	if m == nil || fleetd == "" {
		return "", false
	}
	prefix := strings.TrimRight(fleetd, "/")
	if a := m[1]; strings.HasPrefix(a, prefix+"/") || strings.HasPrefix(a, prefix+"?") {
		return a, true
	}
	return "", false
}

// ErrNoService is what prepare says when it has no fleet to set the PC up
// for.
var ErrNoService = errors.New("enter the address of the fleet to lend this PC to, such as https://fleet.example.org")
