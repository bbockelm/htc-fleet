package distress

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/release"
	"github.com/bbockelm/htc-fleet/windows/wsl"
)

func TestReport(t *testing.T) {
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 5, 1, 12, 0, 0, 5, time.UTC)
	m := wsl.Machine{Manufacturer: "Acme", Model: "Desk 1", Hostname: "PC-1", Serial: "S1", WindowsBuild: "26100.1"}
	body, err := New(key, Report{Time: at, Machine: m, Problem: "it broke", Log: []string{"line 1", "line 2"}})
	if err != nil {
		t.Fatal(err)
	}
	u, err := Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	r, err := u.Verify()
	if err != nil {
		t.Fatal(err)
	}
	if !r.Key.Equal(key.PublicKey()) || !r.Time.Equal(at) || r.Machine != m || r.Problem != "it broke" ||
		strings.Join(r.Log, "|") != "line 1|line 2" {
		t.Errorf("the report came out as %+v", r)
	}

	changed, err := Parse(bytes.Replace(body, []byte("it broke"), []byte("it works"), 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := changed.Verify(); err == nil {
		t.Error("a changed report verified")
	}
	for name, bad := range map[string][]byte{
		"nothing":       nil,
		"no signature":  body[:bytes.Index(body, []byte("\n-\n"))+3],
		"one more":      append(bytes.Clone(body), "Kind = distress\n-\n"...),
		"too large":     append(bytes.Clone(body), bytes.Repeat([]byte("#"), MaxBody)...),
		"no time":       bytes.Replace(body, []byte("Time = 2026"), []byte("Time = x"), 1),
		"another kind":  bytes.Replace(body, []byte("Kind = distress"), []byte("Kind = owner"), 1),
		"a broken key":  bytes.Replace(body, []byte("Key = ml-dsa-87:"), []byte("Key = ml-dsa-87:AAAA"), 1),
		"no line break": []byte("Kind = distress"),
	} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

// The longest report fits, and keeps the end of the log.
func TestReportIsCut(t *testing.T) {
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("\u00e9", 5000)
	var lines []string
	for i := range 400 {
		lines = append(lines, fmt.Sprintf("%d %s", i, long))
	}
	body, err := New(key, Report{Time: time.Now(), Problem: "x" + long, Log: lines,
		Machine: wsl.Machine{Manufacturer: long, Model: long, Hostname: long, Serial: long, WindowsBuild: long}})
	if err != nil {
		t.Fatal(err)
	}
	u, err := Parse(body)
	if err != nil {
		t.Fatalf("%d bytes: %v", len(body), err)
	}
	r, err := u.Verify()
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Log) != MaxLines || !strings.HasPrefix(r.Log[MaxLines-1], "399 ") {
		t.Errorf("%d lines", len(r.Log))
	}
	if n := len(r.Problem); n > MaxProblem || n < MaxProblem-1 || strings.ContainsRune(r.Problem, '\ufffd') {
		t.Errorf("the problem has %d bytes", n)
	}
}
