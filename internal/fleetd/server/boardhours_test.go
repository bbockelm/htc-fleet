package server

import (
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
)

// seriesText is a chart's parts as text: kind, title, total and values.
func seriesText(series []webSeries) string {
	var out []string
	for _, x := range series {
		var values []string
		for _, v := range x.Values {
			values = append(values, fmt.Sprint(math.Round(v*1000)/1000))
		}
		out = append(out, strings.TrimSpace(fmt.Sprintf("%s %s", x.Kind, x.Title))+fmt.Sprintf(" %g [%s]", math.Round(x.Total*1000)/1000, strings.Join(values, " ")))
	}
	return strings.Join(out, "; ")
}

func TestBoardSeries(t *testing.T) {
	first := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var teams []chartGroup
	for _, x := range []struct {
		id, title string
		visible   bool
	}{{"a", "Alpha", true}, {"b", "Bravo", true}, {"c", "Charlie", true}, {"d", "Delta", true}, {"e", "Echo", true}, {"f", "Foxtrot", true},
		{"s", "Secret", false}, {"z", "Zero", true}} {
		teams = append(teams, chartGroup{id: x.id, title: x.title, visible: x.visible})
	}
	part := func(team, host string, counted bool, hour int, gpu, cores float64) groupHour {
		return groupHour{group: team, host: host, counted: counted, hour: first.Add(time.Duration(hour) * time.Hour),
			did: store.Contribution{GPUSeconds: gpu * 3600, CPUCoreSeconds: cores * 3600}}
	}
	parts := []groupHour{
		// Alpha has a machine of somebody whom staff took off the board.
		part("a", "a1", true, 0, 6, 0), part("a", "a2", false, 1, 4, 0),
		// Bravo and Charlie tie on GPU-hours; Delta, Echo and Foxtrot on
		// both. Charlie has two machines.
		part("b", "b1", true, 0, 8, 1), part("c", "c1", true, 0, 5, 1), part("c", "c2", true, 0, 3, 1),
		part("d", "d1", true, 1, 5, 0), part("e", "e1", true, 1, 5, 0), part("f", "f1", true, 1, 5, 0),
		// A team that is not visible, and one that is gone, are Other.
		part("s", "s1", true, 0, 100, 0), part("s", "s2", true, 0, 0, 0), part("s", "s3", true, 0, 0, 0), part("gone", "g1", true, 2, 3+1e-9, 0),
		// Hours outside the chart count for nothing.
		part("a", "a1", true, -1, 50, 0), part("a", "a3", true, 3, 50, 0),
	}
	hour := func(h int, gpu, cores int64) store.ActivityHour {
		return store.ActivityHour{Start: first.Add(time.Duration(h) * time.Hour), ActivityTotals: store.ActivityTotals{GPUSeconds: gpu * 3600, CPUCoreSeconds: cores * 3600}}
	}
	// All that the counted machines did: in teams, and 7 and 2 in none.
	all := []store.ActivityHour{hour(-1, 50, 0), hour(0, 6+8+8+100+7, 3), hour(1, 5+5+5+2, 0), hour(2, 3, 0), hour(3, 50, 0)}
	for _, c := range []struct {
		by    string
		least int
		want  string
	}{
		{"gpu", 0, "team Alpha 10 [6 4 0]; team Charlie 8 [8 0 0]; team Bravo 8 [8 0 0]; team Delta 5 [0 5 0]; team Echo 5 [0 5 0]; " +
			"other 108 [100 5 3]; none 9 [7 2 0]"},
		{"cpu", 0, "team Charlie 2 [2 0 0]; team Bravo 1 [1 0 0]"},
		// Alpha's machines in the chart are two, Charlie's two: both ran
		// jobs. Secret's three did not all.
		{"gpu", 2, "team Alpha 10 [6 4 0]; team Charlie 8 [8 0 0]; other 126 [108 15 3]; none 9 [7 2 0]"},
		{"gpu", 3, "other 144 [122 19 3]; none 9 [7 2 0]"},
	} {
		got := boardSeries(c.by, seriesTeam, first, 3, teams, parts, all, c.least)
		if s := seriesText(got); s != c.want {
			t.Errorf("by %s, %d machines:\n got %s\nwant %s", c.by, c.least, s, c.want)
		}
		for _, x := range got {
			if x.Title == "Secret" || x.Kind != seriesTeam && x.Title != "" {
				t.Errorf("by %s: %+v", c.by, x)
			}
			for _, v := range x.Values {
				if v < 0 {
					t.Errorf("by %s: %+v", c.by, x)
				}
			}
		}
	}
	if got := boardSeries("gpu", seriesTeam, first, 2, nil, nil, nil, 0); len(got) != 0 {
		t.Errorf("nothing: %+v", got)
	}

	// By institution, what counts toward none is in None, of counted
	// machines and of others.
	unis := []chartGroup{{id: "u", title: "Uni", visible: true}}
	parts = []groupHour{part("u", "h1", true, 0, 1, 0), part("u", "h2", true, 0, 1, 0), part("u", "h3", false, 0, 1, 0),
		part("", "h4", true, 0, 2, 0), part("", "h5", false, 0, 5, 0), part("gone", "h6", true, 0, 1, 0)}
	all = []store.ActivityHour{hour(0, 1+1+2+1, 0)}
	for least, want := range map[int]string{3: "institution Uni 3 [3]; other 1 [1]; none 7 [7]", 4: "other 4 [4]; none 7 [7]"} {
		if s := seriesText(boardSeries("gpu", seriesInstitution, first, 1, unis, parts, all, least)); s != want {
			t.Errorf("institutions, %d machines:\n got %s\nwant %s", least, s, want)
		}
	}
}

type boardChart struct {
	Hours  []time.Time
	Series []webSeries
}

func TestBoardHours(t *testing.T) { synctest.Test(t, testBoardHours) }

func testBoardHours(t *testing.T) {
	f := newFleet(t, withPublicBoard)
	olive, mei, pat, hugo, stan := f.owner(), f.signIn("mei", "members"), f.signIn("pat", "members"), f.signIn("hugo", "members"), f.staff()
	a, b, c, d := f.joined(olive, "olives-laptop"), f.joined(mei, "meis-desktop"), f.joined(pat, "pats-box"), f.joined(hugo, "hugos-rig")
	lab, quiet := olive.createTeam("Olive Lab"), mei.createTeam("Quiet Team")
	stan.post("/teams/"+lab+"/visible", map[string]any{"visible": true})
	olive.post("/machines/"+a.Token.HostID+"/team", map[string]any{"team": lab})
	mei.post("/machines/"+b.Token.HostID+"/team", map[string]any{"team": quiet})
	hugo.post("/me/leaderboard", map[string]any{"shown": true, "name": "Hugo H", "public": true})
	stan.post("/leaderboard/people", map[string]any{"person": hugo.who.Principal, "hidden": true})
	time.Sleep(time.Hour)
	// Each machine has one GPU, and twice the cores of the one before.
	for h, cores := range map[*testhost.Host]int64{a: 1, b: 2, c: 4, d: 8} {
		if err := h.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		end := time.Now()
		if _, err := h.SendActivity(t.Context(), api.ActivityBatch{StreamID: "s", First: 1, Records: []api.ActivityRecord{
			{Interval: &api.ActivityInterval{Start: end.Add(-time.Hour), End: end, State: api.ActivityWorking}},
			{Hour: &api.ActivityHour{Start: end.Add(-time.Hour).Truncate(time.Hour), Source: "a", GPUSeconds: 3600, CPUCoreSeconds: cores * 3600}},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	// The team that is not visible is Other; Hugo's machine, in no team,
	// is left out.
	var got boardChart
	raw := pat.expect(http.StatusOK, "GET", "/leaderboard/hours?by=cpu", nil, &got)
	if n := len(got.Hours); n != 7*24 || !got.Hours[n-1].Equal(time.Now().Add(-time.Hour)) {
		t.Fatalf("%d hours, the last %v", n, got.Hours[n-1])
	}
	end := strings.Repeat("0 ", 7*24-1)
	if s, want := seriesText(got.Series), "team Olive Lab 1 ["+end+"1]; other 2 ["+end+"2]; none 4 ["+end+"4]"; s != want {
		t.Errorf("got %s\nwant %s", s, want)
	}
	for _, secret := range []string{"Quiet", "idp.example.org", "olive", "Olive Lab\",\"id", "mei", "pat", "hugo", "Hugo", "laptop", "desktop", "box", "rig", lab, quiet} {
		if strings.Contains(strings.ReplaceAll(raw, "Olive Lab", ""), secret) {
			t.Errorf("others read %q: %s", secret, raw)
		}
	}
	if keys := strings.Join(keysOf(t, raw), " "); keys != "by from hours kind series title to total unit values" {
		t.Errorf("the members: %s", keys)
	}
	var gpu boardChart
	pat.expect(http.StatusOK, "GET", "/leaderboard/hours", nil, &gpu)
	if s, want := seriesText(gpu.Series), "team Olive Lab 1 ["+end+"1]; other 1 ["+end+"1]; none 1 ["+end+"1]"; s != want {
		t.Errorf("by GPU: got %s\nwant %s", s, want)
	}
	// Staff read the same. Anybody reads it without the name of a team
	// that fewer than 3 machines ran jobs for.
	if again := stan.expect(http.StatusOK, "GET", "/leaderboard/hours?by=cpu", nil, nil); again != raw {
		t.Errorf("staff: %s", again)
	}
	nobody := &browser{f: f}
	var public boardChart
	text := nobody.expect(http.StatusOK, "GET", "/public/leaderboard/hours?by=cpu", nil, &public)
	if s, want := seriesText(public.Series), "other 3 ["+end+"3]; none 4 ["+end+"4]"; s != want || strings.Contains(text, "Olive") {
		t.Errorf("public: got %s\nwant %s", s, want)
	}
	if _, _, h := nobody.do("GET", webPrefix+"/public/leaderboard/hours", nil); h.Get("Cache-Control") != "public, max-age=60" {
		t.Errorf("Cache-Control %q", h.Get("Cache-Control"))
	}
	if _, _, h := pat.do("GET", webPrefix+"/leaderboard/hours", nil); h.Get("Cache-Control") == "public, max-age=60" {
		t.Error("a cache may keep the signed-in answer")
	}
	for _, p := range []*browser{pat, nobody} {
		for _, bad := range []string{"by=x", "unit=people", "unit=x"} {
			path := "/leaderboard/hours?" + bad
			if p == nobody {
				path = "/public" + path
			}
			p.expect(http.StatusBadRequest, "GET", path, nil, nil)
		}
	}
	// By institution: Olive Lab is in none.
	var insts boardChart
	pat.expect(http.StatusOK, "GET", "/leaderboard/hours?by=cpu&unit=institutions", nil, &insts)
	if s, want := seriesText(insts.Series), "none 7 ["+end+"7]"; s != want {
		t.Errorf("institutions: got %s\nwant %s", s, want)
	}
	nobody.expect(http.StatusUnauthorized, "GET", "/leaderboard/hours", nil, nil)
	// Once staff show the team, it has its name.
	stan.post("/teams/"+quiet+"/visible", map[string]any{"visible": true})
	time.Sleep(publicBoardFor)
	pat.expect(http.StatusOK, "GET", "/leaderboard/hours?by=cpu", nil, &got)
	// A minute later, the chart has begun another hour.
	if s, want := seriesText(got.Series), "team Quiet Team 2 ["+end+"2 0]; team Olive Lab 1 ["+end+"1 0]; none 4 ["+end+"4 0]"; s != want {
		t.Errorf("shown: got %s\nwant %s", s, want)
	}
}

func TestPublicBoardHours(t *testing.T) { synctest.Test(t, testPublicBoardHours) }

// The chart of the public leaderboard names teams and institutions that 3
// machines ran jobs for, and nobody.
func testPublicBoardHours(t *testing.T) {
	p := newPublicFleet(t)
	nobody := &browser{f: p.f}
	end := strings.Repeat("0 ", 7*24-1)
	for path, want := range map[string]string{
		// Olive's 3 machines, then Mei's and Pat's in Other, then Pat's
		// other, which did nothing; Hugo's is left out.
		"by=cpu":                   "team Olive Lab 4 [" + end + "4]; other 12 [" + end + "12]",
		"by=cpu&unit=institutions": "institution Example University 4 [" + end + "4]; other 4 [" + end + "4]; none 8 [" + end + "8]",
		"unit=institutions":        "institution Example University 2 [" + end + "2]; other 1 [" + end + "1]; none 1 [" + end + "1]",
	} {
		var got boardChart
		raw := nobody.expect(http.StatusOK, "GET", "/public/leaderboard/hours?"+path, nil, &got)
		if s := seriesText(got.Series); s != want {
			t.Errorf("%s:\n got %s\nwant %s", path, s, want)
		}
		scrubbed := strings.NewReplacer("Olive Lab", "", "Example University", "").Replace(raw)
		for _, secret := range p.secrets() {
			if strings.Contains(scrubbed, secret) {
				t.Errorf("%s: anybody reads %q: %s", path, secret, raw)
			}
		}
		if keys := strings.Join(keysOf(t, raw), " "); keys != "by from hours kind series title to total unit values" {
			t.Errorf("%s: the members: %s", path, keys)
		}
	}
	// Signed in, the chart names the small team too, and its institution.
	var got boardChart
	p.mei.expect(http.StatusOK, "GET", "/leaderboard/hours?by=cpu&unit=institutions", nil, &got)
	if s, want := seriesText(got.Series), "institution Example University 4 ["+end+"4]; institution Tiny College 4 ["+end+"4]; none 8 ["+end+"8]"; s != want {
		t.Errorf("signed in:\n got %s\nwant %s", s, want)
	}
}
