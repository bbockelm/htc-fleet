package release

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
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

// The jobs of a report are those that can be true, each once.
func TestParseReportJobs(t *testing.T) {
	got, err := ParseReport(`JobsDone = 2
Jobs = [{"ap":"ap1.example.org","id":"12.0","project":"BioLab","start":1766156400,"end":1766160000,"ended":"done"},` +
		`{"ap":"ap1.example.org","id":"13.4","end":1766160100,"ended":"cut"},` +
		`{"id":"14.0","start":1766170000,"end":1766160200,"ended":"done","owner":"alice"},` +
		`{"ap":"ap1.example.org","id":"12.0","project":"BioLab","start":1766156400,"end":1766160000,"ended":"done"},` +
		`{"ap":"a\u202eb","id":"15.0","project":"` + strings.Repeat("p", MaxJobText+1) + `","end":1766160300,"ended":"cut"},` +
		`{"id":"16","end":1766160000,"ended":"done"},{"id":"17.0","ended":"done"},{"id":"18.0","end":1766160000,"ended":"gone"},` +
		`{"id":19.0,"end":1766160000,"ended":"done"},{"id":"20.0","end":1.5,"ended":"done"},"strange"]
`)
	if err != nil {
		t.Fatal(err)
	}
	at := func(s int64) time.Time { return time.Unix(s, 0).UTC() }
	want := []Job{
		{AP: "ap1.example.org", ID: "12.0", Project: "BioLab", Start: at(1766156400), End: at(1766160000), Ended: JobDone},
		{AP: "ap1.example.org", ID: "13.4", End: at(1766160100), Ended: JobCut}, // no project: none is shown
		{ID: "14.0", End: at(1766160200), Ended: JobDone},                       // it cannot start after it ended
		{ID: "15.0", End: at(1766160300), Ended: JobCut},                        // names that people may not read
	}
	if got.JobsDone != 2 || !reflect.DeepEqual(got.Jobs, want) {
		t.Errorf("got %d, %+v", got.JobsDone, got.Jobs)
	}
	for _, bad := range []string{"Jobs = what", `Jobs = {"id":"1.0"}`, "Jobs = []", "Jobs = "} {
		if got, err := ParseReport("CpusBusy = 1\n" + bad); err != nil || got.Jobs != nil || got.CpusBusy != 1 {
			t.Errorf("%q: %+v, %v", bad, got, err)
		}
	}
	var many []string
	for i := range MaxJobs + 5 {
		many = append(many, fmt.Sprintf(`{"id":"%d.0","end":1766160000,"ended":"done"}`, i))
	}
	if got, err := ParseReport("Jobs = [" + strings.Join(many, ",") + "]"); err != nil || len(got.Jobs) != MaxJobs || got.Jobs[0].ID != "0.0" {
		t.Errorf("many: %d jobs, %v", len(got.Jobs), err)
	}
}
