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
	part := func(team, host string, hour int, gpu, cores float64) groupHour {
		return groupHour{group: team, host: host, hour: first.Add(time.Duration(hour) * time.Hour),
			did: store.Contribution{GPUSeconds: gpu * 3600, CPUCoreSeconds: cores * 3600}}
	}
	parts := []groupHour{
		part("a", "a1", 0, 6, 0), part("a", "a2", 1, 4, 0),
		// Bravo and Charlie tie on GPU-hours; Delta, Echo and Foxtrot on
		// both. Charlie has two machines.
		part("b", "b1", 0, 8, 1), part("c", "c1", 0, 5, 1), part("c", "c2", 0, 3, 1),
		part("d", "d1", 1, 5, 0), part("e", "e1", 1, 5, 0), part("f", "f1", 1, 5, 0),
		// A team that is not visible, one that is gone, and machines in no
		// team are Other.
		part("s", "s1", 0, 100, 0), part("s", "s2", 0, 0, 0), part("gone", "g1", 2, 3, 0), part("", "n1", 0, 7, 0), part("", "n2", 1, 2, 0),
		// Hours outside the chart count for nothing.
		part("a", "a1", -1, 50, 0), part("a", "a3", 3, 50, 0),
	}
	for _, c := range []struct {
		by   string
		want string
	}{
		{"gpu", "team Alpha 10 [6 4 0]; team Charlie 8 [8 0 0]; team Bravo 8 [8 0 0]; team Delta 5 [0 5 0]; team Echo 5 [0 5 0]; " +
			"other 117 [107 7 3]"},
		{"cpu", "team Charlie 2 [2 0 0]; team Bravo 1 [1 0 0]"},
	} {
		got := boardSeries(c.by, seriesTeam, first, 3, teams, parts)
		if s := seriesText(got); s != c.want {
			t.Errorf("by %s:\n got %s\nwant %s", c.by, s, c.want)
		}
		for _, x := range got {
			if x.Title == "Secret" || x.Kind != seriesTeam && x.Title != "" {
				t.Errorf("by %s: %+v", c.by, x)
			}
		}
	}
	if got := boardSeries("gpu", seriesTeam, first, 2, nil, nil); len(got) != 0 {
		t.Errorf("nothing: %+v", got)
	}
	// Other of one machine is shown; machines that gave nothing add nothing.
	one := []groupHour{part("a", "a1", 0, 1, 0), part("s", "s1", 0, 100, 0), part("s", "s2", 0, 0, 3), part("", "n1", 1, 0, 0)}
	if s, want := seriesText(boardSeries("gpu", seriesTeam, first, 2, teams, one)), "team Alpha 1 [1 0]; other 100 [100 0]"; s != want {
		t.Errorf("one machine:\n got %s\nwant %s", s, want)
	}
	if s, want := seriesText(boardSeries("gpu", seriesTeam, first, 2, teams, append(one, part("", "n1", 1, 1, 0)))), "team Alpha 1 [1 0]; other 101 [100 1]"; s != want {
		t.Errorf("two machines:\n got %s\nwant %s", s, want)
	}
	// The sixth team is Other, and its machines count toward it.
	six := []groupHour{part("a", "a1", 0, 6, 0), part("b", "b1", 0, 5, 0), part("c", "c1", 0, 4, 0), part("d", "d1", 0, 3, 0), part("e", "e1", 0, 2, 0),
		part("f", "f1", 0, 1, 0), part("", "n1", 0, 1, 0)}
	if s, want := seriesText(boardSeries("gpu", seriesTeam, first, 1, teams, six)), "team Alpha 6 [6]; team Bravo 5 [5]; team Charlie 4 [4]; team Delta 3 [3]; "+
		"team Echo 2 [2]; other 2 [2]"; s != want {
		t.Errorf("six teams:\n got %s\nwant %s", s, want)
	}

	// By institution, an institution without a visible team is Other, as is
	// what counts toward none.
	unis := []chartGroup{{id: "u", title: "Uni", visible: true}, {id: "v", title: "Hidden U", visible: false}}
	parts = []groupHour{part("u", "h1", 0, 1, 0), part("u", "h2", 0, 1, 0), part("", "h4", 0, 2, 0), part("", "h5", 0, 5, 0), part("gone", "h6", 0, 1, 0),
		part("v", "h7", 0, 1, 0)}
	if s, want := seriesText(boardSeries("gpu", seriesInstitution, first, 1, unis, parts)), "institution Uni 2 [2]; other 9 [9]"; s != want {
		t.Errorf("institutions:\n got %s\nwant %s", s, want)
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
	// The team that is not visible is Other, with Pat's machine in no team;
	// Hugo's machine, in no team, is left out.
	var got boardChart
	raw := pat.expect(http.StatusOK, "GET", "/leaderboard/hours?by=cpu", nil, &got)
	if n := len(got.Hours); n != 7*24 || !got.Hours[n-1].Equal(time.Now().Add(-time.Hour)) {
		t.Fatalf("%d hours, the last %v", n, got.Hours[n-1])
	}
	end := strings.Repeat("0 ", 7*24-1)
	if s, want := seriesText(got.Series), "team Olive Lab 1 ["+end+"1]; other 6 ["+end+"6]"; s != want {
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
	if s, want := seriesText(gpu.Series), "team Olive Lab 1 ["+end+"1]; other 2 ["+end+"2]"; s != want {
		t.Errorf("by GPU: got %s\nwant %s", s, want)
	}
	// Staff read the same, and so does anybody.
	if again := stan.expect(http.StatusOK, "GET", "/leaderboard/hours?by=cpu", nil, nil); again != raw {
		t.Errorf("staff: %s", again)
	}
	nobody := &browser{f: f}
	var public boardChart
	text := nobody.expect(http.StatusOK, "GET", "/public/leaderboard/hours?by=cpu", nil, &public)
	if text != raw {
		t.Errorf("public: got %s\nwant %s", text, raw)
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
	// By institution: Olive Lab is in none, so all is Other.
	var insts boardChart
	pat.expect(http.StatusOK, "GET", "/leaderboard/hours?by=cpu&unit=institutions", nil, &insts)
	if s, want := seriesText(insts.Series), "other 7 ["+end+"7]"; s != want {
		t.Errorf("institutions: got %s\nwant %s", s, want)
	}
	nobody.expect(http.StatusUnauthorized, "GET", "/leaderboard/hours", nil, nil)
	// Once staff show the team, it has its name.
	stan.post("/teams/"+quiet+"/visible", map[string]any{"visible": true})
	time.Sleep(publicBoardFor)
	pat.expect(http.StatusOK, "GET", "/leaderboard/hours?by=cpu", nil, &got)
	// A minute later, the chart has begun another hour. Other is only Pat's
	// machine now, and is shown all the same.
	if s, want := seriesText(got.Series), "team Quiet Team 2 ["+end+"2 0]; team Olive Lab 1 ["+end+"1 0]; other 4 ["+end+"4 0]"; s != want {
		t.Errorf("shown: got %s\nwant %s", s, want)
	}
}

func TestPublicBoardHours(t *testing.T) { synctest.Test(t, testPublicBoardHours) }

// The chart of the public leaderboard names visible teams and institutions,
// and nobody. Other, here only the machine of the team that is not visible,
// is shown without a name.
func testPublicBoardHours(t *testing.T) {
	p := newPublicFleet(t)
	nobody := &browser{f: p.f}
	end := strings.Repeat("0 ", 7*24-1)
	for path, want := range map[string]string{
		"by=cpu":                   "team Olive Lab 4 [" + end + "4]; team Small Lab 4 [" + end + "4]; other 8 [" + end + "8]",
		"by=cpu&unit=institutions": "institution Example University 4 [" + end + "4]; institution Tiny College 4 [" + end + "4]; other 8 [" + end + "8]",
		"unit=institutions":        "institution Example University 2 [" + end + "2]; institution Tiny College 1 [" + end + "1]; other 1 [" + end + "1]",
	} {
		var got boardChart
		raw := nobody.expect(http.StatusOK, "GET", "/public/leaderboard/hours?"+path, nil, &got)
		if s := seriesText(got.Series); s != want {
			t.Errorf("%s:\n got %s\nwant %s", path, s, want)
		}
		scrubbed := named.Replace(raw)
		for _, secret := range p.secrets() {
			if strings.Contains(scrubbed, secret) {
				t.Errorf("%s: anybody reads %q: %s", path, secret, raw)
			}
		}
		if keys := strings.Join(keysOf(t, raw), " "); keys != "by from hours kind series title to total unit values" {
			t.Errorf("%s: the members: %s", path, keys)
		}
		// Signed in, the chart is the same.
		if again := p.mei.expect(http.StatusOK, "GET", "/leaderboard/hours?"+path, nil, nil); again != raw {
			t.Errorf("%s: signed in %s", path, again)
		}
	}
	// Once Pat's other machine runs jobs in no team, Other has both.
	p.works(p.hosts[5], 0, 1, 1)
	time.Sleep(publicBoardFor)
	for path, want := range map[string]string{
		"by=cpu":                   "team Olive Lab 4 [" + end + "4 0]; team Small Lab 4 [" + end + "4 0]; other 9 [" + end + "9 0]",
		"by=cpu&unit=institutions": "institution Example University 4 [" + end + "4 0]; institution Tiny College 4 [" + end + "4 0]; other 9 [" + end + "9 0]",
	} {
		var got boardChart
		nobody.expect(http.StatusOK, "GET", "/public/leaderboard/hours?"+path, nil, &got)
		if s := seriesText(got.Series); s != want {
			t.Errorf("%s:\n got %s\nwant %s", path, s, want)
		}
	}
}
