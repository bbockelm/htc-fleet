package approvals

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/api"
)

// MaxBytes is the largest list that Parse reads.
const MaxBytes = 1 << 20

// LineError is what is wrong with one line of a list.
type LineError struct {
	Line int
	Text string
}

func (e *LineError) Error() string { return fmt.Sprintf("line %d: %s", e.Line, e.Text) }

// columnNames are the spellings of each column, without spaces, hyphens and
// underscores.
var columnNames = map[string]string{
	"thumbprint": "thumbprint", "fingerprint": "thumbprint",
	"serial": "serial", "serialnumber": "serial",
	"hostname": "hostname",
	"label":    "label",
}

// ColumnNames are the names of the columns that Parse reads, as people see
// them.
const ColumnNames = "thumbprint (or fingerprint), serial (or serial number), hostname (or host name) and label"

// likeKnown are parts of the names of columns that look like one that Parse
// reads. Such a column is refused, so that nothing that the list says is
// left unchecked.
var likeKnown = []string{"thumb", "finger", "serial", "host", "label"}

// Parse reads a list of keys, as a spreadsheet saves or copies it: the first
// line names the columns, which are separated by commas, semicolons or tabs.
// It refuses the whole list for one bad line. unused are the columns that it
// does not know.
func Parse(data []byte) (keys []Key, unused []string, err error) {
	if len(data) > MaxBytes {
		return nil, nil, fmt.Errorf("the list is larger than %d MB", MaxBytes>>20)
	}
	data = bytes.TrimPrefix(data, []byte("\ufeff"))
	if !utf8.Valid(data) || bytes.ContainsAny(data, "\x00\ufffd") {
		return nil, nil, errors.New("the list is not text in UTF-8; save it as CSV UTF-8")
	}
	r := csv.NewReader(bytes.NewReader(data))
	r.Comma = separator(data)
	head, err := r.Read()
	if errors.Is(err, io.EOF) {
		return nil, nil, errEmpty
	}
	if err != nil {
		return nil, nil, lineError(err)
	}
	line, _ := r.FieldPos(0)
	columns, unused, why := readHead(head)
	if why != "" {
		return nil, nil, &LineError{line, why}
	}
	lines := map[string]int{} // of each thumbprint and serial number
	for {
		record, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, lineError(err)
		}
		if !slices.ContainsFunc(record, func(f string) bool { return strings.TrimSpace(f) != "" }) {
			continue // a spreadsheet's empty row
		}
		line, _ := r.FieldPos(0)
		if len(keys) == api.MaxApprovedKeys {
			return nil, nil, &LineError{line, fmt.Sprintf("a list has at most %d machines", api.MaxApprovedKeys)}
		}
		k, why := readKey(record, columns)
		if why == "" {
			why = repeated(lines, &k, line)
		}
		if why != "" {
			return nil, nil, &LineError{line, why}
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil, nil, errEmpty
	}
	return keys, unused, nil
}

// separator is the one that the first line has most of, outside quotes.
func separator(data []byte) rune {
	counts := map[rune]int{}
	quoted := false
	for _, c := range string(bytes.TrimLeft(data, "\r\n")) {
		if c == '"' {
			quoted = !quoted
		}
		if !quoted && c == '\n' {
			break
		}
		if !quoted {
			counts[c]++
		}
	}
	best := ','
	for _, c := range []rune{';', '\t'} {
		if counts[c] > counts[best] {
			best = c
		}
	}
	return best
}

func lineError(err error) error {
	p, ok := errors.AsType[*csv.ParseError](err)
	switch {
	case !ok:
		return err
	case errors.Is(p.Err, csv.ErrFieldCount):
		return &LineError{p.StartLine, "it has more or fewer columns than the first line"}
	case errors.Is(p.Err, csv.ErrQuote), errors.Is(p.Err, csv.ErrBareQuote):
		return &LineError{p.StartLine, "a quotation mark is out of place"}
	}
	return &LineError{p.StartLine, p.Err.Error()}
}

// readHead returns the place of each column that is known.
func readHead(head []string) (columns map[string]int, unused []string, why string) {
	columns = map[string]int{}
	for i, name := range head {
		name = strings.TrimSpace(name)
		plain := strings.NewReplacer(" ", "", "_", "", "-", "").Replace(strings.ToLower(name))
		c, known := columnNames[plain]
		if !known {
			if NotAThumbprint(name) == "" {
				return nil, nil, "it must name the columns, as in thumbprint,serial,hostname,label"
			}
			if slices.ContainsFunc(likeKnown, func(part string) bool { return strings.Contains(plain, part) }) {
				return nil, nil, "the column “" + name + "” is not one of " + ColumnNames + "; rename it, or remove it"
			}
			if name != "" {
				unused = append(unused, name)
			}
			continue
		}
		if _, twice := columns[c]; twice {
			return nil, nil, "two columns are called " + c
		}
		columns[c] = i
	}
	if _, ok := columns["thumbprint"]; !ok {
		return nil, nil, "no column is called thumbprint"
	}
	return columns, unused, ""
}

func readKey(record []string, columns map[string]int) (Key, string) {
	field := func(name string) string {
		if i, ok := columns[name]; ok {
			return strings.TrimSpace(record[i])
		}
		return ""
	}
	k := Key{api.ApprovedKey{Thumbprint: field("thumbprint"), Serial: field("serial"), Hostname: field("hostname"), Label: field("label")}}
	if why := NotAThumbprint(k.Thumbprint); why != "" {
		return k, why
	}
	return k, k.unfit()
}

// repeated notes the line of a key, and says if an earlier line has the same.
func repeated(lines map[string]int, k *Key, line int) string {
	for _, f := range []struct{ name, value string }{{"thumbprint", k.Thumbprint}, {"serial number", k.Serial}} {
		if f.value == "" {
			continue
		}
		id := f.name + " " + f.value
		if first, ok := lines[id]; ok {
			return fmt.Sprintf("the %s is the same as on line %d", f.name, first)
		}
		lines[id] = line
	}
	return ""
}
