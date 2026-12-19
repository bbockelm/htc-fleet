package release

import (
	"reflect"
	"strings"
	"testing"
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
	} {
		if _, err := ParseReport(bad); err == nil {
			t.Errorf("%.30q: accepted", bad)
		}
	}
}
