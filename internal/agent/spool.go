package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/bbockelm/htc-fleet/api"
)

// spool keeps the lines of all logs on disk until the service has them:
//
//	STATE/logs/since             when this began; nothing older is sent
//	STATE/logs/SOURCE/position   the stream's name, and what the service has
//	STATE/logs/SOURCE/N          lines from number N on, one in each line
//
// Another, in STATE/activity, keeps the records of what the machine did.
//
// When there is no room left, the oldest lines go first. The last file of a
// source always stays, because it also says up to where its container's log has
// been read.
type spool struct {
	dir     string
	limit   int64 // bytes in all
	segment int64 // bytes in one file
	since   time.Time
	dropped func(source string, lines int64)

	mu      sync.Mutex
	sources map[string]*source
}

type source struct {
	name     string
	position position
	asked    int64      // the line that the service went back to, if it did
	segments []*segment // oldest first
	file     *os.File   // the last segment, if it is open
	dirty    bool       // since it was last written to disk for sure

	container string    // whose line was last
	at        time.Time // of that line
}

// position says how much of a stream the service has.
type position struct {
	Stream string `json:"stream"`
	Base   int64  `json:"base,omitempty"` // lines here before the first of the stream
	Next   int64  `json:"next"`           // the first line here that the service lacks
}

type segment struct {
	path  string
	first int64
	count int64
	size  int64
	at    time.Time // of its first line
}

func (s *segment) end() int64 { return s.first + s.count }

// storedLine is a line on disk.
type storedLine struct {
	Container string    `json:"c,omitempty"`
	Time      time.Time `json:"t"`
	Text      string    `json:"x"`
}

func logsDir(cfg *Config) string { return filepath.Join(cfg.stateDir, "logs") }

func openSpool(cfg *Config, dropped func(string, int64)) (*spool, error) {
	return openSpoolIn(logsDir(cfg), int64(cfg.LogBufferMB)<<20, dropped)
}

func openSpoolIn(dir string, limit int64, dropped func(string, int64)) (*spool, error) {
	s := &spool{dir: dir, limit: limit, dropped: dropped, sources: map[string]*source{}}
	s.segment = min(1<<20, s.limit/32)
	if err := makeDir(s.dir, 0o700); err != nil {
		return nil, err
	}
	since := filepath.Join(s.dir, "since")
	if err := readJSON(since, &s.since); err != nil || s.since.IsZero() || s.since.After(time.Now()) {
		s.since = time.Now()
		if err := writeJSON(since, s.since); err != nil {
			return nil, err
		}
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		src, err := s.open(entry.Name())
		if err != nil {
			return nil, err
		}
		s.sources[entry.Name()] = src
	}
	return s, nil
}

func (s *spool) open(name string) (*source, error) {
	src := &source{name: name}
	dir := filepath.Join(s.dir, name)
	if err := readJSON(filepath.Join(dir, "position"), &src.position); err != nil || src.position.Stream == "" {
		src.position = position{Stream: randomID(), Next: 1}
		if err := s.savePosition(src); err != nil {
			return nil, err
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		first, err := strconv.ParseInt(entry.Name(), 10, 64)
		if err != nil {
			continue
		}
		seg := &segment{path: filepath.Join(dir, entry.Name()), first: first}
		if err := src.scan(seg); err != nil {
			return nil, err
		}
		if seg.count == 0 {
			if err := os.Remove(seg.path); err != nil {
				return nil, err
			}
			continue
		}
		src.segments = append(src.segments, seg) // the names are sorted
	}
	// After a crash of the machine the service may have more than is here.
	if last := src.last(); last < src.position.Next-1 {
		if err := s.restream(src); err != nil {
			return nil, err
		}
	}
	return src, nil
}

// restream gives a stream another name, because its numbers cannot be trusted.
func (s *spool) restream(src *source) error {
	next := min(src.position.Next, src.last()+1)
	src.position = position{Stream: randomID(), Base: next - 1, Next: next}
	return s.savePosition(src)
}

// scan counts the lines of a segment and cuts off one that is not whole.
func (src *source) scan(seg *segment) error {
	f, err := os.OpenFile(seg.path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	in := bufio.NewReader(f)
	for {
		raw, err := in.ReadBytes('\n')
		var line storedLine
		if err == nil {
			err = json.Unmarshal(raw, &line)
		}
		if errors.Is(err, io.EOF) && len(raw) == 0 {
			return nil
		}
		if err != nil {
			return f.Truncate(seg.size)
		}
		if seg.count == 0 {
			seg.at = line.Time
		}
		seg.count++
		seg.size += int64(len(raw))
		if line.Container != "" {
			src.container, src.at = line.Container, line.Time
		}
	}
}

// last returns the number of the last line.
func (src *source) last() int64 {
	if len(src.segments) == 0 {
		return src.position.Next - 1
	}
	return src.segments[len(src.segments)-1].end() - 1
}

func (s *spool) savePosition(src *source) error {
	dir := filepath.Join(s.dir, src.name)
	if err := makeDir(dir, 0o700); err != nil {
		return err
	}
	return writeJSON(filepath.Join(dir, "position"), src.position)
}

// resume returns from when on to read the log of a source's container.
func (s *spool) resume(name, container string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if src := s.sources[name]; src != nil && src.container == container {
		return src.at.Add(1)
	}
	return s.since
}

// add appends a line. The text must be free of secrets.
func (s *spool) add(name string, line storedLine) error {
	raw, err := json.Marshal(line)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.sources[name]
	if src == nil {
		src = &source{name: name, position: position{Stream: randomID(), Next: 1}}
		if err := s.savePosition(src); err != nil {
			return err
		}
		s.sources[name] = src
	}
	if err := src.roll(s.segment, filepath.Join(s.dir, name), line.Time); err != nil {
		return err
	}
	seg := src.segments[len(src.segments)-1]
	if _, err := src.file.Write(raw); err != nil {
		// Part of it may be there, and what follows would be lost with it.
		return errors.Join(err, src.file.Truncate(seg.size))
	}
	src.dirty = true
	seg.count++
	seg.size += int64(len(raw))
	if line.Container != "" {
		src.container, src.at = line.Container, line.Time
	}
	s.makeRoom()
	return nil
}

// roll sees to it that the last segment is open and has room.
func (src *source) roll(limit int64, dir string, at time.Time) error {
	if n := len(src.segments); n > 0 && src.segments[n-1].size < limit {
		if src.file != nil {
			return nil
		}
		var err error
		src.file, err = os.OpenFile(src.segments[n-1].path, os.O_WRONLY|os.O_APPEND, 0)
		return err
	}
	if src.file != nil {
		err := errors.Join(syncFile(src.file), src.file.Close())
		src.file, src.dirty = nil, false
		if err != nil {
			return err
		}
	}
	first := src.last() + 1
	path := filepath.Join(dir, fmt.Sprintf("%016d", first))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // our own directory
	if err != nil {
		return err
	}
	src.file = f
	src.segments = append(src.segments, &segment{path: path, first: first, at: at})
	return nil
}

// makeRoom deletes the oldest segments until the rest fits.
func (s *spool) makeRoom() {
	for {
		var total int64
		var oldest *source
		for _, src := range s.sources {
			for _, seg := range src.segments {
				total += seg.size
			}
			if len(src.segments) > 1 && (oldest == nil || src.segments[0].at.Before(oldest.segments[0].at)) {
				oldest = src
			}
		}
		if total <= s.limit || oldest == nil {
			return
		}
		seg := oldest.segments[0]
		if err := os.Remove(seg.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return
		}
		oldest.segments = oldest.segments[1:]
		if lost := seg.end() - max(seg.first, oldest.position.Next); lost > 0 {
			s.dropped(oldest.name, lost)
		}
	}
}

// waiting returns the names of the sources that have lines for the service,
// and how many lines that is in all.
func (s *spool) waiting() (names []string, lines int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, src := range s.sources {
		for _, seg := range src.segments {
			if n := seg.end() - max(seg.first, src.position.Next); n > 0 {
				lines += n
				names = addOnce(names, name)
			}
		}
	}
	slices.Sort(names)
	return names, lines
}

// batch returns the next lines of a source for the service, as many as fit
// into limit bytes, or nil if there are none, and whether there are more. What
// it returns is on disk for sure, so that no number is ever used again for
// another line.
func (s *spool) batch(name string, limit int, hidden *secrets) (b *api.LogBatch, more bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.sources[name]
	if src == nil {
		return nil, false, nil
	}
	i := slices.IndexFunc(src.segments, func(seg *segment) bool { return seg.end() > src.position.Next })
	if i < 0 {
		return nil, false, nil
	}
	if err := src.flush(); err != nil {
		return nil, false, err
	}
	seg := src.segments[i]
	data, err := os.ReadFile(seg.path)
	if err != nil {
		return nil, false, err
	}
	first := max(seg.first, src.position.Next)
	b = &api.LogBatch{StreamID: src.position.Stream, Source: name, First: first - src.position.Base}
	number, size := seg.first, 0
	for raw := range bytes.Lines(data) {
		if number++; number <= first {
			continue
		}
		var line storedLine
		if err := json.Unmarshal(raw, &line); err != nil {
			return nil, false, fmt.Errorf("%s: %w", seg.path, err)
		}
		out := api.LogLine{Time: line.Time, Text: cut(hidden.hide(line.Text), maxLogText)}
		encoded, err := json.Marshal(out)
		if err != nil {
			return nil, false, err
		}
		if size += len(encoded) + 1; size > limit && len(b.Lines) > 0 {
			break
		}
		b.Lines = append(b.Lines, out)
	}
	return b, first+int64(len(b.Lines)) <= src.last(), nil
}

// acknowledge notes what the service has of a stream, and deletes it. The
// service may go back to a line that it has lost. It reports whether there is
// anything else to send now than before.
func (s *spool) acknowledge(b *api.LogBatch, next int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.sources[b.Source]
	if src == nil || src.position.Stream != b.StreamID {
		return false, nil
	}
	progress := next > b.First
	next += src.position.Base
	if next > src.last()+1 || next <= src.position.Base {
		return false, s.restream(src)
	}
	if progress {
		src.asked = 0
	} else if next < b.First+src.position.Base {
		progress, src.asked = next != src.asked, next
	}
	if next == src.position.Next {
		return progress, nil
	}
	src.position.Next = next
	for len(src.segments) > 1 && src.segments[0].end() <= next {
		if err := os.Remove(src.segments[0].path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return progress, err
		}
		src.segments = src.segments[1:]
	}
	return progress, s.savePosition(src)
}

// forget deletes the sources that have been silent for a day, have nothing left
// to send, and are not to be kept.
func (s *spool) forget(keep func(string) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for name, src := range s.sources {
		if keep(name) || src.last() >= src.position.Next || time.Since(src.at) < 24*time.Hour {
			continue
		}
		errs = append(errs, src.close(), os.RemoveAll(filepath.Join(s.dir, name)))
		delete(s.sources, name)
	}
	return errors.Join(errs...)
}

// flush puts the lines of a source on disk for sure.
func (s *spool) flush(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if src := s.sources[name]; src != nil {
		return src.flush()
	}
	return nil
}

func (src *source) flush() error {
	if !src.dirty {
		return nil
	}
	if err := syncFile(src.file); err != nil {
		return err
	}
	src.dirty = false
	return nil
}

func (src *source) close() error {
	if src.file == nil {
		return nil
	}
	err := errors.Join(syncFile(src.file), src.file.Close())
	src.file, src.dirty = nil, false
	return err
}

func (s *spool) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, src := range s.sources {
		errs = append(errs, src.close())
	}
	return errors.Join(errs...)
}
