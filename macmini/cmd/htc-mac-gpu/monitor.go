package main

import (
	"fmt"
	"io"
	"time"
)

// sample is one reading of a GPU: how busy it was, in percent, and how
// much memory the GPU's driver holds for everybody, in bytes.
type sample struct {
	BusyPercent float64
	MemoryBytes int64
}

// usage is what a GPU did since the last report.
type usage struct {
	busySeconds float64
	peakBytes   int64
}

// add counts a reading that covers the dt before it.
func (u *usage) add(s sample, dt time.Duration) {
	u.busySeconds += dt.Seconds() * s.BusyPercent / 100
	u.peakBytes = max(u.peakBytes, s.MemoryBytes)
}

// writeReport writes one ad per GPU in the form that STARTD_CRON metrics
// read, as condor_gpu_utilization does: the busy seconds and the peak of
// memory in MB, rounded up.
func writeReport(w io.Writer, tag string, ids []string, us []usage) error {
	pw := &printer{w: w}
	const mb = 1 << 20
	for i, id := range ids {
		pw.printf("SlotMergeConstraint = StringListMember(\"%s\", Assigned%s)\n", id, tag)
		pw.printf("Uptime%sSeconds = %.6f\n", tag, us[i].busySeconds)
		pw.printf("Uptime%sMemoryPeakUsage = %d\n", tag, (us[i].peakBytes+mb-1)/mb)
		pw.printf("- %sSlot%d\n", tag, i)
	}
	return pw.err
}

// Every sampleInterval the GPUs are read, and every reportEvery readings
// HTCondor hears about them.
const (
	sampleInterval = time.Second
	reportEvery    = 10
)

// watch reads the GPUs at every tick and reports to w. A tick more than two
// sample intervals after the one before counts as two intervals, so that
// a Mac that slept is not reported as busy for all that time. The first
// tick only starts the count.
func watch(w io.Writer, o *options, devices []device, read func(uint64) (sample, error), ticks <-chan time.Time) error {
	var ids []string
	var watched []device
	for i, d := range devices {
		id := gpuID(o, i)
		if wanted(o.Devices, i, id) {
			ids = append(ids, id)
			watched = append(watched, d)
		}
	}
	if len(ids) == 0 {
		return fmt.Errorf("no GPU to watch")
	}
	us := make([]usage, len(ids))
	var last time.Time
	n := 0
	for now := range ticks {
		dt := min(now.Sub(last), 2*sampleInterval)
		first := last.IsZero()
		last = now
		for i, d := range watched {
			s, err := read(d.RegistryID)
			if err != nil {
				return fmt.Errorf("%s: %w", ids[i], err)
			}
			if !first {
				us[i].add(s, dt)
			}
		}
		if first {
			continue
		}
		if n++; n%reportEvery == 0 {
			if err := writeReport(w, o.Tag, ids, us); err != nil {
				return err
			}
			clear(us)
		}
	}
	return nil
}
