// Package lending reads HTC_EP_LENDING_HOURS: the hours of the week during
// which a machine may be lent, in its local time.
//
// The value is entries separated by commas, each days and maybe a time
// range: Mon-Fri 18:00-08:00, Sat-Sun. Days are Mon to Sun in any case, one
// or a range, which may run past Sunday into Monday. A day without a time
// range is the whole day. A time range that ends at or before it starts runs
// past midnight into the next day. An empty value is every hour, and never
// is none.
//
// spark/files/htc_ep.py and web/src/lib/hours.ts read the same syntax, with
// the same messages; testdata/vectors.json holds the cases on which the three
// agree.
package lending

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	// Day is the minutes of a day.
	Day = 24 * 60
	// Week is the minutes of a week.
	Week = 7 * Day
)

// Hours are the minutes of a week, from Monday 00:00, during which a machine
// may be lent.
type Hours [Week]bool

var dayNames = [7]string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}

var entryRE = regexp.MustCompile(`^([A-Za-z]+)(?: *- *([A-Za-z]+))?(?: +([0-9]{1,2}:[0-9]{2}) *- *([0-9]{1,2}:[0-9]{2}))?$`)

// Parse reads a value. Its error says what is wrong, without a capital
// letter or a full stop.
func Parse(text string) (*Hours, error) {
	h := new(Hours)
	text = strings.Trim(text, " ")
	if text == "" {
		for i := range h {
			h[i] = true
		}
		return h, nil
	}
	if strings.EqualFold(text, "never") {
		return h, nil
	}
	for raw := range strings.SplitSeq(text, ",") {
		entry := strings.Trim(raw, " ")
		if entry == "" {
			return nil, errors.New("an entry is empty; remove the extra comma")
		}
		if strings.EqualFold(entry, "never") {
			return nil, errors.New("never stands alone")
		}
		m := entryRE.FindStringSubmatch(entry)
		if m == nil {
			return nil, fmt.Errorf(`cannot read "%s"; write days, as Mon-Fri, and hours unless all day, as Mon-Fri 18:00-08:00`, entry)
		}
		first, err := dayOf(m[1])
		if err != nil {
			return nil, err
		}
		last := first
		if m[2] != "" {
			if last, err = dayOf(m[2]); err != nil {
				return nil, err
			}
		}
		start, end := 0, Day
		if m[3] != "" {
			if start, err = minuteOf(m[3]); err != nil {
				return nil, err
			}
			if end, err = minuteOf(m[4]); err != nil {
				return nil, err
			}
			if end <= start {
				end += Day
			}
		}
		for d := first; ; d = (d + 1) % 7 {
			for i := d*Day + start; i < d*Day+end; i++ {
				h[i%Week] = true
			}
			if d == last {
				break
			}
		}
	}
	return h, nil
}

func dayOf(word string) (int, error) {
	for i, name := range dayNames {
		if strings.EqualFold(word, name) {
			return i, nil
		}
	}
	return 0, fmt.Errorf(`"%s" is not a day; write Mon, Tue, Wed, Thu, Fri, Sat or Sun`, word)
}

func minuteOf(t string) (int, error) {
	hh, mm, _ := strings.Cut(t, ":")
	h, _ := strconv.Atoi(hh)
	m, _ := strconv.Atoi(mm)
	if h > 23 || m > 59 {
		return 0, fmt.Errorf(`"%s" is not a time of day; write 00:00 to 23:59`, t)
	}
	return h*60 + m, nil
}

// Within reports whether every minute of h is one of limit's.
func (h *Hours) Within(limit *Hours) bool {
	for i, lent := range h {
		if lent && !limit[i] {
			return false
		}
	}
	return true
}

// Intersect is the minutes of both h and o.
func (h *Hours) Intersect(o *Hours) *Hours {
	out := new(Hours)
	for i := range out {
		out[i] = h[i] && o[i]
	}
	return out
}

// Spans are h's minutes as half-open ranges [start, end), in order, each as
// long as it can be within the week.
func (h *Hours) Spans() [][2]int {
	out := [][2]int{}
	for i := 0; i < Week; i++ {
		if !h[i] {
			continue
		}
		j := i
		for j < Week && h[j] {
			j++
		}
		out = append(out, [2]int{i, j})
		i = j
	}
	return out
}

// String writes h in the syntax that Parse reads: empty for every minute,
// never for none.
func (h *Hours) String() string {
	free := -1
	for i, lent := range h {
		if !lent {
			free = i
			break
		}
	}
	if free < 0 {
		return ""
	}
	var out []string
	// From a minute that is not lent, so that no span runs past the end.
	for i := 0; i < Week; {
		if !h[(free+i)%Week] {
			i++
			continue
		}
		j := i
		for j < Week && h[(free+j)%Week] {
			j++
		}
		out = append(out, span(free+i, j-i)...)
		i = j
	}
	if len(out) == 0 {
		return "never"
	}
	return strings.Join(out, ", ")
}

// span writes the minutes from start, which may be past the end of the week,
// for length.
func span(start, length int) []string {
	timed := func(from, to int) string {
		return fmt.Sprintf("%s %02d:%02d-%02d:%02d", dayNames[from/Day%7], from%Day/60, from%60, to%Day/60, to%60)
	}
	if start%Day != 0 && length <= Day {
		return []string{timed(start, start+length)}
	}
	var out []string
	if head := (Day - start%Day) % Day; head > 0 {
		out = append(out, timed(start, start+head))
		start, length = start+head, length-head
	}
	if whole := length / Day; whole > 0 {
		days := dayNames[start/Day%7]
		if whole > 1 {
			days += "-" + dayNames[(start/Day+whole-1)%7]
		}
		out = append(out, days)
		start, length = start+whole*Day, length-whole*Day
	}
	if length > 0 {
		out = append(out, timed(start, start+length))
	}
	return out
}
