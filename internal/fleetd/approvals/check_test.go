package approvals

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/api"
)

var now = time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)

func thumb(c byte) string { return strings.Repeat(string(c), 42) + "A" }

func listOf(keys ...Key) *List {
	return &List{Group: "Lab", Source: "Jamf", Profile: "lab", Expires: now.Add(time.Hour), Keys: keys}
}

func keyOf(thumbprint, serial, hostname string) Key {
	return Key{api.ApprovedKey{Thumbprint: thumbprint, Serial: serial, Hostname: hostname}}
}

func contact(thumbprint, hostname, serial string, open bool) *Contact {
	return &Contact{ID: "w-" + thumbprint[:4], Thumbprint: thumbprint, Machine: api.Machine{Hostname: hostname, Serial: serial},
		First: now.Add(-time.Hour), Last: now.Add(-time.Minute), Requests: 1, Networks: 1, Open: open}
}

func kindsOf(w []Warning) string {
	var out []string
	for _, w := range w {
		out = append(out, w.Kind)
	}
	return strings.Join(out, " ")
}

func TestCheckOutcomes(t *testing.T) {
	refused := contact(thumb('R'), "r", "", true)
	refused.Refused = now.Add(-time.Hour)
	known := NewKnown(now,
		[]*Contact{
			contact(thumb('O'), "open", "S-O", true),
			contact(thumb('L'), "lapsed", "", false),
			contact(thumb('D'), "differs", "S-X", true),
			contact(thumb('W'), "awaiting", "", true),
			refused,
		},
		[]*Member{
			{ID: "h-1", Label: "gone", Thumbprint: thumb('V'), Revoked: true},
			{ID: "h-2", Label: "in", Thumbprint: thumb('M'), Hostname: "in.example.org", Serial: "S-M"},
			{ID: "h-3", Label: "awaiting", Thumbprint: thumb('W'), Owner: "Otto", Awaiting: true},
		},
		[]*Approval{{List: "l-1", Group: "Lab 1", Profile: "p", By: "Stan", Key: keyOf(thumb('E'), "", "")}},
	)
	for _, c := range []struct {
		key     Key
		outcome Outcome
		kinds   string
	}{
		{keyOf(thumb('V'), "", ""), Revoked, ""},
		{keyOf(thumb('M'), "", ""), InFleet, ""},
		{keyOf(thumb('O'), "S-O", "OPEN"), Ready, ""},
		{keyOf(thumb('L'), "", ""), Asked, ""},
		{keyOf(thumb('N'), "S-N", "new"), Expected, ""},
		{keyOf(thumb('D'), "S-D", ""), Look, WarnList},
		{keyOf(thumb('W'), "", ""), Look, WarnOwner},
		{keyOf(thumb('R'), "", ""), Look, WarnRefused},
		{keyOf(thumb('E'), "", ""), Look, WarnOnList},
		{keyOf(thumb('S'), "S-M", ""), Look, WarnSerial},
		{keyOf(thumb('H'), "", "in"), Look, WarnHostname},
	} {
		r := Check(listOf(c.key), known)
		row := r.Rows[0]
		if row.Outcome != c.outcome || kindsOf(row.Warnings) != c.kinds {
			t.Errorf("%c: %s %q, want %s %q", c.key.Thumbprint[0], row.Outcome, kindsOf(row.Warnings), c.outcome, c.kinds)
		}
		want := 0
		if c.outcome.Approvable() {
			want = 1
		}
		if r.Approves() != want {
			t.Errorf("%c: approves %d", c.key.Thumbprint[0], r.Approves())
		}
	}
}

// A machine that a person turned down waits again only after it asks again,
// and one that has been silent for a day no longer waits.
func TestWaiting(t *testing.T) {
	refused := contact(thumb('R'), "r", "", false)
	refused.Refused = now
	again := contact(thumb('A'), "a", "", true)
	again.Refused = now.Add(-time.Hour)
	silent := contact(thumb('S'), "s", "", false)
	silent.Last = now.Add(-WaitingFor - time.Minute)
	k := NewKnown(now, []*Contact{refused, again, silent, contact(thumb('W'), "w", "", true)}, nil, nil)
	var got []string
	for _, c := range k.Waiting() {
		got = append(got, c.Thumbprint[:1])
	}
	slices.Sort(got)
	if strings.Join(got, "") != "AW" {
		t.Errorf("%v", got)
	}
	if r := Check(listOf(keyOf(thumb('W'), "", "")), k); r.Others != 1 {
		t.Errorf("others %d", r.Others)
	}
}

// The token changes with what a machine says, but not with how often it
// asked.
func TestToken(t *testing.T) {
	token := func(change func(c *Contact)) string {
		c := contact(thumb('O'), "open", "S-O", true)
		change(c)
		return Check(listOf(keyOf(thumb('O'), "", "")), NewKnown(now, []*Contact{c}, nil, nil)).Token
	}
	base := token(func(*Contact) {})
	if token(func(c *Contact) { c.Requests, c.Last = 9, now }) != base {
		t.Error("the number of requests changed the token")
	}
	for name, change := range map[string]func(c *Contact){
		"product":  func(c *Contact) { c.Machine.Product = "Other" },
		"platform": func(c *Contact) { c.Machine.Platform = "darwin/arm64" },
		"open":     func(c *Contact) { c.Open = false },
	} {
		if token(change) == base {
			t.Errorf("%s did not change the token", name)
		}
	}
}

func TestSameHostname(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"lab-1", "LAB-1.", true},
		{"lab-1", "lab-1.example.org", true},
		{"lab-1.example.org", "lab-1.example.org", true},
		{"lab.a.edu", "lab.b.edu", false},
		{"lab-1", "lab-2", false},
	} {
		if got := SameHostname(c.a, c.b); got != c.same {
			t.Errorf("%s %s: %v", c.a, c.b, got)
		}
	}
}
