package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestReport(t *testing.T) {
	var out bytes.Buffer
	us := []usage{{busySeconds: 2.5, peakBytes: 1}, {busySeconds: 0, peakBytes: 3 << 20}}
	if err := writeReport(&out, "GPUs", []string{"GPU-apple0", "GPU-apple1"}, us); err != nil {
		t.Fatal(err)
	}
	want := `SlotMergeConstraint = StringListMember("GPU-apple0", AssignedGPUs)
UptimeGPUsSeconds = 2.500000
UptimeGPUsMemoryPeakUsage = 1
- GPUsSlot0
SlotMergeConstraint = StringListMember("GPU-apple1", AssignedGPUs)
UptimeGPUsSeconds = 0.000000
UptimeGPUsMemoryPeakUsage = 3
- GPUsSlot1
`
	if out.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", out.String(), want)
	}
}

// ticksAt is a closed channel of ticks at these offsets from a fixed time.
func ticksAt(offsets ...time.Duration) <-chan time.Time {
	start := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	ch := make(chan time.Time, len(offsets))
	for _, d := range offsets {
		ch <- start.Add(d)
	}
	close(ch)
	return ch
}

func seconds(from, to int) []time.Duration {
	var out []time.Duration
	for i := from; i <= to; i++ {
		out = append(out, time.Duration(i)*time.Second)
	}
	return out
}

func TestWatch(t *testing.T) {
	// The first reading only starts the count; each one after covers the
	// second before it. Then ten more, of which one comes an hour late.
	busy := []float64{100, 50, 50, 50, 50, 50, 50, 50, 50, 50, 50, 20, 20, 20, 20, 20, 20, 20, 20, 20, 20}
	memory := []int64{9 << 30, 1 << 20, 5 << 20, 2 << 20, 1, 1, 1, 1, 1, 1, 1, 7 << 20, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	ticks := append(seconds(0, 10), seconds(11, 19)...)
	ticks = append(ticks, time.Hour)
	n := 0
	read := func(id uint64) (sample, error) {
		if id != 42 {
			t.Errorf("read registry ID %d", id)
		}
		s := sample{BusyPercent: busy[n], MemoryBytes: memory[n]}
		n++
		return s, nil
	}
	var out bytes.Buffer
	o, _ := parseOptions(nil, noEnv)
	if err := watch(&out, o, []device{{RegistryID: 42}}, read, ticksAt(ticks...)); err != nil {
		t.Fatal(err)
	}
	want := `SlotMergeConstraint = StringListMember("GPU-apple0", AssignedGPUs)
UptimeGPUsSeconds = 5.000000
UptimeGPUsMemoryPeakUsage = 5
- GPUsSlot0
SlotMergeConstraint = StringListMember("GPU-apple0", AssignedGPUs)
UptimeGPUsSeconds = 2.200000
UptimeGPUsMemoryPeakUsage = 7
- GPUsSlot0
`
	if out.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", out.String(), want)
	}
	if n != len(busy) {
		t.Errorf("%d readings of %d", n, len(busy))
	}
}

func TestWatchTheListedGPUs(t *testing.T) {
	var read []uint64
	o, _ := parseOptions([]string{"-device", "1", "-tag", "Metal"}, noEnv)
	var out bytes.Buffer
	err := watch(&out, o, []device{{RegistryID: 7}, {RegistryID: 8}}, func(id uint64) (sample, error) {
		read = append(read, id)
		return sample{BusyPercent: 100}, nil
	}, ticksAt(seconds(0, 10)...))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range read {
		if id != 8 {
			t.Fatalf("read %v", read)
		}
	}
	if !strings.HasPrefix(out.String(), `SlotMergeConstraint = StringListMember("GPU-apple1", AssignedMetal)
UptimeMetalSeconds = 10.000000
UptimeMetalMemoryPeakUsage = 0
- MetalSlot0
`) || strings.Count(out.String(), "Slot") != 2 {
		t.Errorf("got:\n%s", out.String())
	}
}

func TestWatchFails(t *testing.T) {
	o, _ := parseOptions(nil, noEnv)
	broken := func(uint64) (sample, error) { return sample{}, errors.New("no statistics") }
	err := watch(&bytes.Buffer{}, o, []device{{}}, broken, ticksAt(0))
	if err == nil || err.Error() != "GPU-apple0: no statistics" {
		t.Errorf("error %v", err)
	}
	o, _ = parseOptions([]string{"-device", "3"}, noEnv)
	if err := watch(&bytes.Buffer{}, o, []device{{}}, broken, ticksAt(0)); err == nil {
		t.Error("watched no GPU")
	}
}
