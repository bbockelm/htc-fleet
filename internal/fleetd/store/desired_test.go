package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/release"
)

func signed(t *testing.T, version string) *release.Envelope {
	t.Helper()
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	r := &release.Release{Format: 1, Name: "r", Version: version,
		Components: []release.Component{{Name: "c", Image: "example.org/x@sha256:" + strings.Repeat("0", 64), Network: "none"}}}
	e, err := release.Sign(r, key)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// What a host is told keeps the commit that first assigned its release and
// values.
func TestDesiredCommit(t *testing.T) {
	x := openTimed(t)
	id := x.host("one")
	ctx := t.Context()
	if c, err := x.DesiredCommit(ctx, id); err != nil || c != "" {
		t.Errorf("before anything: %q %v", c, err)
	}
	one, two := signed(t, "1"), signed(t, "2")
	steps := []struct {
		d      *api.Desired
		commit string
		want   string
	}{
		{&api.Desired{Release: one, Values: map[string]string{"a": "1"}}, "A", "A"},
		{&api.Desired{Release: one, Values: map[string]string{"a": "1"}, Suspended: true}, "B", "A"},
		{&api.Desired{Release: one, Values: map[string]string{"a": "2"}}, "C", "C"},
		{&api.Desired{Release: two, Values: map[string]string{"a": "2"}}, "D", "D"},
		{&api.Desired{}, "E", "E"},
		{&api.Desired{Suspended: true}, "F", "E"},
	}
	for i, s := range steps {
		if err := x.SaveDesired(ctx, id, s.d, s.commit, ""); err != nil {
			t.Fatal(err)
		}
		if c, err := x.DesiredCommit(ctx, id); err != nil || c != s.want {
			t.Errorf("step %d: %q %v, want %q", i, c, err, s.want)
		}
	}
	all, err := x.DesiredCommits(ctx)
	if err != nil || len(all) != 1 || all[id] != "E" {
		t.Errorf("all: %v %v", all, err)
	}
	if d, err := x.LastDesired(ctx, id); err != nil || !d.Suspended {
		t.Errorf("last: %+v %v", d, err)
	}
}

// A database of an earlier version gets the column, and the hosts' commits
// are not known.
func TestDesiredCommitAdded(t *testing.T) {
	p := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE host_desired (host_id TEXT PRIMARY KEY, desired TEXT NOT NULL);
		INSERT INTO host_desired VALUES ('h', '{}')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if c, err := s.DesiredCommit(t.Context(), "h"); err != nil || c != "" {
		t.Errorf("%q %v", c, err)
	}
	// Told the same again, as after every restart, it is still not known.
	if err := s.SaveDesired(t.Context(), "h", &api.Desired{Suspended: true}, "live", ""); err != nil {
		t.Fatal(err)
	}
	if c, err := s.DesiredCommit(t.Context(), "h"); err != nil || c != "" {
		t.Errorf("told the same: %q %v", c, err)
	}
	// Told something else, it has the commit in force.
	if err := s.SaveDesired(t.Context(), "h", &api.Desired{Values: map[string]string{"a": "1"}}, "live", ""); err != nil {
		t.Fatal(err)
	}
	if c, err := s.DesiredCommit(t.Context(), "h"); err != nil || c != "live" {
		t.Errorf("told something else: %q %v", c, err)
	}
}

// Why a host was told to stop what it ran is kept with what it was told.
func TestDesiredStopped(t *testing.T) {
	x := openTimed(t)
	id := x.host("one")
	ctx := t.Context()
	stopped := func() string {
		h, err := x.Host(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return h.Stopped
	}
	if got := stopped(); got != "" {
		t.Errorf("before anything: %q", got)
	}
	if err := x.SaveDesired(ctx, id, &api.Desired{Release: signed(t, "1")}, "A", ""); err != nil {
		t.Fatal(err)
	}
	if err := x.SaveDesired(ctx, id, &api.Desired{}, "", "r 1 is no longer trusted"); err != nil {
		t.Fatal(err)
	}
	if got := stopped(); got != "r 1 is no longer trusted" {
		t.Errorf("stopped: %q", got)
	}
	if hosts, err := x.Hosts(ctx); err != nil || len(hosts) != 1 || hosts[0].Stopped != "r 1 is no longer trusted" {
		t.Errorf("hosts: %v", err)
	}
	if err := x.SaveDesired(ctx, id, &api.Desired{Release: signed(t, "2")}, "B", ""); err != nil {
		t.Fatal(err)
	}
	if got := stopped(); got != "" {
		t.Errorf("told to run something: %q", got)
	}
}
