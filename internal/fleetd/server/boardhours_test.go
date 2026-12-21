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
	var teams []*store.Team
	for _, x := range []struct {
		id, title string
		visible   bool
	}{{"a", "Alpha", true}, {"b", "Bravo", true}, {"c", "Charlie", true}, {"d", "Delta", true}, {"e", "Echo", true}, {"f", "Foxtrot", true},
		{"s", "Secret", false}, {"z", "Zero", true}} {
		teams = append(teams, &store.Team{ID: x.id, Title: x.title, Visible: x.visible})
	}
	part := func(team string, counted bool, hour int, gpu, cores float64) teamHour {
		return teamHour{team: team, counted: counted, hour: first.Add(time.Duration(hour) * time.Hour),
			did: store.Contribution{GPUSeconds: gpu * 3600, CPUCoreSeconds: cores * 3600}}
	}
	parts := []teamHour{
		// Alpha has a machine of somebody whom staff took off the board.
		part("a", true, 0, 6, 0), part("a", false, 1, 4, 0),
		// Bravo and Charlie tie on GPU-hours; Delta, Echo and Foxtrot on both.
		part("b", true, 0, 8, 1), part("c", true, 0, 8, 2),
		part("d", true, 1, 5, 0), part("e", true, 1, 5, 0), part("f", true, 1, 5, 0),
		// A team that is not visible, and one that is gone, are Other.
		part("s", true, 0, 100, 0), part("gone", true, 2, 3+1e-9, 0),
		// Hours outside the chart count for nothing.
		part("a", true, -1, 50, 0), part("a", true, 3, 50, 0),
	}
	hour := func(h int, gpu, cores int64) store.ActivityHour {
		return store.ActivityHour{Start: first.Add(time.Duration(h) * time.Hour), ActivityTotals: store.ActivityTotals{GPUSeconds: gpu * 3600, CPUCoreSeconds: cores * 3600}}
	}
	// All that the counted machines did: in teams, and 7 and 2 in none.
	all := []store.ActivityHour{hour(-1, 50, 0), hour(0, 6+8+8+100+7, 3), hour(1, 5+5+5+2, 0), hour(2, 3, 0), hour(3, 50, 0)}
	for _, c := range []struct{ by, want string }{
		{"gpu", "team Alpha 10 [6 4 0]; team Charlie 8 [8 0 0]; team Bravo 8 [8 0 0]; team Delta 5 [0 5 0]; team Echo 5 [0 5 0]; " +
			"other 108 [100 5 3]; none 9 [7 2 0]"},
		{"cpu", "team Charlie 2 [2 0 0]; team Bravo 1 [1 0 0]"},
	} {
		got := boardSeries(c.by, first, 3, teams, parts, all)
		if s := seriesText(got); s != c.want {
			t.Errorf("by %s:\n got %s\nwant %s", c.by, s, c.want)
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
	if got := boardSeries("gpu", first, 2, nil, nil, nil); len(got) != 0 {
		t.Errorf("nothing: %+v", got)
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
	if keys := strings.Join(keysOf(t, raw), " "); keys != "by from hours kind series title to total values" {
		t.Errorf("the members: %s", keys)
	}
	var gpu boardChart
	pat.expect(http.StatusOK, "GET", "/leaderboard/hours", nil, &gpu)
	if s, want := seriesText(gpu.Series), "team Olive Lab 1 ["+end+"1]; other 1 ["+end+"1]; none 1 ["+end+"1]"; s != want {
		t.Errorf("by GPU: got %s\nwant %s", s, want)
	}
	// Staff, and anybody, read the same.
	nobody := &browser{f: f}
	for _, p := range []*browser{stan, nobody} {
		path := "/leaderboard/hours?by=cpu"
		if p == nobody {
			path = "/public" + path
		}
		if again := p.expect(http.StatusOK, "GET", path, nil, nil); again != raw {
			t.Errorf("%s: %s", path, again)
		}
	}
	if _, _, h := nobody.do("GET", webPrefix+"/public/leaderboard/hours", nil); h.Get("Cache-Control") != "public, max-age=60" {
		t.Errorf("Cache-Control %q", h.Get("Cache-Control"))
	}
	if _, _, h := pat.do("GET", webPrefix+"/leaderboard/hours", nil); h.Get("Cache-Control") == "public, max-age=60" {
		t.Error("a cache may keep the signed-in answer")
	}
	for _, p := range []*browser{pat, nobody} {
		path := "/leaderboard/hours?by=x"
		if p == nobody {
			path = "/public" + path
		}
		p.expect(http.StatusBadRequest, "GET", path, nil, nil)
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
