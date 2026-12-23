package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
)

// BenchmarkTakeActivity measures the intake of what machines send: "tick" is
// what one sends as it goes, an interval that continues the one before and the
// hour's counts so far; "backlog" is a full batch after a time out of touch.
func BenchmarkTakeActivity(b *testing.B) {
	key, err := release.GenerateKey()
	if err != nil {
		b.Fatal(err)
	}
	open := func(b *testing.B) (*Store, string, *time.Time) {
		at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
		s, err := Open(filepath.Join(b.TempDir(), "x.db"), func() time.Time { return at })
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = s.Close() })
		h, err := s.Register(b.Context(), Actor{Principal: "stan", Name: "Stan"}, key.PublicKey(), "a", "p")
		if err != nil {
			b.Fatal(err)
		}
		return s, h.ID, &at
	}
	b.Run("tick", func(b *testing.B) {
		s, id, at := open(b)
		first := int64(1)
		for b.Loop() {
			from := *at
			*at = at.Add(time.Minute)
			h := &api.ActivityHour{Start: from.Truncate(time.Hour), Source: "s", CPUCoreSeconds: int64(from.Minute()+1) * 60}
			next, err := s.TakeActivity(b.Context(), id, "s", first, []api.ActivityRecord{span(from, 1, api.ActivityWorking, ""), {Hour: h}}, lim, keep)
			if err != nil {
				b.Fatal(err)
			}
			first = next
		}
	})
	b.Run("backlog", func(b *testing.B) {
		s, id, at := open(b)
		first := int64(1)
		for b.Loop() {
			from := *at
			*at = at.Add(api.MaxActivityRecords / 2 * time.Minute)
			var records []api.ActivityRecord
			for i := range api.MaxActivityRecords / 2 {
				start := from.Add(time.Duration(i) * time.Minute)
				records = append(records, span(start, 1, api.ActivityStates[i%len(api.ActivityStates)], ""),
					api.ActivityRecord{Hour: &api.ActivityHour{Start: start.Truncate(time.Hour), Source: "s", CPUCoreSeconds: int64(start.Minute()+1) * 60}})
			}
			next, err := s.TakeActivity(b.Context(), id, "s", first, records, lim, keep)
			if err != nil || next != first+int64(len(records)) {
				b.Fatal(next, err)
			}
			first = next
		}
	})
}
