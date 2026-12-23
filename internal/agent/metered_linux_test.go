package agent

import "testing"

func TestIsMetered(t *testing.T) {
	// NMMetered: unknown, yes, no, guess-yes, guess-no
	for v, want := range []bool{false, true, false, true, false} {
		if got := isMetered(uint32(v)); got != want { //nolint:gosec // small
			t.Errorf("%d: %v", v, got)
		}
	}
	if (&Config{wslDir: wslReports}).defaultMetered() != nil {
		t.Error("in WSL, Windows says whether the network is metered")
	}
}
