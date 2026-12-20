package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
)

type boardPage struct {
	Entries []webContributor
	You     webBoardSelf
}

func (p *browser) board(q string) boardPage {
	p.f.t.Helper()
	var out boardPage
	p.get("/leaderboard?"+q, &out)
	return out
}

// String is the entries as text.
func (b boardPage) String() string {
	var out []string
	for _, e := range b.Entries {
		s := "-"
		if e.Rank != nil {
			s = fmt.Sprint(*e.Rank)
		}
		s += fmt.Sprintf(" %q %g/%g", e.Name, e.GPUHours, e.CoreHours)
		if e.You {
			s += " you"
		}
		if e.Hidden {
			s += " hidden"
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

func TestBoard(t *testing.T) { synctest.Test(t, testBoard) }

func testBoard(t *testing.T) {
	f := newFleet(t)
	olive, mei, pat, stan := f.owner(), f.signIn("mei", "members"), f.signIn("pat", "members"), f.staff()
	a, b, c := f.joined(olive, "olives-laptop"), f.joined(olive, "b"), f.joined(mei, "c")
	f.joined(pat, "idle")
	if got := olive.board(""); len(got.Entries) != 0 || got.You.Machines != 2 || got.You.Shown || got.You.Name == "" {
		t.Errorf("before any activity: %+v", got)
	}
	works := func(h *testhost.Host, first, gpu, cores, jobs int64) {
		t.Helper()
		if err := h.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		end := time.Now()
		if _, err := h.SendActivity(t.Context(), api.ActivityBatch{StreamID: "s", First: first, Records: []api.ActivityRecord{
			{Interval: &api.ActivityInterval{Start: end.Add(-time.Hour), End: end, State: api.ActivityWorking}},
			{Hour: &api.ActivityHour{Start: end.Add(-time.Hour).Truncate(time.Hour), Source: "a", GPUSeconds: gpu * 3600, CPUCoreSeconds: cores * 3600, JobsDone: jobs}},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(time.Hour)
	works(a, 1, 1, 2, 3)
	works(b, 1, 0, 2, 4)
	works(c, 1, 1, 9, 0)
	want := func(name string, p *browser, q, want string) {
		t.Helper()
		if got := p.board(q).String(); got != want {
			t.Errorf("%s: got %s, want %s", name, got, want)
		}
	}
	want("olive", olive, "", `1 "" 1/9, 2 "" 1/4 you`)
	want("somebody without activity", pat, "by=cpu&period=all", `1 "" 1/9, 2 "" 1/4`)
	// Who does not show a name is nobody to others, whose machines have no
	// names either.
	pat.expect(http.StatusOK, "GET", "/leaderboard", nil, nil)
	_, raw := pat.request("GET", webPrefix+"/leaderboard", nil)
	for _, secret := range []string{"idp.example.org", "olive", "mei", "Olive", "Mei"} {
		if strings.Contains(raw, secret) {
			t.Errorf("others read %q: %s", secret, raw)
		}
	}
	for _, e := range stan.board("").Entries {
		if e.Person == nil || e.Person.Principal == "" || e.You {
			t.Errorf("staff: %+v", e)
		}
	}
	mine := olive.board("").Entries[1]
	if mine.Person != nil || mine.Machines != 2 || mine.Hours != 2 || mine.OfferedHours != 2 || mine.Jobs != 7 || !mine.GPUs || len(mine.Products) != 1 {
		t.Errorf("%+v", mine)
	}
	if all := olive.board("period=all").Entries; all[1].Jobs != 7 || all[0].Jobs != 0 {
		t.Errorf("all time: %+v", all)
	}

	boardNames(t, want, olive, pat)
	if you := olive.board("").You; you.Shown || you.Name != "Ollie" {
		t.Errorf("%+v", you)
	}

	// Staff take somebody off: others move up, and only they and staff see
	// them.
	var who string
	for _, e := range stan.board("").Entries {
		if *e.Rank == 1 {
			who = e.Person.Principal
		}
	}
	hide := map[string]any{"person": who, "hidden": true}
	olive.expect(http.StatusForbidden, "POST", "/leaderboard/people", hide, nil)
	stan.post("/leaderboard/people", hide)
	want("others", olive, "", `1 "" 1/4 you`)
	want("the person", mei, "", `1 "" 1/4, - "" 1/9 you hidden`)
	want("staff", stan, "period=all", `1 "" 1/4, - "" 1/9 hidden`)
	if !mei.board("").You.Hidden {
		t.Error("the person is not told")
	}
	stan.post("/leaderboard/people", map[string]any{"person": who, "hidden": false})
	want("back", olive, "", `1 "" 1/9, 2 "" 1/4 you`)
	stan.expect(http.StatusNotFound, "POST", "/leaderboard/people", map[string]any{"person": "nobody", "hidden": true}, nil)

	// What a machine did stays with its owner after it leaves the fleet.
	olive.post("/machines/"+a.Token.HostID+"/revoke", map[string]any{})
	for _, q := range []string{"", "period=all"} {
		want("a machine left", pat, q, `1 "" 1/9, 2 "" 1/4`)
	}
	// After 7 days, it is in all time only.
	time.Sleep(8 * 24 * time.Hour)
	pat = f.signIn("pat", "members")
	want("later", pat, "", "")
	want("later, all time", pat, "period=all", `1 "" 1/9, 2 "" 1/4`)
	for _, bad := range []string{"by=x", "period=1d"} {
		pat.expect(http.StatusBadRequest, "GET", "/leaderboard?"+bad, nil, nil)
	}
}

// boardNames is a person choosing the name others see.
func boardNames(t *testing.T, want func(string, *browser, string, string), olive, pat *browser) {
	t.Helper()
	olive.post("/me/leaderboard", map[string]any{"shown": true, "name": "  Ollie "})
	want("a name", pat, "", `1 "" 1/9, 2 "Ollie" 1/4`)
	_, raw := pat.request("GET", webPrefix+"/leaderboard", nil)
	if strings.Contains(raw, "idp.example.org") {
		t.Errorf("others read a principal: %s", raw)
	}
	if you := olive.board("").You; !you.Shown || you.Name != "Ollie" {
		t.Errorf("%+v", you)
	}
	for _, bad := range []map[string]any{{"shown": true}, {"shown": true, "name": strings.Repeat("x", 41)}, {"shown": false, "name": "a\u202eb"}} {
		olive.expect(http.StatusUnprocessableEntity, "POST", "/me/leaderboard", bad, nil)
	}
	olive.post("/me/leaderboard", map[string]any{"shown": false, "name": "Ollie"})
	want("the name withdrawn", pat, "", `1 "" 1/9, 2 "" 1/4`)
}
