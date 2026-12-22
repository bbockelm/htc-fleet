//go:build unix

// Package condorlog copies the lines of HTCondor's daemon logs to a writer,
// each named by its file. On a Mac the writer is the log of the launchd job
// that runs HTCondor, which htc-zygote sends to the fleet service, so that the
// daemons can be seen from there.
package condorlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	// MaxLine is the most of one line that is copied. The rest is left out.
	MaxLine = 2 << 10
	// Rate is how many bytes a second are copied: half of what htc-zygote
	// takes from one component, so that HTCondor's own output still fits.
	Rate = 8 << 10
	// Burst is how many bytes may be copied at once.
	Burst = 512 << 10
	// tailLimit is the most that is read back from the end of a file for its
	// last lines.
	tailLimit = 1 << 20
	cutMark   = " [cut]"
)

// Source is a log to follow.
type Source struct {
	Name string // put before each line
	Path string
	// Lines is how many of the file's last lines are copied when the
	// follower first looks. Lines written after that are always copied.
	Lines int
	// Default copies only what HTCondor writes at its default level, when
	// the lines say their level.
	Default bool
}

// Follower copies the lines of its sources. A file that is there at the
// first Poll is read from its end, less its last Lines; one that comes later,
// and the new file after HTCondor rotates one, from its start.
type Follower struct {
	Out     io.Writer
	Sources []Source
	// Find, if set, names more sources at each Poll: a starter's log
	// appears with the first job.
	Find func() []Source
	Now  func() time.Time
	// Rate and Burst are Rate and Burst unless set.
	Rate, Burst float64

	files  map[string]*file // by path
	order  []*file
	polled bool
	tokens float64
	last   time.Time
	shut   bool
	out    bytes.Buffer
	chunk  []byte
}

// file is a source as far as it has been read.
type file struct {
	Source
	f       *os.File
	info    os.FileInfo
	partial []byte
	cutting bool // what is left of a long line is being skipped
	keeping bool // the last line that said its level was kept
	dropped int64
	problem string // the last thing said about why the file cannot be read
}

// Poll reads what each source has gained since the last call, and writes
// its lines in one write.
func (fl *Follower) Poll() error {
	if fl.files == nil {
		fl.files = map[string]*file{}
		fl.chunk = make([]byte, 64<<10)
	}
	sources := fl.Sources
	if fl.Find != nil {
		sources = append(sources[:len(sources):len(sources)], fl.Find()...)
	}
	for _, s := range sources {
		if fl.files[s.Path] == nil {
			f := &file{Source: s, keeping: true}
			fl.files[s.Path] = f
			fl.order = append(fl.order, f)
		}
	}
	for _, f := range fl.order {
		fl.poll(f)
	}
	fl.polled = true
	fl.tellDropped()
	return fl.flush()
}

// Close writes what is left of each source's last line and closes them.
func (fl *Follower) Close() error {
	for _, f := range fl.order {
		fl.close(f)
	}
	fl.tellDropped()
	return fl.flush()
}

// Run polls every interval until ctx ends or alive says no, and then polls
// once more.
func (fl *Follower) Run(ctx context.Context, interval time.Duration, alive func() bool) error {
	t := time.NewTicker(interval)
	defer t.Stop()
	for alive() && ctx.Err() == nil {
		if err := fl.Poll(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
	return errors.Join(fl.Poll(), fl.Close())
}

func (fl *Follower) poll(f *file) {
	if f.f != nil {
		fl.drain(f)
		now, err := os.Lstat(f.Path)
		if err == nil && os.SameFile(now, f.info) {
			if info, err := f.f.Stat(); err == nil && info.Size() < fl.offset(f) {
				// Emptied: read it again from its start.
				f.partial, f.cutting = f.partial[:0], false
				if _, err := f.f.Seek(0, io.SeekStart); err == nil {
					fl.drain(f)
				}
			}
			return
		}
		// HTCondor renamed it and made a new one: the rest of the old one,
		// and then the new one.
		fl.drain(f)
		fl.close(f)
		fl.open(f, false)
		return
	}
	fl.open(f, !fl.polled)
}

// open opens the file at its path, from its end less the last Lines if
// fromEnd is set, and reads it.
func (fl *Follower) open(f *file, fromEnd bool) {
	// Non-blocking, so that a FIFO in its place cannot stop the follower.
	fd, err := os.OpenFile(f.Path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return // not yet written
	case errors.Is(err, syscall.ELOOP):
		fl.problem(f, "it is a symbolic link")
		return
	case err != nil:
		fl.problem(f, err.Error())
		return
	}
	info, err := fd.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("it is not a regular file")
	}
	var start int64
	if err == nil && fromEnd {
		start, err = lastLines(fd, info.Size(), f.Lines)
		f.cutting = start > 0 && f.Lines > 0 && start == info.Size()-tailLimit
	}
	if err == nil {
		_, err = fd.Seek(start, io.SeekStart)
	}
	if err != nil {
		_ = fd.Close()
		fl.problem(f, err.Error())
		return
	}
	f.f, f.info, f.problem = fd, info, ""
	fl.drain(f)
}

// problem says once why a file cannot be read.
func (fl *Follower) problem(f *file, why string) {
	if why != f.problem {
		f.problem = why
		fmt.Fprintf(&fl.out, "%s: [not read: %s]\n", f.Name, why)
	}
}

func (fl *Follower) close(f *file) {
	if f.f == nil {
		return
	}
	if len(f.partial) > 0 && !f.cutting {
		fl.line(f, f.partial, false)
	}
	f.partial, f.cutting = f.partial[:0], false
	_ = f.f.Close()
	f.f, f.info = nil, nil
}

func (fl *Follower) offset(f *file) int64 {
	off, err := f.f.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0
	}
	return off
}

// drain reads the file to its end.
func (fl *Follower) drain(f *file) {
	for {
		n, err := f.f.Read(fl.chunk)
		fl.split(f, fl.chunk[:n])
		if err != nil || n == 0 {
			if err != nil && !errors.Is(err, io.EOF) {
				fl.problem(f, err.Error())
			}
			return
		}
	}
}

// split takes data as the next bytes of the file. A line is copied once it
// ends, or once it is MaxLine long.
func (fl *Follower) split(f *file, data []byte) {
	for len(data) > 0 {
		end := bytes.IndexByte(data, '\n')
		part := data
		if end >= 0 {
			part = data[:end]
		}
		if !f.cutting {
			if room := MaxLine - len(f.partial); len(part) > room {
				f.partial = append(f.partial, part[:room]...)
				fl.line(f, f.partial, true)
				f.partial, f.cutting = f.partial[:0], true
			} else {
				f.partial = append(f.partial, part...)
			}
		}
		if end < 0 {
			return
		}
		if !f.cutting {
			fl.line(f, f.partial, false)
		}
		f.partial, f.cutting = f.partial[:0], false
		data = data[end+1:]
	}
}

// level finds the level in a line's header, which HTCondor writes when the
// debug options include D_CAT: "(D_ALWAYS)", "(D_ALWAYS:2)" for D_FULLDEBUG,
// "(D_COMMAND)", "(D_NETWORK|D_FAILURE)". It comes after the time and the
// optional "(pid:N)" and the like.
var level = regexp.MustCompile(`^[^()]{0,40}?(?:\([a-z]+:[^)]*\) )*\((D_[A-Z_]+)(:[0-9]+)?(\|D_FAILURE)?\) `)

// wanted reports whether a line is one that HTCondor writes at its default
// level: D_ALWAYS, D_ERROR and failures. A line without a level is the rest
// of the last one, or comes from a log whose lines do not say their level.
func (f *file) wanted(line []byte) bool {
	if !f.Default {
		return true
	}
	m := level.FindSubmatch(line)
	if m == nil {
		return f.keeping
	}
	f.keeping = len(m[3]) > 0 || len(m[2]) == 0 && (string(m[1]) == "D_ALWAYS" || string(m[1]) == "D_ERROR")
	return f.keeping
}

// line copies one line, if it is wanted and there is room.
func (fl *Follower) line(f *file, text []byte, cut bool) {
	text = bytes.TrimSuffix(text, []byte("\r"))
	if !f.wanted(text) {
		return
	}
	if cut {
		// Not in the middle of a character.
		j := len(text) - 1
		for j > 0 && j > len(text)-utf8.UTFMax && !utf8.RuneStart(text[j]) {
			j--
		}
		if j >= 0 && !utf8.FullRune(text[j:]) {
			text = text[:j]
		}
	}
	size := len(f.Name) + 2 + len(text) + 1
	if cut {
		size += len(cutMark)
	}
	if !fl.pass(size) {
		f.dropped++
		return
	}
	fl.tellDropped()
	fl.out.WriteString(f.Name)
	fl.out.WriteString(": ")
	fl.out.Write(text)
	if cut {
		fl.out.WriteString(cutMark)
	}
	fl.out.WriteByte('\n')
}

// tellDropped says how many lines were left out, once there is room again.
func (fl *Follower) tellDropped() {
	for _, f := range fl.order {
		if f.dropped == 0 {
			continue
		}
		note := fmt.Sprintf("%s: [%d lines left out: too many to send]\n", f.Name, f.dropped)
		if !fl.pass(len(note)) {
			return
		}
		fl.out.WriteString(note)
		f.dropped = 0
	}
}

// pass reports whether size bytes may be copied now. Once something has been
// left out, nothing is copied until a quarter of the burst is there again, so
// that what is copied comes in stretches.
func (fl *Follower) pass(size int) bool {
	rate, burst := fl.Rate, fl.Burst
	if rate == 0 {
		rate = Rate
	}
	if burst == 0 {
		burst = Burst
	}
	now := time.Now()
	if fl.Now != nil {
		now = fl.Now()
	}
	if fl.last.IsZero() {
		fl.tokens = burst
	} else if d := now.Sub(fl.last); d > 0 {
		fl.tokens = min(burst, fl.tokens+d.Seconds()*rate)
	}
	if now.After(fl.last) {
		fl.last = now
	}
	if fl.tokens < float64(size) {
		fl.shut = true
	} else if fl.tokens >= burst/4 {
		fl.shut = false
	}
	if fl.shut {
		return false
	}
	fl.tokens -= float64(size)
	return true
}

func (fl *Follower) flush() error {
	if fl.out.Len() == 0 {
		return nil
	}
	_, err := fl.Out.Write(fl.out.Bytes())
	fl.out.Reset()
	return err
}

// lastLines returns where the last n lines of a file of size bytes begin,
// looking back no more than tailLimit.
func lastLines(f *os.File, size int64, n int) (int64, error) {
	if n <= 0 {
		return size, nil
	}
	floor := max(0, size-tailLimit)
	buf := make([]byte, 64<<10)
	end := size
	for end > floor {
		start := max(floor, end-int64(len(buf)))
		b := buf[:end-start]
		if _, err := f.ReadAt(b, start); err != nil {
			return 0, err
		}
		for i := len(b) - 1; i >= 0; i-- {
			if b[i] != '\n' || start+int64(i) == size-1 {
				continue
			}
			if n--; n == 0 {
				return start + int64(i) + 1, nil
			}
		}
		end = start
	}
	return floor, nil
}
