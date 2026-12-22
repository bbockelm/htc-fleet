package server

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
)

// Each form that names a job's user, as the machine's owner sees it.
func TestJobOwnerForms(t *testing.T) {
	shown := func(line string) string {
		text, _ := shownTo(&request{}).Line(line)
		return text
	}
	for line, want := range map[string]string{
		"slot1_1: Remote owner is alice@chtc.wisc.edu":                         "slot1_1: Remote owner is a user",
		"Finished releasing claim <1.2.3.4:9618>#1 (owner: 'o'brien@x.edu')":   "Finished releasing claim <1.2.3.4:9618>#1 (owner: 'a user')",
		"docker rmi htcondor.org/alice_at_chtc.wisc.edu/chtc-job/alpine-3":     "docker rmi htcondor.org/a-user/chtc-job/alpine-3",
		`Owner = "alice"`:                                                      `Owner = "a user"`,
		`job=27.0 user=alice@chtc.wisc.edu slot=1`:                             `job=27.0 user="a user" slot=1`,
		`RemoteUser = "alice \"al\" smith"; AcctGroupUser='alice'`:             `RemoteUser = "a user"; AcctGroupUser='a user'`,
		`requirements: (TARGET.Owner == "alice")`:                              `requirements: (TARGET.Owner == "a user")`,
		`(Owner =!= "alice") && (Owner != "bob") && Owner =?= "carol"`:         `(Owner =!= "a user") && (Owner != "a user") && Owner =?= "a user"`,
		`Owner is "alice" || TARGET.RemoteOwner isnt "bob"`:                    `Owner is "a user" || TARGET.RemoteOwner isnt "a user"`,
		`AccountingGroup = "group_x.alice@chtc.wisc.edu"`:                      `AccountingGroup = "group_x.a user"`,
		`RemoteGroup = "alice"; accountinggroup=group_a.group_b.bob`:           `RemoteGroup = "a user"; accountinggroup="group_a.group_b.a user"`,
		`{"job": "27.0", "user": "alice@chtc.wisc.edu", "Owner": "alice"}`:     `{"job": "27.0", "user": "a user", "Owner": "a user"}`,
		"claimed by user: alice@chtc.wisc.edu for 3 min":                       `claimed by user: "a user" for 3 min`,
		"the owner is using the machine; OwnerIdleSeconds = 70 from /home/bob": "the owner is using the machine; OwnerIdleSeconds = 70 from /home/bob",
		"slot1: State change: Claimed/Busy":                                    "slot1: State change: Claimed/Busy",
	} {
		if got := shown(line); got != want {
			t.Errorf("%s\n got %s\nwant %s", line, got, want)
		}
		if got := shown(shown(line)); got != want {
			t.Errorf("twice: %s", got)
		}
	}
	if shownTo(&request{staff: true}) != nil {
		t.Error("staff see lines changed")
	}
}

func BenchmarkShownToOwner(b *testing.B) {
	shown := shownTo(&request{}).Line
	lines := []string{strings.Repeat("slot1: State change: Claimed/Busy ", 4), `job=27.0 user=alice@chtc.wisc.edu slot=1`}
	for i := 0; b.Loop(); i++ {
		shown(lines[i%2])
	}
}

// A download waits for its place among those that read logs.
func TestLogDownloadWaits(t *testing.T) { synctest.Test(t, testLogDownloadWaits) }

func testLogDownloadWaits(t *testing.T) {
	f := newFleet(t)
	olive := f.owner()
	h := f.joined(olive, "one")
	l := testhost.NewLog("startd")
	l.Add(time.Now(), "a line")
	if err := l.Push(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	for range cap(f.srv.reading) {
		f.srv.reading <- struct{}{}
	}
	got := make(chan string, 1)
	go func() {
		_, text := olive.request("GET", webPrefix+"/machines/"+h.Token.HostID+"/logs/download?source=startd", nil)
		got <- text
	}()
	synctest.Wait()
	select {
	case text := <-got:
		t.Fatalf("downloaded while every place was taken: %q", text)
	default:
	}
	<-f.srv.reading
	if text := <-got; !strings.Contains(text, "a line") {
		t.Errorf("%q", text)
	}
	for range cap(f.srv.reading) - 1 {
		<-f.srv.reading
	}
}
