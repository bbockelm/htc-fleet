// Package logstore keeps the logs that machines send, as files. Each machine
// has a directory, with one for each source in it, whose lines are in files of
// a limited size. The oldest files go when a machine or all machines have too
// much, and when they are too old.
package logstore

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Limits bound what is kept.
type Limits struct {
	PerHost int64 // bytes
	Total   int64
	Keep    time.Duration
}

// MaxSources is how many sources a machine may have. The one that has been
// silent for longest makes room for another.
const MaxSources = 40

// Store is the logs of all machines.
type Store struct {
	dir     string
	lim     Limits
	now     func() time.Time
	segment int64 // size at which a file is full
	total   atomic.Int64

	mu      sync.Mutex
	hosts   map[string]*host
	waiting map[string]chan struct{} // closed when a host's lines arrive
}

type host struct {
	dir string

	mu      sync.Mutex // guards the rest, and the host's files
	sources map[string]*source
	size    int64
	next    int64 // number of the next file
}

type source struct {
	dir    string
	files  []file // oldest first; lines go to the last
	stream string
	next   int64
	// asked is where the machine was told to go on, because it skipped lines.
	asked struct {
		stream string
		next   int64
	}
}

type file struct {
	n    int64
	size int64
	last time.Time // when it was written to
}

func (s *source) path(n int64) string { return filepath.Join(s.dir, fmt.Sprintf("%012d.log", n)) }

// The lines of a file. Each starts with its kind and a time in milliseconds.
//
//	L time number text     a line
//	G time first last      these are missing
//	S time next stream     the machine started counting anew
//	H time next stream     where the stream is, at the top of each file
const (
	kindLine, kindGap, kindStream, kindHeader = 'L', 'G', 'S', 'H'
)

var (
	// nameRE is what a source may be called. It is a directory's name.
	nameRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	streamRE = regexp.MustCompile(`^[\x21-\x7e]{1,128}$`)
	fileRE   = regexp.MustCompile(`^([0-9]{12})\.log$`)
)

// ValidSource reports whether a source may have a name.
func ValidSource(name string) bool { return nameRE.MatchString(name) }

// ErrBatch is for a batch that cannot be stored.
var ErrBatch = errors.New("stream_id, source or first is not usable")

// Open reads what is in a directory, which it makes if needed.
func Open(dir string, lim Limits, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	s := &Store{dir: dir, lim: lim, now: now, segment: min(1<<20, max(lim.PerHost/(MaxSources+10), 4<<10)),
		hosts: map[string]*host{}, waiting: map[string]chan struct{}{}}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	names, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, d := range names {
		if !d.IsDir() || !nameRE.MatchString(d.Name()) {
			continue
		}
		if err := s.load(d.Name()); err != nil {
			return nil, fmt.Errorf("reading the logs of %s: %w", d.Name(), err)
		}
	}
	return s, nil
}

func (s *Store) load(id string) error {
	h := &host{dir: filepath.Join(s.dir, id), sources: map[string]*source{}, next: 1}
	names, err := os.ReadDir(h.dir)
	if err != nil {
		return err
	}
	for _, d := range names {
		if !d.IsDir() || !nameRE.MatchString(d.Name()) {
			continue
		}
		src := &source{dir: filepath.Join(h.dir, d.Name())}
		files, err := os.ReadDir(src.dir)
		if err != nil {
			return err
		}
		for _, f := range files {
			m := fileRE.FindStringSubmatch(f.Name())
			if m == nil {
				continue
			}
			info, err := f.Info()
			if err != nil {
				return err
			}
			n, _ := strconv.ParseInt(m[1], 10, 64)
			src.files = append(src.files, file{n, info.Size(), info.ModTime()})
			s.count(h, info.Size())
			h.next = max(h.next, n+1)
		}
		if len(src.files) == 0 {
			continue
		}
		slices.SortFunc(src.files, func(a, b file) int { return int(a.n - b.n) })
		if err := s.recall(h, src); err != nil {
			return err
		}
		h.sources[d.Name()] = src
	}
	s.hosts[id] = h
	return nil
}

// recall finds where a source's stream is in its last file, and cuts off a
// line that was not finished.
func (s *Store) recall(h *host, src *source) error {
	last := &src.files[len(src.files)-1]
	data, err := os.ReadFile(src.path(last.n))
	if err != nil {
		return err
	}
	whole := bytes.LastIndexByte(data, '\n') + 1
	if whole < len(data) {
		if err := os.Truncate(src.path(last.n), int64(whole)); err != nil {
			return err
		}
		s.count(h, int64(whole)-last.size)
		last.size = int64(whole)
	}
	src.next = 1
	for line := range bytes.Lines(data[:whole]) {
		r, ok := parse(line)
		if !ok {
			continue
		}
		switch r.kind {
		case kindHeader, kindStream:
			src.stream, src.next = r.text, r.a
		case kindLine:
			src.next = r.a + 1
		case kindGap:
			src.next = r.b + 1
		}
	}
	return nil
}

// count notes that a host's files grew. h.mu is held.
func (s *Store) count(h *host, by int64) {
	h.size += by
	s.total.Add(by)
}

func (s *Store) host(id string, create bool) *host {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hosts[id]
	if h == nil && create {
		h = &host{dir: filepath.Join(s.dir, id), sources: map[string]*source{}, next: 1}
		s.hosts[id] = h
	}
	return h
}

// Line is one line from a machine.
type Line struct {
	Time time.Time
	Text string
}

// Append stores the lines that follow in a stream, of which the first has the
// number first, and returns the number to go on with. If lines are missing
// before them, it asks for those first; a machine that does not have them
// sends the same lines again, which are then stored.
func (s *Store) Append(id, name, stream string, first int64, lines []Line) (int64, error) {
	if !nameRE.MatchString(id) || !ValidSource(name) || !streamRE.MatchString(stream) || first < 1 || first > 1<<53 {
		return 0, ErrBatch
	}
	h := s.host(id, true)
	next, err := s.append(h, name, stream, first, lines)
	if err != nil || len(lines) == 0 {
		return next, err
	}
	s.mu.Lock()
	if ch := s.waiting[id]; ch != nil {
		close(ch)
		delete(s.waiting, id)
	}
	s.mu.Unlock()
	return next, s.limitTotal()
}

func (s *Store) append(h *host, name, stream string, first int64, lines []Line) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	src := h.sources[name]
	if src == nil {
		src = &source{dir: filepath.Join(h.dir, name), next: 1}
	}
	next, fresh := src.next, src.stream != stream
	if fresh {
		next = 1
	}
	if len(lines) == 0 {
		return next, nil
	}
	if first > next && (src.asked.stream != stream || src.asked.next != next) {
		if len(h.sources) >= 2*MaxSources {
			dropEmpty(h, name)
		}
		src.asked.stream, src.asked.next = stream, next
		h.sources[name] = src
		return next, nil
	}
	if skip := next - first; skip >= int64(len(lines)) {
		return next, nil
	} else if skip > 0 {
		lines, first = lines[skip:], next
	}
	if err := s.makeRoom(h, name); err != nil {
		return 0, err
	}
	h.sources[name] = src

	now := s.now()
	ms := func(t time.Time) int64 {
		if t.IsZero() || t.After(now) || t.UnixMilli() < 0 {
			t = now
		}
		return t.UnixMilli()
	}
	var buf []byte
	if fresh {
		if src.stream != "" {
			buf = fmt.Appendf(buf, "%c %d %d %s\n", kindStream, ms(lines[0].Time), first, stream)
		}
		src.stream, src.next = stream, 1
	}
	if first > next {
		buf = fmt.Appendf(buf, "%c %d %d %d\n", kindGap, ms(lines[0].Time), next, first-1)
	}
	if err := s.write(h, src, buf, first); err != nil {
		return 0, err
	}
	for len(lines) > 0 {
		buf = buf[:0]
		n := 0
		for ; n < len(lines) && int64(len(buf)) < s.segment/4; n++ {
			buf = fmt.Appendf(buf, "%c %d %d %s\n", kindLine, ms(lines[n].Time), first+int64(n), Clean(lines[n].Text))
		}
		if err := s.write(h, src, buf, first+int64(n)); err != nil {
			return 0, err
		}
		lines, first = lines[n:], first+int64(n)
	}
	for h.size > s.lim.PerHost {
		if ok, err := s.removeOldest(h); err != nil || !ok {
			return src.next, err
		}
	}
	return src.next, nil
}

// write adds whole lines to a source's last file, or to a new one if that is
// full. The stream goes on at next afterwards.
func (s *Store) write(h *host, src *source, data []byte, next int64) error {
	if len(src.files) == 0 || src.files[len(src.files)-1].size >= s.segment {
		if err := s.newFile(h, src); err != nil {
			return err
		}
	}
	last := &src.files[len(src.files)-1]
	f, err := os.OpenFile(src.path(last.n), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	n, err := f.Write(data)
	if err != nil && n > 0 {
		err = errors.Join(err, f.Truncate(last.size))
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	last.size += int64(len(data))
	last.last = s.now()
	s.count(h, int64(len(data)))
	src.next, src.asked.stream = next, ""
	return nil
}

func (s *Store) newFile(h *host, src *source) error {
	if err := os.MkdirAll(src.dir, 0o700); err != nil {
		return err
	}
	n := h.next
	stream := src.stream
	if stream == "" {
		stream = "-"
	}
	head := fmt.Appendf(nil, "%c %d %d %s\n", kindHeader, s.now().UnixMilli(), src.next, stream)
	if err := os.WriteFile(src.path(n), head, 0o600); err != nil {
		return err
	}
	h.next++
	s.count(h, int64(len(head)))
	src.files = append(src.files, file{n, int64(len(head)), s.now()})
	return nil
}

// remove deletes one file. If it was the last of its source, a new one takes
// its place, so that it stays known where the stream is.
func (s *Store) remove(h *host, src *source, i int) error {
	f := src.files[i]
	if i == len(src.files)-1 {
		if err := s.newFile(h, src); err != nil {
			return err
		}
		src.files[i+1].last = f.last
		if err := os.Chtimes(src.path(src.files[i+1].n), f.last, f.last); err != nil {
			return err
		}
	}
	if err := os.Remove(src.path(f.n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	s.count(h, -f.size)
	src.files = slices.Delete(src.files, i, i+1)
	return nil
}

// removeOldest removes the file of a host that was written to longest ago,
// and one that a source still writes to only if there is no other.
func (s *Store) removeOldest(h *host) (bool, error) {
	for _, full := range []bool{true, false} {
		var from *source
		at := 0
		for _, src := range h.sources {
			for i, f := range src.files {
				if (i < len(src.files)-1) != full || (!full && f.size < 1<<10) {
					continue
				}
				if from == nil || f.last.Before(from.files[at].last) || (f.last.Equal(from.files[at].last) && f.n < from.files[at].n) {
					from, at = src, i
				}
			}
		}
		if from != nil {
			return true, s.remove(h, from, at)
		}
	}
	return false, nil
}

// makeRoom forgets the source that has been silent for longest if a new one
// would be too many.
func (s *Store) makeRoom(h *host, name string) error {
	if h.sources[name] != nil && len(h.sources[name].files) > 0 {
		return nil
	}
	for {
		dropEmpty(h, name)
		var oldest string
		var at time.Time
		n := 0
		for k, src := range h.sources {
			if len(src.files) == 0 {
				continue
			}
			n++
			if t := src.files[len(src.files)-1].last; oldest == "" || t.Before(at) {
				oldest, at = k, t
			}
		}
		if n < MaxSources {
			return nil
		}
		src := h.sources[oldest]
		if err := os.RemoveAll(src.dir); err != nil {
			return err
		}
		for _, f := range src.files {
			s.count(h, -f.size)
		}
		delete(h.sources, oldest)
	}
}

// dropEmpty forgets the sources that were asked for lines and sent none.
func dropEmpty(h *host, but string) {
	for k, src := range h.sources {
		if len(src.files) == 0 && k != but {
			delete(h.sources, k)
		}
	}
}

// limitTotal removes the oldest files of whichever machine has most, until
// there is room for all.
func (s *Store) limitTotal() error {
	for s.total.Load() > s.lim.Total {
		var most int64
		var of *host
		for _, h := range s.all() {
			h.mu.Lock()
			if h.size > most {
				of, most = h, h.size
			}
			h.mu.Unlock()
		}
		if of == nil {
			return nil
		}
		of.mu.Lock()
		ok, err := s.removeOldest(of)
		of.mu.Unlock()
		if err != nil || !ok {
			return err
		}
	}
	return nil
}

func (s *Store) all() []*host {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*host, 0, len(s.hosts))
	for _, h := range s.hosts {
		out = append(out, h)
	}
	return out
}

// Prune removes what is too old.
func (s *Store) Prune() error {
	before := s.now().Add(-s.lim.Keep)
	var errs []error
	for _, h := range s.all() {
		h.mu.Lock()
		for _, src := range h.sources {
			for i := len(src.files) - 1; i >= 0; i-- {
				f := src.files[i]
				// What is left of a source without lines stays.
				if f.last.Before(before) && (i < len(src.files)-1 || f.size > 256) {
					errs = append(errs, s.remove(h, src, i))
				}
			}
		}
		h.mu.Unlock()
	}
	return errors.Join(errs...)
}

// Source is a source that a machine has sent lines from.
type Source struct {
	Name  string
	Bytes int64
	Last  time.Time // when the last line arrived
}

// Sources lists a machine's sources by name.
func (s *Store) Sources(id string) []Source {
	h := s.host(id, false)
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Source
	for name, src := range h.sources {
		if len(src.files) == 0 {
			continue
		}
		v := Source{Name: name, Last: src.files[len(src.files)-1].last}
		for _, f := range src.files {
			v.Bytes += f.size
		}
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b Source) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Arrived returns a channel that is closed when more lines of a machine
// arrive. Ask for it before reading what there is.
func (s *Store) Arrived(id string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := s.waiting[id]
	if ch == nil {
		ch = make(chan struct{})
		s.waiting[id] = ch
	}
	return ch
}
