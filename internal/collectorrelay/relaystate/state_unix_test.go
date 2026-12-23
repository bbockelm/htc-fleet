//go:build unix

package relaystate

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

func TestStateFileIsReadableWhateverTheUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	name := filepath.Join(t.TempDir(), "relay.json")
	want := State{Started: time.Unix(1, 0).UTC(), Updated: time.Unix(2, 0).UTC(), Upstreams: []UpstreamState{{Address: "cm:9618",
		Ads: map[string]AdState{FamilyStartd: {Failures: 3, LastError: "no", FailingSince: time.Unix(3, 0).UTC()}}}}}
	if err := Write(name, want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", info.Mode().Perm())
	}
	got, err := ReadState(name)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Started.Equal(want.Started) || got.Upstreams[0].Ads[FamilyStartd] != want.Upstreams[0].Ads[FamilyStartd] {
		t.Errorf("read %+v, wrote %+v", got, want)
	}
	if entries, _ := os.ReadDir(filepath.Dir(name)); len(entries) != 1 {
		t.Errorf("left %d files, want only the state file", len(entries))
	}
}

func TestRemoveTemps(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "relay.json")
	for _, f := range []string{name, name + ".123", name + ".x", filepath.Join(dir, "other.json.1")} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	RemoveTemps(name, slog.New(slog.DiscardHandler))
	entries, _ := os.ReadDir(dir)
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if !slices.Equal(left, []string{"other.json.1", "relay.json"}) {
		t.Errorf("left %q", left)
	}
}
