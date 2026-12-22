package logstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

type tester struct {
	t   *testing.T
	s   *Store
	dir string
	lim Limits
	at  time.Time
}

func newTester(t *testing.T, lim Limits) *tester {
	t.Helper()
	x := &tester{t: t, dir: filepath.Join(t.TempDir(), "logs"), lim: lim, at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	x.open()
	return x
}

func (x *tester) open() {
	x.t.Helper()
	var err error
	if x.s, err = Open(x.dir, x.lim, func() time.Time { return x.at }); err != nil {
		x.t.Fatal(err)
	}
}

func (x *tester) send(id, source, stream string, first int64, text ...string) int64 {
	x.t.Helper()
	lines := make([]Line, len(text))
	for i, v := range text {
		lines[i] = Line{Time: x.at, Text: v}
	}
	next, err := x.s.Append(id, source, stream, first, lines)
	if err != nil {
		x.t.Fatal(err)
	}
	return next
}

// shown is what a page holds, with gaps as "-N-" and a new start as "***".
func shown(p *Page) string {
	var out []string
	for _, e := range p.Entries {
		switch {
		case e.Restarted:
			out = append(out, "***")
		case e.Missing > 0:
			out = append(out, fmt.Sprintf("-%d-", e.Missing))
		default:
			out = append(out, e.Text)
		}
	}
	return strings.Join(out, " ")
}

func (x *tester) read(id string, q Query) *Page {
	x.t.Helper()
	if q.Source == "" {
		q.Source = "a"
	}
	if q.Limit == 0 {
		q.Limit = 5000
	}
	p, err := x.s.Read(id, q)
	if err != nil {
		x.t.Fatal(err)
	}
	return p
}

func (x *tester) want(want string) {
	x.t.Helper()
	if got := shown(x.read("h", Query{})); got != want {
		x.t.Errorf("the log is %q, want %q", got, want)
	}
}

var roomy = Limits{PerHost: 10 << 20, Total: 100 << 20, Keep: 24 * time.Hour}

func TestRepeatsAndGaps(t *testing.T) {
	x := newTester(t, roomy)
	if next := x.send("h", "a", "s1", 1, "1", "2"); next != 3 {
		t.Errorf("next = %d", next)
	}
	if next := x.send("h", "a", "s1", 1, "1", "2", "3"); next != 4 { // an answer was lost
		t.Errorf("next = %d", next)
	}
	x.want("1 2 3")
	// Lines 4 to 6 were dropped: the service asks once.
	if next := x.send("h", "a", "s1", 7, "7"); next != 4 {
		t.Errorf("next = %d", next)
	}
	x.want("1 2 3")
	if next := x.send("h", "a", "s1", 7, "7"); next != 8 {
		t.Errorf("next = %d", next)
	}
	x.want("1 2 3 -3- 7")
	// Another stream starts over.
	if next := x.send("h", "a", "s2", 1, "one"); next != 2 {
		t.Errorf("next = %d", next)
	}
	x.want("1 2 3 -3- 7 *** one")
	x.open() // as after a restart
	if next := x.send("h", "a", "s2", 1, "one", "two"); next != 3 {
		t.Errorf("next after a restart = %d", next)
	}
	x.want("1 2 3 -3- 7 *** one two")
	if next := x.send("h", "a", "s2", 50); next != 3 { // without lines it is a question
		t.Errorf("next = %d", next)
	}
	if got := shown(x.read("h2", Query{})); got != "" {
		t.Errorf("another host has %q", got)
	}
}

// A crash may leave half a line.
func TestHalfALine(t *testing.T) {
	x := newTester(t, roomy)
	x.send("h", "a", "s", 1, "1", "2")
	files := mustGlob(t, filepath.Join(x.dir, "h", "a", "*.log"))
	if len(files) != 1 {
		t.Fatal(files)
	}
	f, err := os.OpenFile(files[0], os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // in a test's directory
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("L 1893456000000 3 thr"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	x.open()
	if next := x.send("h", "a", "s", 3, "3"); next != 4 {
		t.Errorf("next = %d", next)
	}
	x.want("1 2 3")
}

func TestNames(t *testing.T) {
	x := newTester(t, roomy)
	for _, c := range []struct {
		id, source, stream string
		first              int64
	}{
		{"h", "", "s", 1}, {"h", "..", "s", 1}, {"h", "a/b", "s", 1}, {"h", "a\\b", "s", 1}, {"h", ".a", "s", 1}, {"h", "a\x00", "s", 1},
		{"h", "a\n", "s", 1}, {"h", "a", "", 1}, {"h", "a", "s s", 1}, {"h", "a", "s\n", 1}, {"h", "a", "s", 0}, {"h", "a", "s", -1},
		{"h", "a", "s", 1<<53 + 1}, {"../h", "a", "s", 1}, {"h", strings.Repeat("a", 65), "s", 1},
	} {
		if _, err := x.s.Append(c.id, c.source, c.stream, c.first, []Line{{Text: "x"}}); !errors.Is(err, ErrBatch) {
			t.Errorf("%q %q %q %d: %v", c.id, c.source, c.stream, c.first, err)
		}
	}
	if names := mustGlob(t, filepath.Join(x.dir, "*")); len(names) != 0 {
		t.Errorf("made %v", names)
	}
}

func mustGlob(t *testing.T, pattern string) []string {
	t.Helper()
	out, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLimitForOne(t *testing.T) {
	x := newTester(t, Limits{PerHost: 400 << 10, Total: 100 << 20, Keep: time.Hour})
	text := strings.Repeat("x", 1000)
	for n := int64(1); n <= 1000; n++ {
		x.send("h", "a", "s", n, text)
	}
	x.send("h", "quiet", "q", 1, "still here")
	size := int64(0)
	for _, f := range mustGlob(t, filepath.Join(x.dir, "h", "*", "*.log")) {
		info, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		size += info.Size()
	}
	if size > x.lim.PerHost || size < x.lim.PerHost/2 || size != x.s.total.Load() {
		t.Errorf("%d bytes, counted %d", size, x.s.total.Load())
	}
	p := x.read("h", Query{})
	if n := len(p.Entries); n == 0 || p.Entries[n-1].Seq != 1000 {
		t.Errorf("%d lines; the newest is not there", n)
	}
	if next := x.send("h", "a", "s", 1001); next != 1001 {
		t.Errorf("next = %d", next)
	}
	// The same after a restart.
	before := x.s.total.Load()
	x.open()
	if x.s.total.Load() != before {
		t.Errorf("counted %d, then %d", before, x.s.total.Load())
	}
}

// When all have too much, the one with most loses it, and not the others.
func TestLimitForAll(t *testing.T) {
	x := newTester(t, Limits{PerHost: 400 << 10, Total: 500 << 10, Keep: time.Hour})
	text := strings.Repeat("x", 1000)
	for i := range 10 {
		x.send(fmt.Sprintf("small%d", i), "a", "s", 1, text, text)
	}
	for n := int64(1); n <= 1000; n++ {
		x.send("big1", "a", "s", n, text)
		x.send("big2", "a", "s", n, text)
	}
	if got := x.s.total.Load(); got > x.lim.Total {
		t.Errorf("%d bytes", got)
	}
	for i := range 10 {
		if n := len(x.read(fmt.Sprintf("small%d", i), Query{}).Entries); n != 2 {
			t.Errorf("small%d has %d lines", i, n)
		}
	}
}

func TestManySources(t *testing.T) {
	x := newTester(t, roomy)
	for i := range 3 * MaxSources {
		x.at = x.at.Add(time.Second)
		x.send("h", fmt.Sprintf("s%d", i), "s", 1, "x")
		x.send("h", fmt.Sprintf("asked%d", i), "s", 9, "x") // only ever asked
	}
	if n := len(x.s.Sources("h")); n != MaxSources {
		t.Errorf("%d sources", n)
	}
	if n := len(mustGlob(t, filepath.Join(x.dir, "h", "*"))); n != MaxSources {
		t.Errorf("%d directories", n)
	}
	if n := len(x.s.hosts["h"].sources); n > 3*MaxSources {
		t.Errorf("%d sources in memory", n)
	}
}

func TestAge(t *testing.T) {
	x := newTester(t, roomy)
	x.send("h", "a", "s", 1, "old", "lines", strings.Repeat("x", 300))
	old := x.at
	x.at = x.at.Add(25 * time.Hour)
	x.send("h", "b", "s", 1, "new")
	if err := x.s.Prune(); err != nil {
		t.Fatal(err)
	}
	x.want("")
	if got := shown(x.read("h", Query{Source: "b"})); got != "new" {
		t.Errorf("b has %q", got)
	}
	if src := x.s.Sources("h"); len(src) != 2 || !src[0].Last.Equal(old) {
		t.Errorf("%+v", src)
	}
	x.open()
	if next := x.send("h", "a", "s", 1, "old", "lines", "x", "4"); next != 5 {
		t.Errorf("next = %d", next)
	}
	x.want("4")
}

func TestRead(t *testing.T) {
	x := newTester(t, Limits{PerHost: 250 << 10, Total: 1 << 30, Keep: time.Hour}) // small files
	start := x.at
	for n := int64(1); n <= 3000; n++ {
		x.at = start.Add(time.Duration(n) * time.Second)
		x.send("h", "a", "s", n, fmt.Sprintf("Line %d of many", n))
	}
	if n := len(mustGlob(t, filepath.Join(x.dir, "h", "a", "*"))); n < 5 {
		t.Fatalf("%d files: the test tests nothing", n)
	}
	p := x.read("h", Query{Limit: 700})
	last := p.Newer
	seen := int64(3001)
	for {
		for i := len(p.Entries) - 1; i >= 0; i-- {
			if seen--; p.Entries[i].Seq != seen {
				t.Fatalf("got line %d, want %d", p.Entries[i].Seq, seen)
			}
		}
		if p.Older == "" {
			break
		}
		p = x.read("h", Query{Limit: 700, Before: p.Older})
	}
	if seen != 1 {
		t.Errorf("ended at %d", seen)
	}
	if got := shown(x.read("h", Query{Text: "LINE 1777"})); got != "Line 1777 of many" {
		t.Errorf("search: %q", got)
	}
	if p := x.read("h", Query{From: start.Add(100 * time.Second), To: start.Add(102 * time.Second)}); shown(p) != "Line 100 of many Line 101 of many" {
		t.Errorf("range: %q", shown(p))
	}
	// Following.
	if p := x.read("h", Query{After: last}); len(p.Entries) != 0 || p.Newer != last {
		t.Errorf("%+v", p)
	}
	arrived := x.s.Arrived("h")
	x.send("h", "a", "s", 3001, "a", "b", "c")
	select {
	case <-arrived:
	default:
		t.Error("nobody was told")
	}
	p = x.read("h", Query{After: last, Limit: 2})
	if shown(p) != "a b" || !p.More {
		t.Errorf("%q %v", shown(p), p.More)
	}
	if p = x.read("h", Query{After: p.Newer, Limit: 2}); shown(p) != "c" || p.More {
		t.Errorf("%q %v", shown(p), p.More)
	}
	if p := x.read("h", Query{After: "0.0"}); !p.Removed || len(p.Entries) == 0 {
		t.Errorf("removed = %v, %d lines", p.Removed, len(p.Entries))
	}
	for _, bad := range []string{"x", "1", "-1.2", "1.-2", "1.x", "1.2.3"} {
		for _, q := range []Query{{Source: "a", Before: bad}, {Source: "a", After: bad}} {
			if _, err := x.s.Read("h", q); !errors.Is(err, ErrQuery) {
				t.Errorf("%+v: %v", q, err)
			}
		}
	}
	// A position inside a line or past the end breaks nothing.
	for _, odd := range []string{"1.3", "3.999999999", "999999999.1", "9223372036854775807.9223372036854775807"} {
		x.read("h", Query{Before: odd})
		x.read("h", Query{After: odd})
	}
	var out strings.Builder
	calls := 0
	if err := x.s.Write(&out, "h", Query{Source: "a", Text: "of many"}, func() error { calls++; return nil }); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(out.String(), "\n"); n != 3000 || calls < 5 || !strings.HasPrefix(out.String(), "2030-01-01T00:00:01.000Z Line 1 of many\n") {
		t.Errorf("%d lines, %d calls", n, calls)
	}
}

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"plain":                   "plain",
		"é 漢字":                    "é 漢字",
		"\x1b[31mred\x1b[0m":      "red",
		"\x1b[38;5;196mred\x1b[K": "red",
		"a\x1b]0;title\x07b":      "ab",
		"a\x1b]8;;http://evil\x1b\\link\x1b]8;;\x1b\\": "alink",
		"a\x1bPq#0\x1b\\b":              "ab",
		"\x1b(Bx":                       "x",
		"\x1bcx":                        "x",
		"a\U0000009b31mb":               "ab",
		"a\U0000009d0;t\U0000009cb":     "ab",
		"unfinished \x1b]0;all of this": "unfinished 0;all of this",
		"end\x1b":                       "end",
		"end\x1b[":                      "end",
		"a\tb\r":                        "a b",
		"a\nb":                          "a b",
		"a\x00\x08b":                    "ab",
		"\U0000202eevil\U00002066":      "evil",
		"a\U00002028b":                  "a b",
		"bad \xff\xfe utf8":             "bad  utf8",
	} {
		if got := Clean(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
	long := Clean(strings.Repeat("漢", MaxLine))
	if len(long) > MaxLine || !strings.HasSuffix(long, " [cut]") || !utf8.ValidString(long) {
		t.Errorf("%d bytes, ends %q", len(long), long[len(long)-20:])
	}
}

func FuzzClean(f *testing.F) {
	for _, s := range []string{"\x1b[31mred", "a\x1b]0;t\x07b", "\x1b\x1b[[0m", "\U0000009b\U0000009d", "\x1b[\x1b]\x1b\\"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		out := Clean(s)
		if len(out) > MaxLine || !utf8.ValidString(out) {
			t.Fatalf("%q", out)
		}
		for _, r := range out {
			if r < 0x20 || (r >= 0x7f && r < 0xa0) {
				t.Fatalf("%q has %U", out, r)
			}
		}
		if again := Clean(out); again != out {
			t.Fatalf("%q, then %q", out, again)
		}
	})
}

func TestAtOnce(t *testing.T) {
	x := newTester(t, Limits{PerHost: 100 << 10, Total: 300 << 10, Keep: time.Hour})
	text := strings.Repeat("y", 500)
	var wg sync.WaitGroup
	for i := range 8 {
		id := fmt.Sprintf("h%d", i)
		wg.Go(func() {
			for n := int64(1); n <= 300; n++ {
				if _, err := x.s.Append(id, "a", "s", n, []Line{{Text: text}}); err != nil {
					t.Error(err)
					return
				}
			}
		})
		wg.Go(func() {
			for range 50 {
				if _, err := x.s.Read(id, Query{Source: "a", Limit: 100}); err != nil {
					t.Error(err)
				}
				if err := x.s.Prune(); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if got := x.s.total.Load(); got > x.lim.Total {
		t.Errorf("%d bytes", got)
	}
}

// hideH is a view that does not show lines that start with "h", and puts a
// count in place of each run of them.
var hideH = &View{
	Line:   func(s string) (string, bool) { return strings.ToUpper(s), !strings.HasPrefix(s, "h") },
	Hidden: func(n int64) string { return fmt.Sprintf("(%d)", n) },
}

// Lines that a view hides are one entry for each run of them, on every page
// of a read back or forward, and in a download; a search finds neither.
func TestHiddenRuns(t *testing.T) {
	x := newTester(t, roomy)
	x.send("h", "a", "s", 1, "a", "h1", "h2", "b", "h3", "c", "d", "h4", "h5", "h6")
	if got := shown(x.read("h", Query{Shown: hideH})); got != "A (2) B (1) C D (3)" {
		t.Errorf("all: %q", got)
	}
	// Back, two entries a page: a run is never split by a page's end.
	var pages []string
	p := x.read("h", Query{Shown: hideH, Limit: 2})
	for {
		pages = append([]string{shown(p)}, pages...)
		if p.Older == "" {
			break
		}
		p = x.read("h", Query{Shown: hideH, Limit: 2, Before: p.Older})
	}
	if got := strings.Join(pages, " | "); got != "A | (2) B | (1) C | D (3)" {
		t.Errorf("back: %q", got)
	}
	// Forward, two entries a page.
	pages = nil
	p = x.read("h", Query{Shown: hideH, Limit: 2, After: "0.0"})
	for len(p.Entries) > 0 {
		pages = append(pages, shown(p))
		p = x.read("h", Query{Shown: hideH, Limit: 2, After: p.Newer})
	}
	if got := strings.Join(pages, " | "); got != "A (2) | B (1) | C D | (3)" {
		t.Errorf("forward: %q", got)
	}
	if got := shown(x.read("h", Query{Shown: hideH, Text: "h"})); got != "" {
		t.Errorf("a search for hidden lines found %q", got)
	}
	if got := shown(x.read("h", Query{Shown: hideH, Text: "c"})); got != "C" {
		t.Errorf("a search found %q", got)
	}
	var out strings.Builder
	if err := x.s.Write(&out, "h", Query{Source: "a", Shown: hideH}, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	var texts []string
	for line := range strings.Lines(out.String()) {
		_, text, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		texts = append(texts, text)
	}
	if got := strings.Join(texts, " "); got != "A (2) B (1) C D (3)" {
		t.Errorf("download: %q", got)
	}
	// Without a view every line is there.
	if got := shown(x.read("h", Query{})); got != "a h1 h2 b h3 c d h4 h5 h6" {
		t.Errorf("unchanged: %q", got)
	}
}
