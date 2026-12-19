package wsl

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// A Report is one message between htc-wsl and the link: lines of
// NAME = value, in order, ended by a line "-". Its Kind is the value of
// "Kind", the first line.
type Report struct {
	Kind  string
	pairs [][2]string
}

// The kinds of reports.
const (
	KindOwner   = "owner"   // to the link: who uses the PC
	KindHost    = "host"    // to the link: Windows' networks
	KindMachine = "machine" // to the link: Windows' serial number, model and name
	KindFiles   = "files"   // to the link: wsl.conf and htc-zygote's files from Windows
	KindCommand = "command" // to the link: pause, resume, enroll, key, status; or Cancel = true for one that runs
	KindLog     = "log"     // to the link: a line of htc-wsl's log
	KindState   = "state"   // from the link: what runs in the distribution
	KindResult  = "result"  // from the link: what a command printed
)

// MaxReport is the most a report may hold, in bytes.
const MaxReport = 256 << 10

var nameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

// NewReport starts a report of a kind.
func NewReport(kind string) *Report { return &Report{Kind: kind} }

// Set adds a value. A value may not hold a line break or another control
// character but a tab; Set replaces them with spaces.
func (r *Report) Set(name, value string) *Report {
	r.pairs = append(r.pairs, [2]string{name, clean(value)})
	return r
}

// Get returns a value, and whether the report has it.
func (r *Report) Get(name string) (string, bool) {
	for _, p := range r.pairs {
		if strings.EqualFold(p[0], name) {
			return p[1], true
		}
	}
	return "", false
}

// All returns every value of a name, in order.
func (r *Report) All(name string) []string {
	var out []string
	for _, p := range r.pairs {
		if strings.EqualFold(p[0], name) {
			out = append(out, p[1])
		}
	}
	return out
}

// Names lists the names in the report, in order.
func (r *Report) Names() []string {
	out := make([]string, 0, len(r.pairs))
	for _, p := range r.pairs {
		out = append(out, p[0])
	}
	return out
}

// Text is the report as the file that the link writes for it: its lines
// without Kind and without the closing "-".
func (r *Report) Text() string {
	var b strings.Builder
	for _, p := range r.pairs {
		fmt.Fprintf(&b, "%s = %s\n", p[0], p[1])
	}
	return b.String()
}

// Encode writes the report.
func (r *Report) Encode(w io.Writer) error {
	if !nameRE.MatchString(r.Kind) {
		return fmt.Errorf("a report of kind %q", r.Kind)
	}
	text := "Kind = " + r.Kind + "\n" + r.Text() + "-\n"
	if len(text) > MaxReport {
		return fmt.Errorf("a %s report of %d bytes is too large", r.Kind, len(text))
	}
	for _, p := range r.pairs {
		if !nameRE.MatchString(p[0]) {
			return fmt.Errorf("%q is not a name", p[0])
		}
	}
	_, err := io.WriteString(w, text)
	return err
}

func clean(v string) string {
	return strings.Map(func(c rune) rune {
		if c == '\t' || c >= ' ' && c != 0x7f {
			return c
		}
		return ' '
	}, strings.TrimSpace(v))
}

// A Decoder reads reports.
type Decoder struct {
	s *bufio.Scanner
}

// NewDecoder reads reports from r.
func NewDecoder(r io.Reader) *Decoder {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 0, 64<<10), MaxReport)
	return &Decoder{s: s}
}

// ErrMalformed is a report that does not follow the format. The decoder
// cannot go on after one.
var ErrMalformed = errors.New("malformed report")

// Decode reads the next report. It returns io.EOF at the end.
func (d *Decoder) Decode() (*Report, error) {
	var r *Report
	size := 0
	for d.s.Scan() {
		line := strings.TrimSuffix(d.s.Text(), "\r")
		size += len(line) + 1
		if size > MaxReport {
			return nil, fmt.Errorf("%w: longer than %d bytes", ErrMalformed, MaxReport)
		}
		if line == "-" {
			if r == nil {
				return nil, fmt.Errorf("%w: a report without Kind", ErrMalformed)
			}
			return r, nil
		}
		name, value, ok := strings.Cut(line, " = ")
		if !ok || !nameRE.MatchString(name) {
			return nil, fmt.Errorf("%w: %.80q", ErrMalformed, line)
		}
		if value != clean(value) {
			return nil, fmt.Errorf("%w: a control character in %s", ErrMalformed, name)
		}
		if r == nil {
			if name != "Kind" || !nameRE.MatchString(value) {
				return nil, fmt.Errorf("%w: a report that does not start with Kind", ErrMalformed)
			}
			r = NewReport(value)
			continue
		}
		r.pairs = append(r.pairs, [2]string{name, value})
	}
	if err := d.s.Err(); err != nil {
		return nil, err
	}
	if r != nil || size > 0 {
		return nil, fmt.Errorf("%w: cut short", ErrMalformed)
	}
	return nil, io.EOF
}
