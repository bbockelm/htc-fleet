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
	"strconv"
	"strings"
	"time"
)

// The report says what this Mac does, for htc-zygote, which runs it every
// half minute: lines of Name = Value. CpusBusy and GpusBusy are what running
// jobs have. JobsBlockedBy and JobsReason say why no job may start: HTCondor
// cannot use the Mac, HTCondor does not answer, the guard's report is missing,
// the owner is back, the Mac has not been unused for long enough, or too
// little disk is free.

// reportLimit is how long the report may take.
const reportLimit = 12 * time.Second

// slotAttrs are what the report reads of the slots.
var slotAttrs = []string{"State", "Activity", "Cpus", "GPUs", "SlotBrokenReason"}

// guardSeen is the guard's report of the owner, as it writes it in OwnerFile.
type guardSeen struct {
	fresh    bool // the guard wrote it in the last 10 seconds
	back     bool // somebody uses the Mac
	loggedIn bool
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

// slots asks the startd for its slots' ads.
func (t condorTools) slots(ctx context.Context) ([]map[string]any, error) {
	name, err := t.run(ctx, "condor_config_val", "STARTD_ADDRESS_FILE")
	if err != nil {
		return nil, err
	}
	f, err := os.Open(strings.TrimSpace(name))
	if err != nil {
		return nil, errNoStartd
	}
	defer func() { _ = f.Close() }()
	address, _ := bufio.NewReader(f).ReadString('\n')
	if address = strings.TrimSpace(address); !strings.HasPrefix(address, "<") {
		return nil, errNoStartd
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
// it did not answer; what the guard sees; and the free disk in MB.
func judgeReport(c *config, ads []map[string]any, slotsErr error, s guardSeen, free int64) macReport {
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
	case slotsErr != nil:
		r.blockedBy, r.reason = "fault", "HTCondor does not answer"
	case len(ads) == 0:
		r.blockedBy, r.reason = "fault", "HTCondor offers nothing of this Mac"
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
	ads, err := condorTools{dir: filepath.Dir(filepath.Dir(program))}.slots(ctx)
	_, err = fmt.Print(judgeReport(c, ads, err, readSeen(c.OwnerFile, time.Now()), freeMB(c.Execute)))
	return err
}
