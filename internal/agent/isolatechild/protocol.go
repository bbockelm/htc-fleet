// Package isolatechild is how htc-zygote talks to the process that keeps the
// isolation of its releases, htc-zygote isolate, and how it supervises it.
//
// The two exchange JSON objects, one to a line. Each carries the protocol's
// version, "v". The agent sends a Want each time what is to be isolated
// changes, and once to each new process. The process begins with a Hello,
// sends a Status after each pass and each change, Alive every HeartbeatEvery,
// and its log records as Log.
package isolatechild

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"
	"sync"

	"github.com/bbockelm/htc-fleet/release"
)

// Version is the protocol's.
const Version = 1

// The longest line of each side, newline included.
const (
	MaxWant    = 1 << 20   // agent to process
	MaxMessage = 128 << 10 // process to agent: room for a Status that Cut has cut
)

// Lengths beyond which the strings of a Status or Log are cut.
const (
	maxKey    = 256
	maxText   = 4 << 10
	maxReport = 16 << 10
	maxMsg    = 1 << 10
	maxAttrs  = 32
	maxValue  = 8 << 10
)

// ErrTooLong is a line longer than the reader's limit.
var ErrTooLong = errors.New("the line is too long")

// ErrGarbage is a line that is not a message of this protocol.
var ErrGarbage = errors.New("not a message")

// Want is what the process is to isolate.
type Want struct {
	V int `json:"v"`
	// Gen counts the agent's changes of what it wants.
	Gen uint64 `json:"gen"`
	// Isolated is nil when nothing is: the table is then deleted, if Table.
	Isolated *Isolated `json:"isolated,omitempty"`
	// Table says that the table may be in the kernel.
	Table bool `json:"table,omitempty"`
}

// Isolated is the isolation of the goal, if it has one, and of every other
// release whose containers still run.
type Isolated struct {
	Key       string         `json:"key,omitempty"` // of the goal's plan; "" if the goal is not isolated
	Supersede bool           `json:"supersede,omitempty"`
	OpenNets  []netip.Prefix `json:"open_nets,omitempty"`
	Releases  []Release      `json:"releases"` // the goal's first
}

// Release is the isolation of one release, with the bridges of its zones.
type Release struct {
	Key       string             `json:"key"`
	Isolation *release.Isolation `json:"isolation"`
	// Bridges are the names of the bridges of the zones' networks, by
	// network. A zone whose network is missing has none.
	Bridges map[string]string `json:"bridges,omitempty"`
}

// Message is a line from the process. Exactly one of its other fields is set.
type Message struct {
	V      int     `json:"v"`
	Hello  *Hello  `json:"hello,omitempty"`
	Alive  bool    `json:"alive,omitempty"`
	Status *Status `json:"status,omitempty"`
	Log    *Log    `json:"log,omitempty"`
}

// Hello is the first message of a process.
type Hello struct {
	Program string `json:"program"` // its version
}

// Status is what the process has done.
type Status struct {
	// Gen is that of the last Want the process took.
	Gen uint64 `json:"gen"`
	// Passes counts the passes of this process: loads, checks and deletions
	// of the table, whether they succeeded or not.
	Passes uint64 `json:"passes"`
	// Lookups counts the lookups of the zones' hosts that have finished.
	Lookups uint64 `json:"lookups,omitempty"`
	// Ready is the key of the goal's plan whose zones the kernel has.
	Ready string `json:"ready,omitempty"`
	// Problem is why the rules wanted are not in the kernel, or the table
	// that is not wanted is.
	Problem string `json:"problem,omitempty"`
	// Impossible: this host cannot have the rules at all.
	Impossible bool `json:"impossible,omitempty"`
	// Table says that the table may be in the kernel.
	Table bool `json:"table,omitempty"`
	// Report is the last pass's, when it left the kernel with the rules;
	// Withdrawn says that a later pass did not. Neither: no pass yet.
	Report    *Report `json:"report,omitempty"`
	Withdrawn bool    `json:"withdrawn,omitempty"`
}

// Report is what run/host/isolation says, apart from its time.
type Report struct {
	BlockedNets  string `json:"blocked_nets"`
	Gateways     string `json:"gateways"`
	BlockedNets6 string `json:"blocked_nets6"`
	Gateways6    string `json:"gateways6"`
}

// Log is a log record of the process.
type Log struct {
	Level int    `json:"level"` // as slog.Level
	Msg   string `json:"msg"`
	// Attrs are keys and values, in turn.
	Attrs []string `json:"attrs,omitempty"`
}

// Cut cuts the strings of a Status to what a Reader keeps. A report that a
// Reader would cut, or that would not fit a line, is left out instead, and
// withdrawn, and the rules are not ready: the problem says why.
func (s *Status) Cut() {
	s.Ready, s.Problem = clip(s.Ready, maxKey), clip(s.Problem, maxText)
	r := s.Report
	if r == nil || max(len(r.BlockedNets), len(r.Gateways), len(r.BlockedNets6), len(r.Gateways6)) <= maxReport && fits(s) {
		return
	}
	s.Report, s.Withdrawn, s.Ready = nil, true, ""
	s.Problem = fmt.Sprintf("there are too many networks to report: %d blocked, %d gateways",
		items(r.BlockedNets)+items(r.BlockedNets6), items(r.Gateways)+items(r.Gateways6))
}

// fits says whether a Status fits a line, as JSON escapes its strings.
func fits(s *Status) bool {
	line, err := json.Marshal(Message{V: Version, Status: s})
	return err == nil && len(line)+1 <= MaxMessage
}

// items counts the items of a list with commas.
func items(list string) int {
	if list == "" {
		return 0
	}
	return strings.Count(list, ",") + 1
}

// WantFits says why a Want cannot be sent, if it cannot.
func WantFits(w Want) error {
	w.V = Version
	line, err := json.Marshal(w)
	if err != nil {
		return err
	}
	if n := len(line) + 1; n > MaxWant {
		return fmt.Errorf("it would take %d bytes to send, and the most is %d", n, MaxWant)
	}
	return nil
}

// Writer sends one message to a line. It is safe for concurrent use; once a
// write fails, every later one fails too.
type Writer struct {
	mu  sync.Mutex
	w   io.Writer
	max int
	err error
}

// NewWriter writes lines of at most limit bytes to w.
func NewWriter(w io.Writer, limit int) *Writer { return &Writer{w: w, max: limit} }

// Send writes v, as a Want or a Message, with the protocol's version set.
func (w *Writer) Send(v any) error {
	switch m := v.(type) {
	case Want:
		m.V = Version
		v = m
	case Message:
		m.V = Version
		v = m
	default:
		return fmt.Errorf("isolatechild: cannot send a %T", v)
	}
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if len(line) > w.max {
		return ErrTooLong
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	if _, err := w.w.Write(line); err != nil {
		w.err = err
	}
	return w.err
}

// Reader reads one message from each line.
type Reader struct {
	r   *bufio.Reader
	max int
}

// NewReader reads lines of at most limit bytes from r.
func NewReader(r io.Reader, limit int) *Reader {
	return &Reader{r: bufio.NewReaderSize(r, min(limit, 64<<10)), max: limit}
}

// line reads the next line, without keeping more than max bytes of it.
func (r *Reader) line() ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.r.ReadSlice('\n')
		if len(line)+len(chunk) > r.max {
			return nil, ErrTooLong
		}
		line = append(line, chunk...)
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(line) > 0:
			return nil, io.ErrUnexpectedEOF
		case err != nil:
			return nil, err
		}
		return line, nil
	}
}

// Want reads the next Want.
func (r *Reader) Want() (*Want, error) {
	line, err := r.line()
	if err != nil {
		return nil, err
	}
	var w Want
	if err := json.Unmarshal(line, &w); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrGarbage, err)
	}
	if w.V != Version {
		return nil, fmt.Errorf("%w: version %d, not %d", ErrGarbage, w.V, Version)
	}
	if w.Isolated != nil {
		for _, rel := range w.Isolated.Releases {
			if rel.Isolation == nil {
				return nil, fmt.Errorf("%w: release %q has no isolation", ErrGarbage, rel.Key)
			}
		}
	}
	return &w, nil
}

// Message reads the next Message. Its strings are cut to their limits.
func (r *Reader) Message() (*Message, error) {
	line, err := r.line()
	if err != nil {
		return nil, err
	}
	var m Message
	if err := json.Unmarshal(line, &m); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrGarbage, err)
	}
	if m.V != Version {
		return nil, fmt.Errorf("%w: version %d, not %d", ErrGarbage, m.V, Version)
	}
	set := 0
	for _, has := range []bool{m.Hello != nil, m.Alive, m.Status != nil, m.Log != nil} {
		if has {
			set++
		}
	}
	if set != 1 {
		return nil, fmt.Errorf("%w: %d kinds in one message", ErrGarbage, set)
	}
	if h := m.Hello; h != nil {
		h.Program = clip(h.Program, maxKey)
	}
	if s := m.Status; s != nil {
		s.Ready, s.Problem = clip(s.Ready, maxKey), clip(s.Problem, maxText)
		if rep := s.Report; rep != nil {
			rep.BlockedNets, rep.Gateways = clip(rep.BlockedNets, maxReport), clip(rep.Gateways, maxReport)
			rep.BlockedNets6, rep.Gateways6 = clip(rep.BlockedNets6, maxReport), clip(rep.Gateways6, maxReport)
		}
	}
	if l := m.Log; l != nil {
		l.Msg = clip(l.Msg, maxMsg)
		if len(l.Attrs) > 2*maxAttrs {
			l.Attrs = l.Attrs[:2*maxAttrs]
		}
		if len(l.Attrs)%2 != 0 {
			l.Attrs = l.Attrs[:len(l.Attrs)-1]
		}
		for n := range l.Attrs {
			l.Attrs[n] = clip(l.Attrs[n], maxValue)
		}
	}
	return &m, nil
}

// clip cuts s to at most n bytes, and marks the cut.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}
