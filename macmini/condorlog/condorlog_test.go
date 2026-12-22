//go:build unix

package condorlog

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// logs is a log directory and a follower of it, with a clock of its own.
type logs struct {
	t   *testing.T
	dir string
	out bytes.Buffer
	now time.Time
	fl  *Follower
}

func newLogs(t *testing.T, sources ...Source) *logs {
	l := &logs{t: t, dir: t.TempDir(), now: time.Unix(1_800_000_000, 0)}
	for i := range sources {
		sources[i].Path = filepath.Join(l.dir, sources[i].Path)
	}
	l.fl = &Follower{Out: &l.out, Sources: sources, Now: func() time.Time { return l.now }}
	return l
}

func (l *logs) path(name string) string { return filepath.Join(l.dir, name) }

func (l *logs) write(name, text string) {
	l.t.Helper()
	f, err := os.OpenFile(l.path(name), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		l.t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		l.t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		l.t.Fatal(err)
	}
}

// poll polls and returns what was written.
func (l *logs) poll() string {
	l.t.Helper()
	if err := l.fl.Poll(); err != nil {
		l.t.Fatal(err)
	}
	s := l.out.String()
	l.out.Reset()
	return s
}

func numbered(from, to int) string {
	var b strings.Builder
	for i := from; i <= to; i++ {
		fmt.Fprintf(&b, "12/22/26 10:00:00 line %d\n", i)
	}
	return b.String()
}

func prefixed(name, text string) string {
	var b strings.Builder
	for line := range strings.Lines(text) {
		b.WriteString(name + ": " + line)
	}
	return b.String()
}

// At first only the last lines that a source asks for are copied, and then
// whatever is written.
func TestStartsAtTheEnd(t *testing.T) {
	l := newLogs(t, Source{Name: "MasterLog", Path: "MasterLog", Lines: 50}, Source{Name: "StartLog", Path: "StartLog"})
	l.write("MasterLog", numbered(1, 100))
	l.write("StartLog", numbered(1, 10))
	if got, want := l.poll(), prefixed("MasterLog", numbered(51, 100)); got != want {
		t.Fatalf("first poll wrote\n%s\nwant\n%s", got, want)
	}
	if got := l.poll(); got != "" {
		t.Fatalf("a poll with nothing new wrote\n%s", got)
	}
	l.write("StartLog", numbered(11, 12))
	l.write("MasterLog", numbered(101, 101))
	if got, want := l.poll(), prefixed("MasterLog", numbered(101, 101))+prefixed("StartLog", numbered(11, 12)); got != want {
		t.Fatalf("then wrote\n%s\nwant\n%s", got, want)
	}
}

// A file with fewer lines than asked for is copied whole; so is one with no
// newline at its end.
func TestShortFileAtTheStart(t *testing.T) {
	l := newLogs(t, Source{Name: "MasterLog", Path: "MasterLog", Lines: 50})
	l.write("MasterLog", numbered(1, 3)+"half")
	if got, want := l.poll(), prefixed("MasterLog", numbered(1, 3)); got != want {
		t.Fatalf("wrote\n%s\nwant\n%s", got, want)
	}
	l.write("MasterLog", " a line\n")
	if got, want := l.poll(), "MasterLog: half a line\n"; got != want {
		t.Fatalf("wrote %q, want %q", got, want)
	}
}

// A log that is not there yet is read from its start when it comes.
func TestMissingFile(t *testing.T) {
	l := newLogs(t, Source{Name: "StartLog", Path: "StartLog", Lines: 5})
	if got := l.poll(); got != "" {
		t.Fatalf("without the file wrote\n%s", got)
	}
	l.write("StartLog", numbered(1, 20))
	if got, want := l.poll(), prefixed("StartLog", numbered(1, 20)); got != want {
		t.Fatalf("wrote\n%s\nwant\n%s", got, want)
	}
}

// HTCondor rotates a log by renaming it to .old and making a new one. What was
// written to the old one before is copied, then the new one from its start.
func TestRotation(t *testing.T) {
	l := newLogs(t, Source{Name: "StartLog", Path: "StartLog"})
	l.write("StartLog", numbered(1, 10))
	l.poll()
	l.write("StartLog", numbered(11, 12))
	if err := os.Rename(l.path("StartLog"), l.path("StartLog.old")); err != nil {
		t.Fatal(err)
	}
	if got, want := l.poll(), prefixed("StartLog", numbered(11, 12)); got != want {
		t.Fatalf("after the rename wrote\n%s\nwant\n%s", got, want)
	}
	// The new file is longer than the old one was when it is first seen.
	l.write("StartLog", numbered(13, 40))
	if got, want := l.poll(), prefixed("StartLog", numbered(13, 40)); got != want {
		t.Fatalf("with the new file wrote\n%s\nwant\n%s", got, want)
	}
	// And once more, with the new file there at once.
	l.write("StartLog", numbered(41, 41))
	if err := os.Rename(l.path("StartLog"), l.path("StartLog.old")); err != nil {
		t.Fatal(err)
	}
	l.write("StartLog", numbered(42, 43))
	if got, want := l.poll(), prefixed("StartLog", numbered(41, 43)); got != want {
		t.Fatalf("after the second rotation wrote\n%s\nwant\n%s", got, want)
	}
}

// A log that is emptied is read again from its start.
func TestTruncation(t *testing.T) {
	l := newLogs(t, Source{Name: "MasterLog", Path: "MasterLog"})
	l.write("MasterLog", numbered(1, 10))
	l.poll()
	if err := os.Truncate(l.path("MasterLog"), 0); err != nil {
		t.Fatal(err)
	}
	l.write("MasterLog", numbered(11, 12))
	if got, want := l.poll(), prefixed("MasterLog", numbered(11, 12)); got != want {
		t.Fatalf("wrote\n%s\nwant\n%s", got, want)
	}
}

// A symbolic link, or anything but a regular file, in a log's place is not
// read, and that is said once.
func TestRefusesWhatIsNotAFile(t *testing.T) {
	l := newLogs(t, Source{Name: "StartLog", Path: "StartLog", Lines: 5}, Source{Name: "MasterLog", Path: "MasterLog", Lines: 5})
	l.write("secret", "a secret\n")
	if err := os.Symlink(l.path("secret"), l.path("StartLog")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(l.path("MasterLog"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := "StartLog: [not read: it is a symbolic link]\nMasterLog: [not read: it is not a regular file]\n"
	if got := l.poll(); got != want {
		t.Fatalf("wrote %q, want %q", got, want)
	}
	l.write("secret", "another\n")
	if got := l.poll(); got != "" {
		t.Fatalf("then wrote %q", got)
	}
	// Once there is a file, it is read.
	if err := os.Remove(l.path("StartLog")); err != nil {
		t.Fatal(err)
	}
	l.write("StartLog", numbered(1, 2))
	if got, want := l.poll(), prefixed("StartLog", numbered(1, 2)); got != want {
		t.Fatalf("with a file wrote\n%s\nwant\n%s", got, want)
	}
}

// Of a long line, MaxLine bytes are copied, also when the line comes in parts.
func TestLongLines(t *testing.T) {
	l := newLogs(t, Source{Name: "StartLog", Path: "StartLog"})
	l.poll()
	long := strings.Repeat("x", MaxLine-1) + "é" + strings.Repeat("y", 3*MaxLine)
	l.write("StartLog", long[:MaxLine/2])
	if got := l.poll(); got != "" {
		t.Fatalf("half a line wrote %q", got)
	}
	l.write("StartLog", long[MaxLine/2:2*MaxLine])
	want := "StartLog: " + strings.Repeat("x", MaxLine-1) + cutMark + "\n"
	if got := l.poll(); got != want {
		t.Fatalf("a long line wrote %d bytes: %.80q...", len(got), got)
	}
	l.write("StartLog", long[2*MaxLine:]+"\nnext\n")
	if got := l.poll(); got != "StartLog: next\n" {
		t.Fatalf("after the long line wrote %.80q", got)
	}
}

// At most Burst bytes go at once, and then Rate a second. What is left out
// is counted.
func TestThrottle(t *testing.T) {
	l := newLogs(t, Source{Name: "StartLog", Path: "StartLog"})
	l.fl.Rate, l.fl.Burst = 1000, 4000
	l.poll()
	line := strings.Repeat("z", 89) + "\n" // 100 bytes with the name
	l.write("StartLog", strings.Repeat(line, 100))
	got := l.poll()
	if n := strings.Count(got, line); n != 40 || strings.Contains(got, "left out") {
		t.Fatalf("with a burst of 40 lines wrote %d lines:\n%s", n, got)
	}
	// Nothing until a quarter of the burst is back.
	l.now = l.now.Add(900 * time.Millisecond)
	l.write("StartLog", line)
	if got := l.poll(); got != "" {
		t.Fatalf("too soon wrote\n%s", got)
	}
	l.now = l.now.Add(200 * time.Millisecond)
	l.write("StartLog", line)
	got = l.poll()
	if want := "StartLog: [61 lines left out: too many to send]\nStartLog: " + line; got != want {
		t.Fatalf("wrote\n%s\nwant\n%s", got, want)
	}
	// The count is told when there is room, also without a line after it.
	l.write("StartLog", strings.Repeat(line, 20))
	l.poll()
	l.now = l.now.Add(time.Hour)
	if got := l.poll(); !strings.HasPrefix(got, "StartLog: [") || !strings.HasSuffix(got, " lines left out: too many to send]\n") {
		t.Fatalf("later wrote %q", got)
	}
}

// With D_CAT in the debug options, lines say their level, and only those of
// HTCondor's default level are copied, with the lines that continue them.
func TestDefaultLevel(t *testing.T) {
	l := newLogs(t, Source{Name: "StartLog", Path: "StartLog", Default: true}, Source{Name: "MasterLog", Path: "MasterLog"})
	l.poll()
	text := "12/22/26 10:00:00 (D_ALWAYS) kept\n" +
		"  continued\n" +
		"12/22/26 10:00:00 (D_ALWAYS:2) full debug\n" +
		"  its continuation\n" +
		"12/22/26 10:00:00 (pid:42) (D_ERROR) an error\n" +
		"12/22/26 10:00:00 (D_COMMAND) a command\n" +
		"12/22/26 10:00:00 (D_NETWORK|D_FAILURE) a failure\n" +
		"12/22/26 10:00:00 no level\n"
	l.write("StartLog", text)
	l.write("MasterLog", text)
	want := prefixed("StartLog",
		"12/22/26 10:00:00 (D_ALWAYS) kept\n"+
			"  continued\n"+
			"12/22/26 10:00:00 (pid:42) (D_ERROR) an error\n"+
			"12/22/26 10:00:00 (D_NETWORK|D_FAILURE) a failure\n"+
			"12/22/26 10:00:00 no level\n") + prefixed("MasterLog", text)
	if got := l.poll(); got != want {
		t.Fatalf("wrote\n%s\nwant\n%s", got, want)
	}
}

// Sources that Find names are followed too; one that appears after the first
// poll is read from its start.
func TestFind(t *testing.T) {
	l := newLogs(t)
	l.write("StarterLog.slot1", numbered(1, 3))
	l.fl.Find = func() []Source {
		names, _ := filepath.Glob(l.path("StarterLog.slot*"))
		var s []Source
		for _, n := range names {
			s = append(s, Source{Name: filepath.Base(n), Path: n})
		}
		return s
	}
	if got := l.poll(); got != "" {
		t.Fatalf("first poll wrote\n%s", got)
	}
	l.write("StarterLog.slot1", numbered(4, 4))
	l.write("StarterLog.slot2", numbered(1, 2))
	if got, want := l.poll(), prefixed("StarterLog.slot1", numbered(4, 4))+prefixed("StarterLog.slot2", numbered(1, 2)); got != want {
		t.Fatalf("wrote\n%s\nwant\n%s", got, want)
	}
}

// Run stops when alive says so, and copies what is left, a last line without
// its newline too.
func TestRunStops(t *testing.T) {
	l := newLogs(t, Source{Name: "MasterLog", Path: "MasterLog"})
	polls := 0
	alive := func() bool {
		polls++
		if polls == 2 {
			l.write("MasterLog", "12/22/26 10:00:00 ** condor_master EXITING")
		}
		return polls < 3
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := l.fl.Run(ctx, time.Millisecond, alive); err != nil {
		t.Fatal(err)
	}
	if got, want := l.out.String(), "MasterLog: 12/22/26 10:00:00 ** condor_master EXITING\n"; got != want {
		t.Fatalf("wrote %q, want %q", got, want)
	}
}

// The last lines are found also when they are far from a file's start, and
// not looked for further back than tailLimit.
func TestLastLines(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "f")
	body := strings.Repeat("a", tailLimit+10) + "\n" + numbered(1, 3)
	if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(name) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	size := int64(len(body))
	for _, c := range []struct {
		n    int
		want int64
	}{
		{0, size},
		{1, size - int64(len(numbered(3, 3)))},
		{3, size - int64(len(numbered(1, 3)))},
		{4, size - tailLimit},
	} {
		if got, err := lastLines(f, size, c.n); err != nil || got != c.want {
			t.Errorf("last %d lines start at %d, %v; want %d", c.n, got, err, c.want)
		}
	}
	// A long first line that is cut short is left out.
	l := newLogs(t, Source{Name: "MasterLog", Path: "MasterLog", Lines: 10})
	l.write("MasterLog", body)
	if got, want := l.poll(), prefixed("MasterLog", numbered(1, 3)); got != want {
		t.Fatalf("wrote %.200q, want %q", got, want)
	}
}
