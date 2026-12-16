package trail

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/audit"
)

// journal returns the lines of a real journal with n records, and its name.
func journal(t *testing.T, n int) (lines []string, stream string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "J")
	j, err := audit.Open(audit.Options{Path: path, Host: "h", Subsys: "ZYGOTE"})
	if err != nil {
		t.Fatal(err)
	}
	for range n {
		e := audit.NewAppEvent("zygote.applied", "agent")
		e.Target, e.Outcome, e.Details = "g1", audit.OutcomeSuccess, map[string]any{"Count": 3, "Names": []string{"a", "b"}, "Why": "a \"b\"\nc"}
		j.RecordApp(t.Context(), e)
	}
	stream = j.Stats().StreamID
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := audit.NewReader(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	for {
		l, err := r.Next()
		if err != nil {
			break
		}
		lines = append(lines, strings.TrimSuffix(string(l.Raw), "\n"))
	}
	if len(lines) < n {
		t.Fatalf("%d lines", len(lines))
	}
	return lines, stream
}

func TestParse(t *testing.T) {
	lines, stream := journal(t, 1)
	var l Line
	for _, raw := range lines {
		if l = Parse(raw); l.Event == "zygote.applied" {
			break
		}
	}
	if !l.OK || l.Stream != stream || l.Actor != "agent" || l.Target != "g1" || l.Outcome != "success" || l.Time.IsZero() {
		t.Errorf("%+v", l)
	}
	for _, want := range []string{"Count: 3", "Names: a, b", `Why: a "b"`} {
		if !strings.Contains(l.Detail, want) {
			t.Errorf("%q lacks %q", l.Detail, want)
		}
	}
	for name, raw := range map[string]string{
		"no ClassAd":           "x",
		"a name given twice":   `[StreamId="s"; Seq=1; seq=2; Type="a"]`,
		"an expression":        `[StreamId=strcat("a","b"); Seq=1+1; Type="a"]`,
		"a reference":          `[StreamId="s"; Seq=Seq; Type="a"]`,
		"nothing in it":        `[]`,
		"deep, not a record":   strings.Repeat("[a=", 5000),
		"deep lists":           "[a=" + strings.Repeat("{", 5000) + "]",
		"deep parentheses":     "[a=" + strings.Repeat("(", 5000) + "1" + strings.Repeat(")", 5000) + "]",
		"not valid characters": "[a=\"\xff\xfe\"]",
	} {
		if l := Parse(raw); l.OK {
			t.Errorf("%s is a record: %+v", name, l)
		}
	}
}

func TestWholeTrail(t *testing.T) {
	lines, stream := journal(t, 5)
	st := NewState(stream)
	keep, repeats, err := st.Take(1, lines[:2])
	if err != nil || len(keep) != 2 || len(repeats) != 0 {
		t.Fatalf("%v %v %v", keep, repeats, err)
	}
	keep2, repeats, err := st.Take(1, lines)
	if err != nil || len(repeats) != 2 || len(keep2) != len(lines)-2 || st.Next != int64(len(lines))+1 {
		t.Fatalf("%v %v %v, next %d", keep2, repeats, err, st.Next)
	}
	for _, r := range append(keep, keep2...) {
		if r.Problem != "" {
			t.Errorf("record %d: %s", r.Seq, r.Problem)
		}
	}
	if resumed := StateAfter(stream, st.Next-1, lines[len(lines)-1]); resumed.Next != st.Next || resumed.LastHash != st.LastHash {
		t.Errorf("%+v, want %+v", resumed, st)
	}
}

func TestGap(t *testing.T) {
	lines, stream := journal(t, 6)
	st := NewState(stream)
	if _, _, err := st.Take(1, lines[:1]); err != nil {
		t.Fatal(err)
	}
	// What is missing is asked for once.
	if keep, _, _ := st.Take(4, lines[3:]); len(keep) != 0 || st.Next != 2 {
		t.Fatalf("kept %d, next %d", len(keep), st.Next)
	}
	keep, _, _ := st.Take(4, lines[3:])
	if len(keep) != len(lines)-3 || keep[0].Problem != "Missing before this: records 2 to 3." || keep[0].Broken() || keep[1].Problem != "" {
		t.Errorf("%+v", keep)
	}
	// The same again is a repeat.
	if keep, _, _ := st.Take(4, lines[3:]); len(keep) != 0 {
		t.Errorf("kept %d again", len(keep))
	}
}

func TestBrokenTrail(t *testing.T) {
	lines, stream := journal(t, 4)
	other, _ := journal(t, 2)
	for name, c := range map[string]struct {
		lines []string
		at    int // the record with the problem
		want  string
	}{
		"changed":         {[]string{lines[0], strings.Replace(lines[1], "agent", "nobody", 1), lines[2]}, 2, "does not follow"},
		"removed":         {[]string{lines[0], lines[2]}, 1, "is missing in between"},
		"swapped":         {[]string{lines[0], lines[2], lines[1]}, 1, "missing in between"},
		"another journal": {[]string{lines[0], other[1]}, 1, "another journal"},
		"not a record":    {[]string{lines[0], "hello"}, 1, "not a record"},
		"a wrong start":   {[]string{lines[1]}, 0, "record 1 is missing in between"},
	} {
		t.Run(name, func(t *testing.T) {
			st := NewState(stream)
			if name == "removed" {
				st.Asked = 2 // it was asked, and has not got it
			}
			keep, _, err := st.Take(1, c.lines)
			if err != nil || len(keep) <= c.at {
				t.Fatalf("%v %v", keep, err)
			}
			if r := keep[c.at]; !strings.Contains(r.Problem, c.want) || !r.Broken() {
				t.Errorf("%q", r.Problem)
			}
		})
	}
}

func TestBatchThatIsNone(t *testing.T) {
	st := NewState("s")
	for _, c := range []struct {
		first int64
		line  string
	}{{0, "x"}, {-1, "x"}, {MaxSeq + 1, "x"}, {1, ""}, {1, "a\nb"}, {1, "a\r"}} {
		if _, _, err := st.Take(c.first, []string{c.line}); !errors.Is(err, ErrBatch) {
			t.Errorf("%d %q: %v", c.first, c.line, err)
		}
	}
	if st != NewState("s") {
		t.Error("the state moved")
	}
}

func FuzzTake(f *testing.F) {
	f.Add(int64(1), `[StreamId="s"; Seq=1; Type="a"]`, `[StreamId="s"; Seq=9007199254740992; Type="a"]`)
	f.Add(int64(7), "x", "")
	f.Fuzz(func(t *testing.T, first int64, a, b string) {
		st := NewState("s")
		for range 2 {
			before := st.Next
			keep, _, err := st.Take(first, []string{a, b})
			if st.Next < before || st.Next > MaxSeq+3 {
				t.Fatalf("next went from %d to %d", before, st.Next)
			}
			if err != nil && len(keep) > 0 {
				t.Fatal("kept part of a bad batch")
			}
			last := before - 1
			for _, r := range keep {
				if r.Seq <= last {
					t.Fatalf("record %d after %d", r.Seq, last)
				}
				last = r.Seq
			}
		}
	})
}
