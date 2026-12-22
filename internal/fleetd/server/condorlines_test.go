package server

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetclient"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
)

// What the machine's owner sees of the lines of HTCondor's daemons.
func TestOwnersLine(t *testing.T) {
	for line, want := range map[string]string{
		// MasterLog, and lines of no daemon, as before
		"MasterLog: 12/22/26 10:00:00 Started DaemonCore process, pid and pgroup = 4242": "MasterLog: 12/22/26 10:00:00 Started DaemonCore process, pid and pgroup = 4242",
		"MasterLog: 12/22/26 10:00:00 connect to <10.0.0.5:9618> failed":                 "MasterLog: 12/22/26 10:00:00 connect to <10.0.0.5:9618> failed",
		"master: 12/22/26 10:00:00 Remote owner is alice@example.org":                    "master: 12/22/26 10:00:00 Remote owner is a user",
		"waiting for the guard": "waiting for the guard",
		"job 123.0 at 10.0.0.5": "job 123.0 at 10.0.0.5",
		// StartLog: addresses, users, job IDs
		"StartLog: 12/22/26 10:00:01 Got activate_claim request from shadow (<10.0.0.5:9618?addrs=10.0.0.5-9618&alias=ap.example.org&sock=shadow_1>)": "StartLog: 12/22/26 10:00:01 Got activate_claim request from shadow ([hidden])",
		"StartLog: 12/22/26 10:00:01 Request from <[2001:db8::5]:9618>":                                                                               "StartLog: 12/22/26 10:00:01 Request from [hidden]",
		"StartLog: 12/22/26 10:00:01 Remote owner is alice@example.org":                                                                               "StartLog: 12/22/26 10:00:01 Remote owner is a user",
		"StartLog: 12/22/26 10:00:01 slot1_1: Claimed by bob.smith+x@cs.example.edu for ever":                                                         "StartLog: 12/22/26 10:00:01 slot1_1: Claimed by [hidden] for ever",
		`StartLog: 12/22/26 10:00:01 Owner = "carol"`:                                                                                                 `StartLog: 12/22/26 10:00:01 Owner = "a user"`,
		"StartLog: 12/22/26 10:00:01 slot1_1[123.0]: Received job":                                                                                    "StartLog: 12/22/26 10:00:01 slot1_1[[hidden]]: Received job",
		"StartLog: 12/22/26 10:00:01 slot1_1: Remote job ID is 123.0":                                                                                 "StartLog: 12/22/26 10:00:01 slot1_1: Remote job ID is [hidden]",
		"StartLog: 12/22/26 10:00:01 slot1: Job 4567.12 requesting resources":                                                                         "StartLog: 12/22/26 10:00:01 slot1: Job [hidden] requesting resources",
		"StartLog: 12/22/26 10:00:01 GlobalJobId ap.example.org#123.0#1767000000":                                                                     "StartLog: 12/22/26 10:00:01 GlobalJobId ap.example.org#[hidden]#1767000000",
		"StartLog: 12/22/26 10:00:01 slot1: connect to 192.168.1.20 failed":                                                                           "StartLog: 12/22/26 10:00:01 slot1: connect to [hidden] failed",
		"StartLog: 12/22/26 10:00:01 peer fe80::1c2b:3ff:fe4a:1 and 2001:0db8:0:0:0:0:0:1":                                                            "StartLog: 12/22/26 10:00:01 peer [hidden] and [hidden]",
		"startd: 12/22/26 10:00:01 slot1_1[7.3]: from <10.0.0.5:9618>":                                                                                "startd: 12/22/26 10:00:01 slot1_1[[hidden]]: from [hidden]",
		// and what is the machine's own, or no name at all
		"StartLog: 12/22/26 10:00:01 slot1_1@mac-one.example.org: Changing state: Owner -> Unclaimed": "StartLog: 12/22/26 10:00:01 slot1_1@mac-one.example.org: Changing state: Owner -> Unclaimed",
		"StartLog: 12/22/26 10:00:01 ** $CondorVersion: 25.14.0 2026-08-14 $":                         "StartLog: 12/22/26 10:00:01 ** $CondorVersion: 25.14.0 2026-08-14 $",
		"StartLog: 12/22/26 10:00:01 slot1: Cpus: 1.0, Memory: 4096, Rank of this claim is: 0.0":      "StartLog: 12/22/26 10:00:01 slot1: Cpus: 1.0, Memory: 4096, Rank of this claim is: 0.0",
		"StartLog: 12/22/26 10:00:01 CronJob::Schedule 'OWNER' IR=F; In Starter::spawn":               "StartLog: 12/22/26 10:00:01 CronJob::Schedule 'OWNER' IR=F; In Starter::spawn",
		"StartLog: 12/22/26 10:00:01 macOS 26.2.1, MAC aa:bb:cc:dd:ee:ff, at 10:11:12":                "StartLog: 12/22/26 10:00:01 macOS 26.2.1, MAC aa:bb:cc:dd:ee:ff, at 10:11:12",
		"StartLog: [12 lines left out: too many to send]":                                             "StartLog: [12 lines left out: too many to send]",
	} {
		got, shown := ownersLine(line)
		if !shown || got != want {
			t.Errorf("%s\n got %t %s\nwant %s", line, shown, got, want)
		}
	}
	// The starters' logs only staff see.
	for _, line := range []string{
		"StarterLog.slot1: 12/22/26 10:00:02 About to exec /bin/job --token abc",
		"StarterLog.slot1_2: x", "SlotType1Log.slot1: x", "starter slot1_1: x", "starter: x",
		"StarterLog.slot1: [not read: it is a symbolic link]",
	} {
		if got, shown := ownersLine(line); shown {
			t.Errorf("%s: shown as %q", line, got)
		}
	}
	for _, line := range []string{"StarterLog: x", "StarterLog.slot1 x", "Starting job 1.0", "starters: x", "a StarterLog.slot1: x"} {
		if _, shown := ownersLine(line); !shown {
			t.Errorf("%s: hidden", line)
		}
	}
	if starterNote(1) != "[1 line of starter logs: visible to staff]" || starterNote(3) != "[3 lines of starter logs: visible to staff]" {
		t.Errorf("%q %q", starterNote(1), starterNote(3))
	}
}

// condorLines are lines as a Mac's condor component sends them, and as its
// owner sees them; staff see them as sent.
var condorLines = [][2]string{
	{"MasterLog: 12/22/26 10:00:00 Started DaemonCore process, pid and pgroup = 4242", "MasterLog: 12/22/26 10:00:00 Started DaemonCore process, pid and pgroup = 4242"},
	{"StartLog: 12/22/26 10:00:01 slot1_1[123.0]: Got activate_claim request from shadow (<10.0.0.5:9618?addrs=10.0.0.5-9618>)",
		"StartLog: 12/22/26 10:00:01 slot1_1[[hidden]]: Got activate_claim request from shadow ([hidden])"},
	{"StarterLog.slot1: 12/22/26 10:00:02 About to exec /bin/job --token abc", ""},
	{"SlotType1Log.slot1: 12/22/26 10:00:02 Job done", ""},
	{"", "[2 lines of starter logs: visible to staff]"},
	{"StartLog: 12/22/26 10:00:03 Remote owner is alice@example.org", "StartLog: 12/22/26 10:00:03 Remote owner is a user"},
}

func wantCondor(staff bool) []string {
	var out []string
	for _, l := range condorLines {
		if text := l[0]; staff && text != "" {
			out = append(out, text)
		} else if text := l[1]; !staff && text != "" {
			out = append(out, text)
		}
	}
	return out
}

// Each way of reading a machine's logs gives staff the lines as sent, and its
// owner the lines as ownersLine has them.
func TestCondorLinesByViewer(t *testing.T) {
	f, _ := newAppFleet(t)
	olive, stan := f.owner(), f.staff()
	h := f.joined(olive, "mac")
	l := testhost.NewLog("condor")
	for _, line := range condorLines {
		if line[0] != "" {
			l.Add(time.Now(), line[0])
		}
	}
	if err := l.Push(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	id := h.Token.HostID
	sessions := map[*browser]string{olive: f.connectApp(olive).Access, stan: f.connectApp(stan).Access}
	for _, p := range []*browser{olive, stan} {
		staff := p == stan
		want := strings.Join(wantCondor(staff), "\n")
		texts := func(how string, got []string) {
			t.Helper()
			if g := strings.Join(got, "\n"); g != want {
				t.Errorf("staff %t, %s:\n%s\nwant\n%s", staff, how, g, want)
			}
		}
		var got []string
		for _, line := range p.logs(h, url.Values{"source": {"condor"}}).Lines {
			got = append(got, line.Text)
		}
		texts("the page", got)
		_, text := p.request("GET", webPrefix+"/machines/"+id+"/logs/download?source=condor", nil)
		texts("the page's download", downloaded(text))
		r := f.reader(p)
		page, err := r.Logs(t.Context(), id, fleetclient.LogQuery{Source: "condor"})
		if err != nil {
			t.Fatal(err)
		}
		got = nil
		for _, line := range page.Lines {
			got = append(got, line.Text)
		}
		texts("the API", got)
		var out strings.Builder
		if err := r.Download(t.Context(), id, fleetclient.LogQuery{Source: "condor"}, &out); err != nil {
			t.Fatal(err)
		}
		texts("the API's download", downloaded(out.String()))
		var logs mcpLogsOut
		if e := call(t, f.mcpSession(sessions[p]), "machine_logs", map[string]any{"id": id, "source": "condor"}, &logs); e != "" {
			t.Fatal(e)
		}
		got = nil
		for _, line := range logs.Lines {
			got = append(got, line.Text)
		}
		texts("MCP", got)
		// A search does not find what the viewer may not see.
		found := p.logs(h, url.Values{"source": {"condor"}, "q": {"token"}}).Lines
		if (len(found) == 1) != staff {
			t.Errorf("staff %t: a search for a starter's line found %+v", staff, found)
		}
	}
}

// downloaded is the texts of a download's lines, without their times.
func downloaded(text string) []string {
	var out []string
	for line := range strings.Lines(text) {
		_, t, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		out = append(out, t)
	}
	return out
}
