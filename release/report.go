package release

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Report is what a component's report command says about the work it does.
// The counters are totals since the container started.
type Report struct {
	// JobsBlockedBy says why no job may start, as categories: those of
	// BlockedBy, and other for any other. Empty: jobs may start.
	JobsBlockedBy []string `json:"jobs_blocked_by,omitempty"`
	// JobsReason says the same for people, in a line of at most MaxReason
	// bytes without control characters.
	JobsReason string `json:"jobs_reason,omitempty"`
	// CpusBusy and GpusBusy are the processor cores and GPUs that running
	// jobs have.
	CpusBusy int64 `json:"cpus_busy"`
	GpusBusy int64 `json:"gpus_busy"`
	// JobsDone counts jobs that finished; JobsCut, jobs that had to stop
	// before they finished.
	JobsDone int64 `json:"jobs_done"`
	JobsCut  int64 `json:"jobs_cut"`
	// BytesIn and BytesOut are what jobs' files moved into and out of the
	// machine.
	BytesIn  int64 `json:"bytes_in"`
	BytesOut int64 `json:"bytes_out"`
}

// BlockedBy are the categories of JobsBlockedBy that htc-zygote knows.
var BlockedBy = []string{"owner", "memory", "disk", "load", "draining", "starting", "fault", "unseen", "selftest", "vpn"}

// OtherBlock stands for any category that BlockedBy does not list.
const OtherBlock = "other"

const (
	// MaxReport is the most output of a report command that htc-zygote
	// keeps. Output that reaches it is refused, as it may have been cut.
	MaxReport = 4096
	// MaxReason is the most of JobsReason that is kept.
	MaxReason = 300
	// The most that the counters may say: more cores or GPUs than a machine
	// has, and more jobs or bytes than it could have dealt with, are cut to
	// these.
	maxBusy  = 1 << 20
	maxCount = 1 << 50
)

// ParseReport reads a report: lines of Name = Value, as HTCondor writes them.
// Names are matched in any case; other names, empty lines and lines starting
// with # are ignored. A string may be quoted. JobsBlockedBy is a list
// separated by commas or spaces. A number that is not a whole number of zero
// or more is an error; one too large to be true is cut.
func ParseReport(out string) (Report, error) {
	var r Report
	if len(out) >= MaxReport {
		return r, fmt.Errorf("a report of %d bytes or more is too long", MaxReport)
	}
	type counter struct {
		p   *int64
		max int64
	}
	counters := map[string]counter{
		"cpusbusy": {&r.CpusBusy, maxBusy}, "gpusbusy": {&r.GpusBusy, maxBusy}, "jobsdone": {&r.JobsDone, maxCount},
		"jobscut": {&r.JobsCut, maxCount}, "bytesin": {&r.BytesIn, maxCount}, "bytesout": {&r.BytesOut, maxCount},
	}
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			return Report{}, fmt.Errorf("report line %q has no =", cutLine(line))
		}
		name, value = strings.TrimSpace(name), unquote(strings.TrimSpace(value))
		switch key := strings.ToLower(name); key {
		case "jobsblockedby":
			r.JobsBlockedBy = nil
			for _, c := range strings.FieldsFunc(value, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' }) {
				if c = strings.ToLower(c); !slices.Contains(BlockedBy, c) {
					c = OtherBlock
				}
				if !slices.Contains(r.JobsBlockedBy, c) {
					r.JobsBlockedBy = append(r.JobsBlockedBy, c)
				}
			}
		case "jobsreason":
			r.JobsReason = reason(value)
		default:
			c, ok := counters[key]
			if !ok {
				continue
			}
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 {
				return Report{}, fmt.Errorf("report: %s = %q is not a whole number of zero or more", name, cutLine(value))
			}
			*c.p = min(n, c.max)
		}
	}
	return r, nil
}

// reason is a JobsReason as it is kept: valid UTF-8 without control or
// formatting characters, and at most MaxReason bytes.
func reason(s string) string {
	s = strings.Map(func(c rune) rune {
		if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) {
			return -1
		}
		return c
	}, strings.ToValidUTF8(s, ""))
	if len(s) <= MaxReason {
		return s
	}
	cut := MaxReason - len("...")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

func unquote(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

func cutLine(s string) string {
	if len(s) > 100 {
		return strings.ToValidUTF8(s[:100], "") + "..."
	}
	return s
}
