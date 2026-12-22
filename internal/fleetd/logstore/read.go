package logstore

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"
)

// Query chooses lines of one source.
type Query struct {
	Source   string
	From, To time.Time // zero for no limit
	Text     string    // words that must all occur
	// Before and After are positions that a Page gave. With Before the lines
	// are the last ones before it, and with After the first ones after it.
	// Without either they are the last ones of all.
	Before, After string
	Limit         int
	// Shown, if not nil, is how the reader sees the lines.
	Shown *View
}

// View is how a reader sees the lines of a log.
type View struct {
	// Line changes a line's text before it is matched and given, and says
	// whether the line is shown at all.
	Line func(string) (string, bool)
	// Hidden is the text of the entry that stands for n lines in a row that
	// are not shown. A search finds neither those lines nor the entry.
	Hidden func(n int64) string
}

// Entry is a line, or a note between two lines.
type Entry struct {
	Time time.Time
	Seq  int64
	Text string
	// Missing is how many lines are missing here. The entry is then no line.
	Missing int64
	// Restarted says that the machine started counting anew here, so that it
	// is not known whether lines are missing. The entry is then no line.
	Restarted bool
}

// Page is the answer to a Query, oldest line first.
type Page struct {
	Entries []Entry
	// Older is a position to look before, or "" if there is nothing older.
	Older string
	// Newer is a position to look after.
	Newer string
	// More says that there may be more after Newer already.
	More bool
	// Removed says that lines right after the position After are gone.
	Removed bool
}

// searchTime is how long a read looks before it answers with what it has.
const searchTime = 3 * time.Second

// ErrQuery is for a query with a position that no Page gave.
var ErrQuery = errors.New("not a position in this log")

type record struct {
	kind byte
	ms   int64
	a, b int64
	text string
}

// parse reads a line of a file, with its newline.
func parse(line []byte) (record, bool) {
	var r record
	f := strings.SplitN(strings.TrimSuffix(string(line), "\n"), " ", 4)
	if len(f) != 4 || len(f[0]) != 1 || line[len(line)-1] != '\n' {
		return r, false
	}
	var err1, err2, err3 error
	r.kind, r.text = f[0][0], f[3]
	r.ms, err1 = strconv.ParseInt(f[1], 10, 64)
	r.a, err2 = strconv.ParseInt(f[2], 10, 64)
	if r.kind == kindGap {
		r.b, err3 = strconv.ParseInt(f[3], 10, 64)
	}
	return r, err1 == nil && err2 == nil && err3 == nil
}

type position struct{ file, offset int64 }

func (p position) String() string { return fmt.Sprintf("%d.%d", p.file, p.offset) }

func parsePosition(s string) (p position, err error) {
	a, b, _ := strings.Cut(s, ".")
	p.file, err = strconv.ParseInt(a, 10, 64)
	if err == nil {
		p.offset, err = strconv.ParseInt(b, 10, 64)
	}
	if err != nil || p.file < 0 || p.offset < 0 {
		return p, ErrQuery
	}
	return p, nil
}

// match decides which records a reader wants.
type match struct {
	from, to int64
	words    []string
	shown    *View
}

// What match.entry finds in a record.
const (
	skipped = iota // nothing for the reader
	given          // an entry
	hidden         // a line that the reader does not see, but is told of
)

func newMatch(q *Query) match {
	m := match{to: 1<<63 - 1, words: strings.Fields(strings.ToLower(q.Text)), shown: q.Shown}
	if !q.From.IsZero() {
		m.from = q.From.UnixMilli()
	}
	if !q.To.IsZero() {
		m.to = q.To.UnixMilli()
	}
	return m
}

func (m match) entry(line []byte) (Entry, int) {
	r, ok := parse(line)
	if !ok || r.kind == kindHeader || r.ms < m.from || r.ms >= m.to {
		return Entry{}, skipped
	}
	e := Entry{Time: time.UnixMilli(r.ms)}
	unless := func(skip bool) int {
		if skip {
			return skipped
		}
		return given
	}
	switch r.kind {
	case kindGap:
		e.Missing = r.b - r.a + 1
		return e, unless(len(m.words) > 0)
	case kindStream:
		e.Restarted = true
		return e, unless(len(m.words) > 0)
	}
	e.Seq, e.Text = r.a, r.text
	if m.shown != nil {
		var shown bool
		if e.Text, shown = m.shown.Line(e.Text); !shown {
			if len(m.words) > 0 {
				return e, skipped
			}
			return e, hidden
		}
	}
	if len(m.words) > 0 {
		low := strings.ToLower(e.Text)
		for _, w := range m.words {
			if !strings.Contains(low, w) {
				return e, skipped
			}
		}
	}
	return e, given
}

// run counts hidden lines in a row.
type run struct {
	n    int64
	at   time.Time // of the newest
	from position  // where to read them again
}

// add counts a hidden line at a position: a reader going forward gives the
// first's, and one going back the last's.
func (r *run) add(e Entry, at position, forward bool) {
	if r.n == 0 {
		r.from = at
	}
	if r.n == 0 || forward {
		r.at = e.Time
	}
	r.n++
}

// entry is the entry that stands for the run, and starts a new one.
func (r *run) entry(m match) Entry {
	e := Entry{Time: r.at, Text: m.shown.Hidden(r.n)}
	*r = run{}
	return e
}

// snapshot lists a source's files as they are now.
func (s *Store) snapshot(id, name string) (func(int64) string, []file) {
	h := s.host(id, false)
	if h == nil {
		return nil, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	src := h.sources[name]
	if src == nil {
		return nil, nil
	}
	return src.path, append([]file(nil), src.files...)
}

// content reads the first size bytes of a file. A file that has been removed
// meanwhile is empty.
func content(path string, size int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // made from a checked name and a number
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, size))
	return data[:bytes.LastIndexByte(data, '\n')+1], err
}

// Read answers a query about a machine's log.
func (s *Store) Read(id string, q Query) (*Page, error) {
	path, files := s.snapshot(id, q.Source)
	p := &Page{Entries: []Entry{}}
	if len(files) == 0 {
		return p, nil
	}
	if q.After != "" {
		return p, s.readAfter(p, path, files, q)
	}
	last := files[len(files)-1]
	p.Newer = position{last.n, last.size}.String()
	before := position{last.n, last.size}
	if q.Before != "" {
		var err error
		if before, err = parsePosition(q.Before); err != nil {
			return nil, err
		}
	}
	m, stop := newMatch(&q), time.Now().Add(searchTime)
	var back []Entry // newest first
	var hid run
	// told gives the entry for the hidden lines that came before, if there
	// is room, or else sets Older to read them again and reports false.
	told := func() bool {
		if hid.n == 0 {
			return true
		}
		if len(back) == q.Limit {
			p.Older = hid.from.String()
			return false
		}
		back = append(back, hid.entry(m))
		return true
	}
	for i := len(files) - 1; i >= 0; i-- {
		f := files[i]
		if f.n > before.file {
			continue
		}
		size := f.size
		if f.n == before.file {
			size = min(size, before.offset)
		}
		data, err := content(path(f.n), size)
		if err != nil {
			return nil, err
		}
		for end := len(data); end > 0; {
			start := bytes.LastIndexByte(data[:end-1], '\n') + 1
			e, found := m.entry(data[start:end])
			if found == hidden {
				hid.add(e, position{f.n, int64(end)}, false)
			}
			if found == given && !told() {
				p.Entries = reverse(back)
				return p, nil
			}
			if found == given {
				if len(back) == q.Limit {
					p.Older = position{f.n, int64(end)}.String()
					p.Entries = reverse(back)
					return p, nil
				}
				back = append(back, e)
			}
			end = start
		}
		if i > 0 && time.Now().After(stop) {
			p.Older = position{f.n, 0}.String()
			break
		}
	}
	told()
	p.Entries = reverse(back)
	return p, nil
}

func reverse(in []Entry) []Entry {
	out := make([]Entry, len(in))
	for i, e := range in {
		out[len(in)-1-i] = e
	}
	return out
}

func (s *Store) readAfter(p *Page, path func(int64) string, files []file, q Query) error {
	at, err := parsePosition(q.After)
	if err != nil {
		return err
	}
	p.Newer = at.String()
	if at.file < files[0].n {
		p.Removed = true
		at = position{files[0].n, 0}
	}
	m, stop := newMatch(&q), time.Now().Add(searchTime)
	var hid run
	// told gives the entry for the hidden lines that came before, if there
	// is room, or else sets Newer to read them again and reports false.
	told := func() bool {
		if hid.n == 0 {
			return true
		}
		if len(p.Entries) == q.Limit {
			p.Newer, p.More = hid.from.String(), true
			return false
		}
		p.Entries = append(p.Entries, hid.entry(m))
		return true
	}
	for _, f := range files {
		if f.n < at.file {
			continue
		}
		if f.n > at.file {
			at = position{f.n, 0}
		}
		data, err := content(path(f.n), f.size)
		if err != nil {
			return err
		}
		for at.offset < int64(len(data)) {
			rest := data[at.offset:]
			n := bytes.IndexByte(rest, '\n') + 1
			e, found := m.entry(rest[:n])
			if found == hidden {
				hid.add(e, at, true)
			}
			if found == given && !told() {
				return nil
			}
			if found == given {
				if len(p.Entries) == q.Limit {
					p.Newer, p.More = at.String(), true
					return nil
				}
				p.Entries = append(p.Entries, e)
			}
			at.offset += int64(n)
		}
		p.Newer = at.String()
		if time.Now().After(stop) {
			p.More = f.n != files[len(files)-1].n
			break
		}
	}
	told()
	return nil
}

// Write writes the lines that a query chooses as text, oldest first. Limit,
// Before and After have no effect. next is called before each file.
func (s *Store) Write(w io.Writer, id string, q Query, next func() error) error {
	path, files := s.snapshot(id, q.Source)
	m := newMatch(&q)
	var hid run
	for i, f := range files {
		if err := next(); err != nil {
			return err
		}
		data, err := content(path(f.n), f.size)
		if err != nil {
			return err
		}
		var out []byte
		for line := range bytes.Lines(data) {
			e, found := m.entry(line)
			if found == hidden {
				hid.add(e, position{}, true)
			}
			if found != given {
				continue
			}
			if hid.n > 0 {
				out = appendText(out, hid.entry(m))
			}
			out = appendText(out, e)
		}
		if i == len(files)-1 && hid.n > 0 {
			out = appendText(out, hid.entry(m))
		}
		if _, err := w.Write(out); err != nil {
			return err
		}
	}
	return nil
}

// appendText appends an entry as a line of text.
func appendText(out []byte, e Entry) []byte {
	out = e.Time.UTC().AppendFormat(out, "2006-01-02T15:04:05.000Z ")
	switch {
	case e.Restarted:
		out = append(out, "--- the machine started anew; lines may be missing here ---"...)
	case e.Missing == 1:
		out = append(out, "--- 1 line is missing here ---"...)
	case e.Missing > 0:
		out = fmt.Appendf(out, "--- %d lines are missing here ---", e.Missing)
	default:
		out = append(out, e.Text...)
	}
	return append(out, '\n')
}
