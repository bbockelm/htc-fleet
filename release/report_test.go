package release

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestParseReport(t *testing.T) {
	got, err := ParseReport(`# from the startd
CpusBusy = 6
gpusbusy=1

JobsBlockedBy = "Owner, memory owner"
JobsReason = "the keyboard was used 2 minutes ago"
JobsDone = 12
JobsCut = 1
BytesIn = 4096
BytesOut = 0
Strange = what
`)
	want := Report{
		JobsBlockedBy: []string{"owner", "memory"}, JobsReason: "the keyboard was used 2 minutes ago",
		CpusBusy: 6, GpusBusy: 1, JobsDone: 12, JobsCut: 1, BytesIn: 4096,
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
	if got, err := ParseReport(""); err != nil || !reflect.DeepEqual(got, Report{}) {
		t.Errorf("empty: %+v, %v", got, err)
	}
	for _, bad := range []string{
		"CpusBusy",
		"CpusBusy = -1",
		"JobsDone = 1.5",
		"BytesIn = lots",
		"BytesOut = 99999999999999999999",
		strings.Repeat("# long\n", 3000),
		"CpusBusy = 1\n" + strings.Repeat("#", MaxReport-13), // as much as is kept: it may have been cut
	} {
		if _, err := ParseReport(bad); err == nil {
			t.Errorf("%.30q: accepted", bad)
		}
	}
	if _, err := ParseReport("CpusBusy = 1\n" + strings.Repeat("#", MaxReport-14)); err != nil {
		t.Errorf("just short of the most: %v", err)
	}
}

// What a report says is kept within bounds.
func TestParseReportBounds(t *testing.T) {
	long := strings.Repeat("é", MaxReason)
	got, err := ParseReport("JobsBlockedBy = owner, Gremlins, \x1b[31mfault, dust\n" +
		"JobsReason = \"the \x1b[2Jowner\u202e is \xffhere\"\nCpusBusy = 9223372036854775807\nBytesIn = 9223372036854775807\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"owner", OtherBlock}; !reflect.DeepEqual(got.JobsBlockedBy, want) {
		t.Errorf("categories %q", got.JobsBlockedBy)
	}
	if got.JobsReason != "the [2Jowner is here" || got.CpusBusy != maxBusy || got.BytesIn != maxCount {
		t.Errorf("%+v", got)
	}
	got, err = ParseReport("JobsReason = " + long)
	if err != nil || len(got.JobsReason) > MaxReason || !utf8.ValidString(got.JobsReason) || !strings.HasSuffix(got.JobsReason, "é...") {
		t.Errorf("%d bytes: %q, %v", len(got.JobsReason), got.JobsReason, err)
	}
}
