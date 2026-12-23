package lending

import (
	"encoding/json"
	"math/rand/v2"
	"os"
	"reflect"
	"testing"
)

type vector struct {
	Text  string   `json:"text"`
	Spans [][2]int `json:"spans"`
	Error string   `json:"error"`
}

func vectors(t *testing.T) []vector {
	t.Helper()
	data, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Cases []vector `json:"cases"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Cases) < 20 {
		t.Fatalf("only %d cases", len(v.Cases))
	}
	return v.Cases
}

func TestVectors(t *testing.T) {
	for _, c := range vectors(t) {
		h, err := Parse(c.Text)
		switch {
		case c.Error != "":
			if err == nil || err.Error() != c.Error {
				t.Errorf("Parse(%q) = %v, want the error %q", c.Text, err, c.Error)
			}
		case err != nil:
			t.Errorf("Parse(%q): %v", c.Text, err)
		case !reflect.DeepEqual(h.Spans(), c.Spans):
			t.Errorf("Parse(%q) = %v, want %v", c.Text, h.Spans(), c.Spans)
		}
	}
}

// What String writes reads back as the same minutes.
func TestStringReadsBack(t *testing.T) {
	check := func(h *Hours) {
		t.Helper()
		text := h.String()
		back, err := Parse(text)
		if err != nil {
			t.Fatalf("Parse(%q): %v", text, err)
		}
		if *back != *h {
			t.Fatalf("%q reads back as %v, not %v", text, back.Spans(), h.Spans())
		}
	}
	for _, c := range vectors(t) {
		if h, err := Parse(c.Text); err == nil {
			check(h)
		}
	}
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // the same cases every time
	for range 500 {
		h := new(Hours)
		for range r.IntN(6) {
			start, length := r.IntN(Week), r.IntN(3*Day)
			if r.IntN(3) == 0 {
				start -= start % Day
			}
			if r.IntN(3) == 0 {
				length -= length % Day
			}
			for i := start; i < start+length; i++ {
				h[i%Week] = true
			}
		}
		check(h)
	}
}

func TestString(t *testing.T) {
	for text, want := range map[string]string{
		"":                             "",
		"Mon-Sun":                      "",
		"never":                        "never",
		"mon-fri":                      "Mon-Fri",
		"Sun-Mon":                      "Sun-Mon",
		"Fri 18:00-08:00":              "Fri 18:00-08:00",
		"Mon 08:00-08:00":              "Mon 08:00-08:00",
		"Mon-Fri 18:00-08:00, Sat-Sun": "Mon 18:00-08:00, Tue 18:00-08:00, Wed 18:00-08:00, Thu 18:00-08:00, Fri 18:00-00:00, Sat-Sun",
		"Fri 18:00-08:00, Sat-Sun, Mon 00:00-08:00": "Fri 18:00-00:00, Sat-Sun, Mon 00:00-08:00",
	} {
		h, err := Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		if got := h.String(); got != want {
			t.Errorf("Parse(%q).String() = %q, want %q", text, got, want)
		}
	}
}

func TestWithinAndIntersect(t *testing.T) {
	parse := func(text string) *Hours {
		t.Helper()
		h, err := Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	limit := parse("Mon-Fri 18:00-08:00, Sat-Sun")
	for text, ok := range map[string]bool{
		"Mon-Fri 18:00-08:00, Sat-Sun": true,
		"Sat-Sun":                      true,
		"Fri 18:00-08:00":              true,
		"Mon-Fri 20:00-06:00":          true,
		"never":                        true,
		"Sun 20:00-06:00":              false, // Monday morning is not lent
		"Mon-Fri 17:00-08:00":          false,
		"":                             false,
		"Mon":                          false,
	} {
		if got := parse(text).Within(limit); got != ok {
			t.Errorf("%q within the limit: %v, want %v", text, got, ok)
		}
	}
	if !limit.Within(parse("")) {
		t.Error("not within every hour")
	}
	both := parse("Mon-Sun 20:00-06:00").Intersect(limit)
	if got, want := both.String(), "Mon 20:00-06:00, Tue 20:00-06:00, Wed 20:00-06:00, Thu 20:00-06:00, Fri 20:00-06:00, Sat 20:00-06:00, Sun 20:00-00:00"; got != want {
		t.Errorf("intersection = %q, want %q", got, want)
	}
	if got := parse("Mon-Fri 09:00-17:00").Intersect(parse("Sat-Sun")).String(); got != "never" {
		t.Errorf("no common hours = %q", got)
	}
}
