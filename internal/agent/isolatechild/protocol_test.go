package isolatechild

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/bbockelm/htc-fleet/release"
)

// TestRoundTrip: what one side writes, the other reads as it was, with the
// version set.
func TestRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf, MaxWant)
	want := Want{Gen: 7, Table: true, Isolated: &Isolated{
		Key: "a", Supersede: true, OpenNets: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
		Releases: []Release{{Key: "a", Bridges: map[string]string{"ep": "htc-ep0"}, Isolation: &release.Isolation{
			Zones: []release.Zone{{Name: "ep", Network: "ep", Reach: []release.Reach{{Host: "cm.test", Pool: true, Ports: []string{"9618/tcp"}}}}},
			Block: &release.Block{Nets: "198.51.100.0/24"}, Supersedes: []string{"inet chtc_spark"},
		}}},
	}}
	msgs := []Message{
		{Hello: &Hello{Program: "1.2.3 abc"}},
		{Alive: true},
		{Status: &Status{Gen: 7, Passes: 3, Lookups: 2, Ready: "a", Table: true, Report: &Report{
			BlockedNets: "10.0.0.0/8", Gateways: "192.168.1.1", BlockedNets6: "fc00::/7", Gateways6: "fe80::1%eth0"}}},
		{Status: &Status{Gen: 7, Passes: 4, Problem: "isolation: no", Impossible: true, Withdrawn: true}},
		{Log: &Log{Level: 8, Msg: "m", Attrs: []string{"k", "v"}}},
	}
	if err := w.Send(want); err != nil {
		t.Fatal(err)
	}
	r := NewReader(&buf, MaxWant)
	got, err := r.Want()
	want.V = Version
	if err != nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("want %+v, %v", got, err)
	}
	w = NewWriter(&buf, MaxMessage)
	for _, m := range msgs {
		if err := w.Send(m); err != nil {
			t.Fatal(err)
		}
	}
	r = NewReader(&buf, MaxMessage)
	for _, m := range msgs {
		got, err := r.Message()
		m.V = Version
		if err != nil || !reflect.DeepEqual(*got, m) {
			t.Errorf("message %+v, %v; want %+v", got, err, m)
		}
	}
	if _, err := r.Message(); !errors.Is(err, io.EOF) {
		t.Errorf("at the end: %v", err)
	}
}

// TestGarbage: lines that are not messages are refused, each with an error,
// and nothing longer than the limit is kept.
func TestGarbage(t *testing.T) {
	for _, line := range []string{
		"not json\n",
		`{"v":2,"alive":true}` + "\n",
		`{"alive":true}` + "\n",
		`{"v":1}` + "\n",
		`{"v":1,"alive":true,"hello":{"program":"x"}}` + "\n",
		`{"v":1,"status":"x"}` + "\n",
		`{"v":1,"alive":true}`, // cut short
		`{"v":1,"log":{"msg":"` + strings.Repeat("x", MaxMessage) + `"}}` + "\n",
	} {
		_, err := NewReader(strings.NewReader(line), MaxMessage).Message()
		if err == nil || !errors.Is(err, ErrGarbage) && !errors.Is(err, ErrTooLong) && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%.40q: %v", line, err)
		}
	}
	if _, err := NewReader(strings.NewReader(`{"v":1,"gen":1,"isolated":{"releases":[{"key":"a"}]}}`+"\n"), MaxWant).Want(); !errors.Is(err, ErrGarbage) {
		t.Errorf("a release without isolation: %v", err)
	}
}

// TestClipped: the strings of a message are cut to their limits.
func TestClipped(t *testing.T) {
	long := strings.Repeat("x", 20<<10)
	var buf bytes.Buffer
	if err := NewWriter(&buf, 1<<20).Send(Message{Status: &Status{Problem: long, Ready: long, Report: &Report{BlockedNets: long}}}); err != nil {
		t.Fatal(err)
	}
	m, err := NewReader(&buf, 1<<20).Message()
	if err != nil {
		t.Fatal(err)
	}
	if st := m.Status; len(st.Problem) != maxText || len(st.Ready) != maxKey || len(st.Report.BlockedNets) != maxReport {
		t.Errorf("lengths %d %d %d", len(st.Problem), len(st.Ready), len(st.Report.BlockedNets))
	}
}

// TestStatusCut: a Status cut to the limits always fits a line, and a report
// that would be cut is withdrawn instead, with the rules not ready.
func TestStatusCut(t *testing.T) {
	var nets []string
	for n := range 2000 {
		nets = append(nets, fmt.Sprintf("10.%d.%d.0/24", n/256, n%256))
	}
	long := strings.Join(nets, ",")
	st := &Status{Gen: 1, Passes: 1, Ready: "k", Report: &Report{BlockedNets: long, Gateways: "10.0.0.1"}}
	st.Cut()
	if st.Report != nil || !st.Withdrawn || st.Ready != "" || st.Problem != "there are too many networks to report: 2000 blocked, 1 gateways" {
		t.Errorf("%+v", st)
	}
	// At the limits, and with every byte escaped: it fits, without the report
	// if need be.
	worst := strings.Repeat("\x01", 1<<20)
	full := strings.Repeat("1", maxReport)
	escaped := strings.Repeat("<", maxReport)
	for _, c := range []struct {
		report *Report
		kept   bool
	}{
		{&Report{BlockedNets: full, Gateways: full, BlockedNets6: full, Gateways6: full}, true},
		{&Report{BlockedNets: escaped, Gateways: escaped, BlockedNets6: escaped, Gateways6: escaped}, false},
	} {
		st = &Status{Ready: worst, Problem: worst, Report: c.report}
		st.Cut()
		if (st.Report != nil) != c.kept || st.Withdrawn == c.kept {
			t.Errorf("report kept %v, withdrawn %v", st.Report != nil, st.Withdrawn)
		}
		if err := NewWriter(io.Discard, MaxMessage).Send(Message{Status: st}); err != nil {
			t.Error(err)
		}
	}
	// Small ones stay as they are.
	st = &Status{Ready: "k", Problem: "p", Report: &Report{BlockedNets: "10.0.0.0/8"}}
	st.Cut()
	if st.Ready != "k" || st.Problem != "p" || st.Report == nil || st.Withdrawn {
		t.Errorf("%+v", st)
	}
}

// TestWantFits: a Want fits exactly when a Writer would send it.
func TestWantFits(t *testing.T) {
	for _, size := range []int{1000, MaxWant - 200, MaxWant - 59, MaxWant - 58, MaxWant} {
		w := Want{Gen: 1, Isolated: &Isolated{Key: strings.Repeat("k", size), Releases: []Release{}}}
		fits := WantFits(w) == nil
		sent := NewWriter(io.Discard, MaxWant).Send(w) == nil
		if fits != sent || size == 1000 && !fits || size == MaxWant && fits {
			t.Errorf("%d: fits %v, sent %v", size, fits, sent)
		}
	}
}
