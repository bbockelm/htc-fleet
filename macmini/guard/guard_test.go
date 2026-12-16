package guard

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func pids(ps []Proc) []int {
	var out []int
	for _, p := range ps {
		out = append(out, p.PID)
	}
	slices.Sort(out)
	return out
}

func TestFamilyByDescent(t *testing.T) {
	f := Family{}
	f.Adopt(Proc{PID: 10, Started: 1})
	all := []Proc{{PID: 12, Parent: 11, Started: 3}, {PID: 10, Parent: 1, Started: 1}, {PID: 11, Parent: 10, Started: 2}, {PID: 99, Parent: 1, Started: 1}}
	if got := pids(f.Members(all)); !slices.Equal(got, []int{10, 11, 12}) {
		t.Fatal("listed before the parent:", got)
	}
	// The first two exit; the grandchild now belongs to launchd and has a child.
	all = []Proc{{PID: 12, Parent: 1, Started: 3}, {PID: 13, Parent: 12, Started: 4}, {PID: 99, Parent: 1, Started: 1}}
	if got := pids(f.Members(all)); !slices.Equal(got, []int{12, 13}) {
		t.Fatal("a daemon got away:", got)
	}
	// Its number is taken by a stranger.
	if got := pids(f.Members([]Proc{{PID: 12, Parent: 1, Started: 9}})); got != nil {
		t.Fatal("a stranger was taken for the job:", got)
	}
}

func TestFamilyByAccount(t *testing.T) {
	f := Family{UID: 450}
	got := pids(f.Members([]Proc{{PID: 2, UID: 450}, {PID: 3, UID: 501}, {PID: 4, UID: 450, Parent: 1}}))
	if !slices.Equal(got, []int{2, 4}) {
		t.Fatal(got)
	}
}

func TestVerdict(t *testing.T) {
	now := time.Unix(1000, 0)
	l := Limits{MemoryBytes: 100, Leave: 10 * time.Second}
	two := []Proc{{Footprint: 60, Resident: 10}, {Footprint: 5, Resident: 39}}
	for _, c := range []struct {
		name string
		s    Seen
		kill bool
	}{
		{"within the limit", Seen{Now: now, Members: two}, false},
		{"mapped weights count", Seen{Now: now, Members: append(slices.Clone(two), Proc{Resident: 2})}, true},
		{"owner just back", Seen{Now: now, Members: two, OwnerBack: now.Add(-9 * time.Second)}, false},
		{"owner back for long", Seen{Now: now, Members: two, OwnerBack: now.Add(-10 * time.Second)}, true},
		{"out of memory", Seen{Now: now, Members: two, Critical: true}, true},
		{"no job", Seen{Now: now, Critical: true, OwnerBack: now.Add(-time.Hour)}, false},
	} {
		if got := l.Verdict(c.s); (got != "") != c.kill {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}

func TestWipe(t *testing.T) {
	base := t.TempDir()
	uid := os.Getuid()
	make := func(parts ...string) string {
		p := filepath.Join(append([]string{base}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	precious := make("home", "precious")
	gone := []string{
		make("tmp", "left"), make("folders", "ab", "cd", "C", "com.apple.metal", "cache"),
		make("folders", "ab", "cd", "T", "x"),
	}
	oldJob := make("execute", "dir_1", "scratch", "secret")
	kept := []string{precious, make("execute", "dir_2", "scratch", "input"), make("execute", "other", "x"), make("folders", "ab", "cd", "other", "x")}
	// Links must be removed, not followed.
	if err := os.Symlink(filepath.Dir(precious), filepath.Join(base, "tmp", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(precious), filepath.Join(base, "folders", "ab", "cd", "X")); err != nil {
		t.Fatal(err)
	}
	wipe := func(uid int) error {
		return Wipe(uid, []string{filepath.Join(base, "tmp"), filepath.Join(base, "missing")}, filepath.Join(base, "folders"),
			filepath.Join(base, "execute"), filepath.Join(base, "execute", "dir_2", "scratch"))
	}
	if err := wipe(uid + 1); err != nil {
		t.Fatal(err)
	}
	for _, p := range append(slices.Clone(gone), kept...) {
		if _, err := os.Lstat(p); err != nil {
			t.Error("another account's file was removed:", p)
		}
	}
	if _, err := os.Lstat(oldJob); err == nil {
		t.Error("the last job's directory was left because HTCondor owns it")
	}
	if err := wipe(uid); err != nil {
		t.Fatal(err)
	}
	for _, p := range gone {
		if _, err := os.Lstat(p); err == nil {
			t.Error("left behind:", p)
		}
	}
	for _, p := range kept {
		if _, err := os.Lstat(p); err != nil {
			t.Error("removed:", p)
		}
	}
	if Wipe(0, nil, base, base, filepath.Join(base, "dir_2")) == nil {
		t.Error("root was accepted")
	}
	for _, keep := range []string{"", base, filepath.Join(base, "execute"), "/elsewhere"} {
		if Wipe(uid, nil, base, filepath.Join(base, "execute"), keep) == nil {
			t.Errorf("the running job's directory %q was accepted", keep)
		}
	}
}

func TestSegments(t *testing.T) {
	const ipcs = `IPC status from <running system> as of Wed Dec 16 11:46:02 CST 2026
T     ID     KEY        MODE       OWNER    GROUP
Shared Memory:
m  65536 0x00000000 --rw------- _htcjob1    _htcjob
m  65537 0x00000000 --rw------- student    staff
Semaphores:
s  65538 0x00000000 --ra------- _htcjob1    _htcjob
`
	if got := Segments(ipcs, "_htcjob1"); !slices.Equal(got, []string{"-m", "65536", "-s", "65538"}) {
		t.Error(got)
	}
}
