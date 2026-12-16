// Package trail reads the audit journals that machines send. Their format is
// that of github.com/htcondor/golang-htcondor/audit: each line is a ClassAd
// with a number and the hash of the line before it.
//
// The content is a machine's word. Nothing in it is evaluated, only literal
// values are read, and a line that is wrong is kept and reported, not refused.
package trail

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/parser"
	"github.com/htcondor/golang-htcondor/audit"
)

// Line is what one line of a journal says.
type Line struct {
	OK       bool // it is a record
	Stream   string
	Seq      int64
	PrevHash string
	Time     time.Time // zero if it gives none
	Event    string
	Actor    string
	Target   string
	Outcome  string
	Peer     string
	Detail   string // everything else worth reading
}

// maxDetail is about where Parse stops adding to a Detail.
const maxDetail = 4000

// Parse reads a line without its newline.
func Parse(raw string) Line {
	ad, err := parser.ParseClassAd(raw)
	if err != nil || ad == nil {
		return Line{}
	}
	var l Line
	var detail []string
	size := 0
	note := func(text string) {
		if text != "" && size < maxDetail {
			detail, size = append(detail, text), size+len(text)
		}
	}
	seen := map[string]bool{}
	for _, a := range ad.Attributes {
		name := strings.ToLower(a.Name)
		if seen[name] {
			return Line{} // it can be read in two ways
		}
		seen[name] = true
		text, number := literal(a.Value)
		switch a.Name {
		case audit.AttrStreamID:
			l.Stream = text
		case audit.AttrSeq:
			l.Seq = number
		case audit.AttrPrevHash:
			l.PrevHash = text
		case audit.AttrTime:
			if number > 0 {
				l.Time = time.Unix(0, number)
			}
		case audit.AttrType:
			l.Event = strings.TrimPrefix(text, "app.")
		case audit.AttrActor, audit.AttrUser:
			if l.Actor == "" {
				l.Actor = text
			}
		case audit.AttrTarget:
			l.Target = text
		case audit.AttrOutcome:
			l.Outcome = text
		case audit.AttrPeer:
			l.Peer = text
		case audit.AttrReason, audit.AttrError:
			note(text)
		case audit.AttrDetails:
			if r, ok := a.Value.(*ast.RecordLiteral); ok && r.ClassAd != nil {
				for _, d := range r.ClassAd.Attributes {
					if v := show(d.Value, 0); v != "" {
						note(d.Name + ": " + v)
					}
				}
			}
		case audit.AttrHost, audit.AttrSubsys, audit.AttrDaemonName:
		default:
			if v := show(a.Value, 0); v != "" {
				note(a.Name + ": " + v)
			}
		}
	}
	l.OK = l.Stream != "" && l.Seq > 0 && l.Event != ""
	l.Detail = strings.Join(detail, "; ")
	return l
}

func literal(e ast.Expr) (string, int64) {
	switch v := e.(type) {
	case *ast.StringLiteral:
		return v.Value, 0
	case *ast.IntegerLiteral:
		return strconv.FormatInt(v.Value, 10), v.Value
	}
	return "", 0
}

// show is a literal value, or a list of them, for people.
func show(e ast.Expr, depth int) string {
	switch v := e.(type) {
	case *ast.StringLiteral, *ast.IntegerLiteral:
		s, _ := literal(v)
		return s
	case *ast.BooleanLiteral:
		return strconv.FormatBool(v.Value)
	case *ast.RealLiteral:
		return strconv.FormatFloat(v.Value, 'g', -1, 64)
	case *ast.ListLiteral:
		if depth > 2 {
			return "…"
		}
		var items []string
		for i, x := range v.Elements {
			if i == 20 {
				items = append(items, "…")
				break
			}
			items = append(items, show(x, depth+1))
		}
		return strings.Join(items, ", ")
	}
	return "…"
}

// State is how far a stream has been received.
type State struct {
	Stream string
	// Next is the number of the record that comes next.
	Next int64
	// LastHash is that of the last line, or of the stream's name before the
	// first one.
	LastHash string
	// Asked is the number that the machine was told to go on with because it
	// had skipped some.
	Asked int64
}

// NewState is the state of a stream that nothing came from yet.
func NewState(stream string) State {
	return State{Stream: stream, Next: 1, LastHash: hash(stream)}
}

// StateAfter is the state of a stream whose last line is raw.
func StateAfter(stream string, seq int64, raw string) State {
	return State{Stream: stream, Next: seq + 1, LastHash: hash(raw + "\n")}
}

// Record is a line that is to be kept.
type Record struct {
	Line
	Seq     int64
	Raw     string
	Problem string // why the trail is not whole here, or ""
}

// Repeat is a line that came before, or should have.
type Repeat struct {
	Seq int64
	Raw string
}

// Broken reports whether a problem means that the trail was changed, rather
// than that records are missing.
func (r *Record) Broken() bool { return r.Problem != "" && !strings.HasPrefix(r.Problem, missing) }

const missing = "Missing before this: "

// MaxSeq is the highest number that a record may have.
const MaxSeq = 1 << 53

// ErrBatch is for a batch that cannot be a run of lines.
var ErrBatch = errors.New("first must be a positive number, and a line must not be empty or have a newline in it")

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Take checks the lines that follow in a stream, the first of which has the
// number first, and moves the state past them.
//
// If records are missing before them, Take first asks for those: it keeps
// nothing, and leaves Next where it was. A machine that no longer has them
// sends the same lines again, which are then kept.
func (s *State) Take(first int64, lines []string) (keep []Record, repeats []Repeat, err error) {
	if first < 1 || first > MaxSeq {
		return nil, nil, ErrBatch
	}
	for _, l := range lines {
		if l == "" || strings.ContainsAny(l, "\r\n") {
			return nil, nil, ErrBatch
		}
	}
	if len(lines) == 0 {
		return nil, nil, nil
	}
	if first > s.Next && s.Asked != s.Next {
		s.Asked = s.Next
		return nil, nil, nil
	}
	at, inRow := first, first <= s.Next // inRow: the last line kept or repeated came right before
	for _, raw := range lines {
		l := Parse(raw)
		if l.OK && l.Stream == s.Stream && l.Seq > at && l.Seq <= MaxSeq && at >= s.Next {
			at = l.Seq // numbers may be skipped within a journal
		}
		if at < s.Next {
			repeats = append(repeats, Repeat{Seq: at, Raw: raw})
			at++
			continue
		}
		r := Record{Line: l, Seq: at, Raw: raw}
		follows := l.PrevHash == s.LastHash
		switch {
		case !l.OK:
			r.Problem = "This is not a record."
		case l.Stream != s.Stream:
			r.Problem = "This record belongs to another journal."
		case l.Seq != at:
			r.Problem = fmt.Sprintf("This record is number %d of the journal, and came as number %d.", l.Seq, at)
		case at > s.Next && follows:
			r.Problem = missing + span(s.Next, at-1) + ", which the machine numbered but never wrote."
		case at > s.Next:
			r.Problem = missing + span(s.Next, at-1) + "."
			if inRow {
				r.Problem = "This record does not follow from the one before it, and " + span(s.Next, at-1) + " is missing in between."
			}
		case !follows:
			r.Problem = "This record does not follow from the one before it. One of them was changed, or others were removed."
		}
		keep = append(keep, r)
		s.Next, s.LastHash, s.Asked = at+1, hash(raw+"\n"), 0
		at++
		inRow = true
	}
	return keep, repeats, nil
}

func span(from, to int64) string {
	if from == to {
		return fmt.Sprintf("record %d", from)
	}
	return fmt.Sprintf("records %d to %d", from, to)
}
