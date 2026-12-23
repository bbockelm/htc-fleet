package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/bbockelm/htc-fleet/internal/collectorrelay"
)

// The report says what this Mac does, for htc-zygote, which runs it every
// half minute: lines of Name = Value. CpusBusy and GpusBusy are what running
// jobs have. JobsBlockedBy and JobsReason say why no job may start: HTCondor
// cannot use the Mac, has not started (and what its logs say of that), or does
// not answer, the pool's collector does not take the Mac's ads, the guard's
// report is missing, the owner is back, the Mac has
// not been unused for long enough, the network is metered, or too little disk
// is free.

// reportLimit is how long the report may take.
const reportLimit = 12 * time.Second

// slotAttrs are what the report reads of the slots.
var slotAttrs = []string{"State", "Activity", "Cpus", "GPUs", "SlotBrokenReason"}

// guardSeen is the guard's report of the owner, as it writes it in OwnerFile.
type guardSeen struct {
	fresh    bool // the guard wrote it in the last 10 seconds
	back     bool // somebody uses the Mac
	loggedIn bool
	metered  bool
	ready    bool
	idle     int // seconds that nobody has used it
}

// readSeen reads the guard's report. One that is missing or old is not fresh.
func readSeen(file string, now time.Time) guardSeen {
	info, err := os.Stat(file)
	if err != nil || now.Sub(info.ModTime()) >= 10*time.Second {
		return guardSeen{}
	}
	data, err := os.ReadFile(file) //nolint:gosec // the guard's report
	if err != nil {
		return guardSeen{}
	}
	s := guardSeen{fresh: true}
	for line := range strings.Lines(string(data)) {
		name, value, _ := strings.Cut(line, "=")
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(name) {
		case "OwnerBack":
			s.back = value != "false"
		case "OwnerLoggedIn":
			s.loggedIn = value == "true"
		case "NetworkMetered":
			s.metered = value == "true"
		case "MacReady":
			s.ready = value == "true"
		case "OwnerIdleSeconds":
			s.idle, _ = strconv.Atoi(value)
		}
	}
	return s
}

// condorTools runs HTCondor's tools, from the package's directory, with its
// configuration, and nothing of the caller's environment.
type condorTools struct{ dir string }

func (t condorTools) run(ctx context.Context, tool string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, filepath.Join(t.dir, "condor", "bin", tool), args...) //nolint:gosec // HTCondor's, in the package
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "CONDOR_CONFIG=" + filepath.Join(t.dir, "etc", "condor_config")}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", tool, err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// errNoStartd is that the startd has not said where it listens: it has yet to
// start, or HTCondor does not run.
var errNoStartd = errors.New("the startd has not started")

// noStartd is errNoStartd with what HTCondor's logs say of it.
type noStartd struct{ why string }

func (e noStartd) Error() string { return errNoStartd.Error() + ": " + e.why }
func (e noStartd) Unwrap() error { return errNoStartd }

// noStartd returns errNoStartd, with what the logs of the master and the
// startd say of it if they say something.
func (t condorTools) noStartd(ctx context.Context) error {
	out, err := t.run(ctx, "condor_config_val", "MASTER_LOG", "STARTD_LOG")
	names := strings.Split(strings.TrimSpace(out), "\n")
	if err != nil || len(names) != 2 {
		return errNoStartd
	}
	if why := startdTrouble(tail(strings.TrimSpace(names[0])), tail(strings.TrimSpace(names[1]))); why != "" {
		return noStartd{why: why}
	}
	return errNoStartd
}

// tailBytes is how much of the end of a log is read.
const tailBytes = 64 << 10

// tail returns the whole lines in the end of a log, or "". A log that is not
// a plain file is not read.
func tail(name string) string {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // HTCondor's log, which the configuration names
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	from := max(0, info.Size()-tailBytes)
	data := make([]byte, info.Size()-from)
	n, _ := f.ReadAt(data, from)
	text := string(data[:n])
	if from > 0 {
		_, text, _ = strings.Cut(text, "\n") // the rest of a line
	}
	return text
}

var (
	// logTime is the time at the start of a line of HTCondor's logs.
	logTime = regexp.MustCompile(`^(\d\d/\d\d/\d\d \d\d:\d\d:\d\d) `)
	// How the master tells of the startd.
	startdEnded   = regexp.MustCompile(`The STARTD \(pid \d+\) ((?:exited with status|died due to|was killed because) .*)`)
	startdAgain   = regexp.MustCompile(`restarting \S*condor_startd in (\d+) seconds`)
	masterStarted = regexp.MustCompile(`\(CONDOR_MASTER\) STARTING UP`)
	startdStarted = regexp.MustCompile(`\(CONDOR_STARTD\) STARTING UP`)
	startdError   = regexp.MustCompile(`^ERROR\b`)
)

// startdTrouble says, in a line, why the startd does not run, from the ends of
// the master's log and of the startd's: how it ended last since the master
// started, when the master starts it again, and the startd's last error since
// it last started. It is "" if they say none of that.
func startdTrouble(master, startd string) string {
	var ended, again string
	var endedAt time.Time
	for line := range strings.Lines(master) {
		at, text := logLine(line)
		if masterStarted.MatchString(text) {
			ended, endedAt, again = "", time.Time{}, ""
		} else if m := startdEnded.FindStringSubmatch(text); m != nil {
			ended, endedAt, again = clip(m[1], 80), at, ""
		} else if m := startdAgain.FindStringSubmatch(text); m != nil && ended != "" {
			again = m[1] + " seconds later"
			if seconds, err := strconv.Atoi(m[1]); err == nil && !at.IsZero() && !endedAt.IsZero() {
				next := at.Add(time.Duration(seconds) * time.Second)
				again = "at " + clock(next)
				if next.UTC().YearDay() == endedAt.UTC().YearDay() && next.UTC().Year() == endedAt.UTC().Year() {
					again = "at " + next.UTC().Format("15:04Z")
				}
			}
		}
	}
	var last string
	for line := range strings.Lines(startd) {
		_, text := logLine(line)
		if startdStarted.MatchString(text) {
			last = ""
		} else if startdError.MatchString(text) {
			last = text
		}
	}
	var parts []string
	if ended != "" {
		part := "the startd " + ended
		if !endedAt.IsZero() {
			part += " at " + clock(endedAt)
		}
		if again != "" {
			part += ", and starts again " + again
		}
		parts = append(parts, part)
	}
	if last != "" {
		parts = append(parts, "its last error: "+clip(last, 110))
	}
	return strings.Join(parts, "; ")
}

// logLine splits a line of HTCondor's log into its time, if it has one that
// can be read, and the rest.
func logLine(line string) (time.Time, string) {
	line = strings.TrimRight(line, "\r\n")
	m := logTime.FindStringSubmatch(line)
	if m == nil {
		return time.Time{}, line
	}
	at, _ := time.ParseInLocation("01/02/06 15:04:05", m[1], time.Local)
	return at, line[len(m[0]):]
}

// clock is a time as the report gives it.
func clock(t time.Time) string { return t.UTC().Format("2006-01-02 15:04Z") }

// clip cuts s to at most n bytes.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n - len("...")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// slots asks the startd for its slots' ads.
func (t condorTools) slots(ctx context.Context) ([]map[string]any, error) {
	name, err := t.run(ctx, "condor_config_val", "STARTD_ADDRESS_FILE")
	if err != nil {
		return nil, err
	}
	f, err := os.Open(strings.TrimSpace(name))
	if err != nil {
		return nil, t.noStartd(ctx)
	}
	defer func() { _ = f.Close() }()
	address, _ := bufio.NewReader(f).ReadString('\n')
	if address = strings.TrimSpace(address); !strings.HasPrefix(address, "<") {
		return nil, t.noStartd(ctx)
	}
	out, err := t.run(ctx, "condor_status", "-direct", address, "-json", "-attributes", strings.Join(slotAttrs, ","))
	if err != nil {
		return nil, err
	}
	var ads []map[string]any
	if strings.TrimSpace(out) == "" {
		return ads, nil
	}
	if err := json.Unmarshal([]byte(out), &ads); err != nil {
		return nil, fmt.Errorf("condor_status: %w", err)
	}
	return ads, nil
}

// How old the relay's state may be, how long forwarding may fail, and how
// long a daemon may send nothing, before the report says so. The relay writes
// its state every minute, a failure lasts until the next try works, and the
// master and the startd send their ads every five minutes.
const (
	relayStale   = 3 * time.Minute
	relayFailing = 2 * time.Minute
	relaySilent  = 20 * time.Minute
)

// relayState reads the state file of htc-mac collector-relay. found is false
// when the configuration names none: then the relay does not run.
func (t condorTools) relayState(ctx context.Context) (st collectorrelay.State, found bool, err error) {
	name, err := t.run(ctx, "condor_config_val", collectorrelay.StateFileKnob)
	if name = strings.TrimSpace(name); err != nil || name == "" {
		return st, false, nil
	}
	st, err = collectorrelay.ReadState(name)
	return st, true, err
}

// relayTrouble says, in a line, why the pool's collector may not have this
// Mac's ads, from the relay's state: "" if all is well.
func relayTrouble(st collectorrelay.State, err error, now time.Time) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "the collector relay has not started"
	case err != nil:
		return "the collector relay's state cannot be read"
	case now.Sub(st.Updated) > relayStale:
		return "the collector relay has not run since " + clock(st.Updated)
	}
	families := []struct{ family, name string }{{collectorrelay.FamilyStartd, "startd"}, {collectorrelay.FamilyMaster, "master"}}
	for _, us := range st.Upstreams {
		for _, f := range families {
			a, ok := us.Ads[f.family]
			if ok && a.Failures > 0 && now.Sub(a.FailingSince) >= relayFailing {
				return clip(fmt.Sprintf("the pool's collector %s has not taken the %s's ads since %s: %s",
					us.Address, f.name, clock(a.FailingSince), a.LastError), 300)
			}
		}
	}
	for _, f := range families {
		last, ok := st.Received[f.family]
		if !ok {
			last = st.Started
		}
		if now.Sub(last) > relaySilent {
			return fmt.Sprintf("the %s has sent no ads since %s", f.name, clock(last))
		}
	}
	return ""
}

// macReport is what the report says.
type macReport struct {
	cpusBusy, gpusBusy int64
	blockedBy, reason  string
}

func (r macReport) String() string {
	quote := func(s string) string {
		return `"` + strings.Map(func(c rune) rune {
			switch {
			case c == '"':
				return '\''
			case c < ' ' || c == 0x7f:
				return ' '
			}
			return c
		}, s) + `"`
	}
	text := fmt.Sprintf("CpusBusy = %d\nGpusBusy = %d\n", r.cpusBusy, r.gpusBusy)
	if r.blockedBy != "" {
		text += fmt.Sprintf("JobsBlockedBy = %s\nJobsReason = %s\n", quote(r.blockedBy), quote(r.reason))
	}
	return text
}

// whole is a count from an ad, or 0.
func whole(v any) int64 {
	if f, ok := v.(float64); ok && f > 0 && f < 1<<20 {
		return int64(f)
	}
	return 0
}

// judgeReport decides the report from the slots that the startd has, or why
// it did not answer; why the collector may not have the Mac's ads; what the
// guard sees; and the free disk in MB.
func judgeReport(c *config, ads []map[string]any, slotsErr error, relay string, s guardSeen, free int64) macReport {
	var r macReport
	broken := ""
	for _, ad := range ads {
		if ad["State"] == "Claimed" && (ad["Activity"] == "Busy" || ad["Activity"] == "Retiring") {
			r.cpusBusy += whole(ad["Cpus"])
			r.gpusBusy += whole(ad["GPUs"])
		}
		if why, ok := ad["SlotBrokenReason"].(string); ok && broken == "" {
			broken = why
		}
	}
	minutes := func(seconds int) string {
		if seconds < 120 {
			return strconv.Itoa(seconds) + " seconds"
		}
		return strconv.Itoa(seconds/60) + " minutes"
	}
	switch {
	case broken != "":
		r.blockedBy, r.reason = "fault", "HTCondor cannot use this Mac: "+broken
	case errors.Is(slotsErr, errNoStartd):
		r.blockedBy, r.reason = "fault", "HTCondor has not started"
		if e := (noStartd{}); errors.As(slotsErr, &e) {
			r.reason += ": " + e.why
		}
	case slotsErr != nil:
		r.blockedBy, r.reason = "fault", "HTCondor does not answer"
	case len(ads) == 0:
		r.blockedBy, r.reason = "fault", "HTCondor offers nothing of this Mac"
	case relay != "":
		r.blockedBy, r.reason = "fault", relay
	case !s.fresh:
		r.blockedBy, r.reason = "unseen", "whether somebody uses this Mac cannot be seen"
	case s.back && s.loggedIn && !c.WhileLoggedIn:
		r.blockedBy, r.reason = "owner", "somebody is logged in"
	case s.back:
		r.blockedBy, r.reason = "owner", "somebody is using this Mac"
	case s.ready:
	case s.idle < c.IdleSeconds:
		r.blockedBy, r.reason = "owner", fmt.Sprintf("jobs start once this Mac has been unused for %s; it has been for %s",
			minutes(c.IdleSeconds), minutes(s.idle))
	case s.metered:
		r.blockedBy, r.reason = "metered", "the network is metered"
	case free < c.FreeDiskMB:
		r.blockedBy, r.reason = "disk", fmt.Sprintf("%d MB of disk is free for jobs; they need %d MB", free, c.FreeDiskMB)
	default:
		r.blockedBy, r.reason = "starting", "this Mac is getting ready for jobs"
	}
	return r
}

// tellReport prints the report. With settings that cannot be read, nothing
// runs here, and the report says why.
func tellReport(c *config, settingsErr error) error {
	if settingsErr != nil {
		why, _, _ := strings.Cut(settingsErr.Error(), "\n")
		fmt.Print(macReport{blockedBy: "fault", reason: "this Mac's settings are wrong: " + why})
		return nil
	}
	program, err := os.Executable()
	if err == nil {
		program, err = filepath.EvalSymlinks(program)
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), reportLimit)
	defer cancel()
	tools := condorTools{dir: filepath.Dir(filepath.Dir(program))}
	ads, slotsErr := tools.slots(ctx)
	relay := ""
	if c.CollectorRelay {
		if st, found, err := tools.relayState(ctx); found {
			relay = relayTrouble(st, err, time.Now())
		}
	}
	_, err = fmt.Print(judgeReport(c, ads, slotsErr, relay, readSeen(c.OwnerFile, time.Now()), freeMB(c.Execute)))
	return err
}
