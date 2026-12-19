package demo

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/release"
)

// The pretend machines' activity covers their last days, and goes on from
// there.
func TestPretendActivity(t *testing.T) {
	now := time.Date(2030, 1, 1, 12, 34, 0, 0, time.UTC)
	db, err := store.Open(filepath.Join(t.TempDir(), "x.db"), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	h, err := db.Register(t.Context(), store.Actor{Principal: "olive"}, key.PublicKey(), "one", "default")
	if err != nil {
		t.Fatal(err)
	}
	p := pretend(4)
	if err := db.SaveStatus(t.Context(), h.ID, p.status(now), func(*api.Status) []string { return nil }); err != nil {
		t.Fatal(err)
	}
	now = now.Add(9 * 24 * time.Hour)
	for range 2 {
		if err := db.Seen(t.Context(), h, "192.0.2.1"); err != nil {
			t.Fatal(err)
		}
		if err := pretendActive(t.Context(), db, now, 0); err != nil {
			t.Fatal(err)
		}
		now = now.Add(25 * time.Minute)
	}
	now = now.Add(-25 * time.Minute)
	created := now.Add(-25*time.Minute - activityHistory)
	ivs, err := db.Intervals(t.Context(), h.ID, created, now)
	if err != nil || len(ivs) == 0 || !ivs[0].Start.Equal(created) || !ivs[len(ivs)-1].End.Equal(now) {
		t.Fatalf("%d intervals, %v", len(ivs), err)
	}
	for i := 1; i < len(ivs); i++ {
		if !ivs[i].Start.Equal(ivs[i-1].End) {
			t.Errorf("a gap at %s", ivs[i].Start)
		}
	}
}

// At the start, only the first machines are made up; the rest are when the
// demo runs, and only of their last hours.
func TestPretendActivityFirst(t *testing.T) {
	now := time.Date(2030, 1, 1, 12, 34, 0, 0, time.UTC)
	db, err := store.Open(filepath.Join(t.TempDir(), "x.db"), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var ids []string
	for range fullHistory + 1 {
		key, err := release.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		h, err := db.Register(t.Context(), store.Actor{Principal: "olive"}, key.PublicKey(), "one", "default")
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SaveStatus(t.Context(), h.ID, pretend(4).status(now), func(*api.Status) []string { return nil }); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, h.ID)
	}
	created := now
	now = now.Add(12 * time.Hour)
	hosts, err := db.Hosts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hosts {
		if err := db.Seen(t.Context(), h, "192.0.2.1"); err != nil {
			t.Fatal(err)
		}
	}
	firsts := func() map[string]time.Time {
		out := map[string]time.Time{}
		for _, id := range ids {
			if ivs, err := db.Intervals(t.Context(), id, created, now); err != nil {
				t.Fatal(err)
			} else if len(ivs) > 0 {
				out[id] = ivs[0].Start
			}
		}
		return out
	}
	if err := pretendActive(t.Context(), db, now, fullHistory); err != nil {
		t.Fatal(err)
	}
	if got := firsts(); len(got) != fullHistory {
		t.Errorf("%d machines made up at the start", len(got))
	}
	if err := pretendActive(t.Context(), db, now, 0); err != nil {
		t.Fatal(err)
	}
	got := firsts()
	recent := 0
	for _, start := range got {
		if !start.Before(now.Add(-recentHistory)) {
			recent++
		}
	}
	if len(got) != fullHistory+1 || recent != 1 {
		t.Errorf("%d machines, %d of the last hours", len(got), recent)
	}
}
