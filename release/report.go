package release

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Report is what a component's report command says about the work it does.
// The counters are totals since the container started.
type Report struct {
	// JobsBlockedBy says why no job may start, as categories, such as owner,
	// memory, disk, load, fault, unseen, selftest, vpn or draining. Empty:
	// jobs may start.
	JobsBlockedBy []string `json:"jobs_blocked_by,omitempty"`
	// JobsReason says the same for people.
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

// maxReport is the most of a report's output that is read.
const maxReport = 16 << 10

// ParseReport reads a report: lines of Name = Value, as HTCondor writes them.
// Names are matched in any case; other names, empty lines and lines starting
// with # are ignored. A string may be quoted. JobsBlockedBy is a list
// separated by commas or spaces. A number that is not a whole number of zero
// or more is an error.
func ParseReport(out string) (Report, error) {
	var r Report
	if len(out) > maxReport {
		return r, fmt.Errorf("a report of %d bytes is longer than %d", len(out), maxReport)
	}
	counters := map[string]*int64{
		"cpusbusy": &r.CpusBusy, "gpusbusy": &r.GpusBusy, "jobsdone": &r.JobsDone, "jobscut": &r.JobsCut,
		"bytesin": &r.BytesIn, "bytesout": &r.BytesOut,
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
				if c = strings.ToLower(c); !slices.Contains(r.JobsBlockedBy, c) {
					r.JobsBlockedBy = append(r.JobsBlockedBy, c)
				}
			}
		case "jobsreason":
			r.JobsReason = value
		default:
			p := counters[key]
			if p == nil {
				continue
			}
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 {
				return Report{}, fmt.Errorf("report: %s = %q is not a whole number of zero or more", name, cutLine(value))
			}
			*p = n
		}
	}
	return r, nil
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
