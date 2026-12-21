package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
)

func withPublicBoard(f *fleet) { f.cfg.PublicLeaderboard = true }

// withPages serves a small web interface with a page of the public
// leaderboard.
func withPages(f *fleet) {
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	f.opts.pages = fstest.MapFS{"index.html": file("home"), "404.html": file("nothing here"), "public/leaderboard.html": file("the board"),
		"public/leaderboard.txt": file("board data"), "public/leaderboard/__next.public.txt": file("segment")}
}

// Without FLEETD_PUBLIC_LEADERBOARD, the public leaderboard and its page
// answer as what does not exist.
func TestPublicBoardOff(t *testing.T) {
	f := newFleet(t, withPages)
	nobody, olive := &browser{f: f}, f.owner()
	for _, p := range []*browser{nobody, olive} {
		for _, path := range []string{"/public/leaderboard", "/public/leaderboard.txt", "/public/leaderboard/__next.public.txt"} {
			status, body := p.request("GET", path, nil)
			_, none := p.request("GET", strings.Replace(path, "leaderboard", "nothing", 1), nil)
			if status != http.StatusNotFound || body != none {
				t.Errorf("%s: %d %s, want 404 %s", path, status, body, none)
			}
		}
		for _, path := range []string{"/public/leaderboard", "/public/leaderboard/hours"} {
			status, body := p.request("GET", webPrefix+path, nil)
			_, none := p.request("GET", webPrefix+"/public/nothing", nil)
			if status != http.StatusNotFound || body != none {
				t.Errorf("%s: %d %s, want 404 %s", path, status, body, none)
			}
		}
	}
	for _, p := range []*browser{nobody, olive} {
		if _, text := p.request("GET", webPrefix+"/session", nil); strings.Contains(text, "public") {
			t.Errorf("the session tells of a public leaderboard that is off: %s", text)
		}
	}
}

func TestPublicBoardPages(t *testing.T) {
	f := newFleet(t, withPages, withPublicBoard)
	nobody := &browser{f: f}
	for path, want := range map[string]string{"/public/leaderboard": "the board", "/public/leaderboard.txt": "board data",
		"/public/leaderboard/__next.public.txt": "segment"} {
		if status, body := nobody.request("GET", path, nil); status != http.StatusOK || body != want {
			t.Errorf("%s: %d %s", path, status, body)
		}
	}
	if status, _ := nobody.request("POST", "/public/leaderboard", nil); status != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", status)
	}
}

// publicBoardPage is what the public leaderboard answers.
type publicBoardPage struct {
	Totals  publicTotals
	Entries json.RawMessage
}

// publicBoard reads the public leaderboard without a session, and returns
// the answer and its text.
func (f *fleet) publicBoard(q string) (publicBoardPage, string) {
	f.t.Helper()
	nobody := &browser{f: f}
	var out publicBoardPage
	text := nobody.expect(http.StatusOK, "GET", "/public/leaderboard?"+q, nil, &out)
	return out, text
}

// keysOf are the names of all the members of the objects in a JSON text.
func keysOf(t *testing.T, text string) []string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatal(err)
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, x := range v {
				if !slices.Contains(out, k) {
					out = append(out, k)
				}
				walk(x)
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	walk(v)
	slices.Sort(out)
	return out
}

func (f *fleet) publicMade() int {
	f.srv.public.mu.Lock()
	defer f.srv.public.mu.Unlock()
	return f.srv.public.made
}

func TestPublicBoard(t *testing.T) { synctest.Test(t, testPublicBoard) }

func testPublicBoard(t *testing.T) {
	f := newFleet(t, withPublicBoard)
	olive, mei, pat, hugo, stan := f.owner(), f.signIn("mei", "members"), f.signIn("pat", "members"), f.signIn("hugo", "members"), f.staff()
	a, b, c, d := f.joined(olive, "olives-laptop"), f.joined(mei, "meis-desktop"), f.joined(pat, "pats-box"), f.joined(hugo, "hugos-rig")
	f.joined(pat, "pats-idle-box")
	sent := map[*testhost.Host]int64{}
	works := func(h *testhost.Host, gpu, cores, jobs int64) {
		t.Helper()
		if err := h.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		end := time.Now()
		records := []api.ActivityRecord{
			{Interval: &api.ActivityInterval{Start: end.Add(-time.Hour), End: end, State: api.ActivityWorking}},
			{Hour: &api.ActivityHour{Start: end.Add(-time.Hour).Truncate(time.Hour), Source: "a", GPUSeconds: gpu * 3600, CPUCoreSeconds: cores * 3600, JobsDone: jobs}},
		}
		if _, err := h.SendActivity(t.Context(), api.ActivityBatch{StreamID: "s", First: sent[h] + 1, Records: records}); err != nil {
			t.Fatal(err)
		}
		sent[h] += int64(len(records))
	}
	// Teams: one visible, in an institution, and one that only staff see.
	lab, quiet := olive.createTeam("Olive Lab"), mei.createTeam("Quiet Team")
	stan.post("/teams/"+lab+"/visible", map[string]any{"visible": true})
	var made struct{ Institution webRef }
	stan.expect(200, "POST", "/institutions", map[string]any{"title": "Example University"}, &made)
	olive.post("/teams/"+lab+"/institution", map[string]any{"institution": made.Institution.ID})
	stan.post("/institutions/"+made.Institution.ID+"/decide", map[string]any{"team": lab, "accept": true})
	olive.post("/machines/"+a.Token.HostID+"/team", map[string]any{"team": lab})
	mei.post("/machines/"+b.Token.HostID+"/team", map[string]any{"team": quiet})

	time.Sleep(time.Hour)
	works(a, 1, 2, 3)
	works(b, 1, 4, 5)
	works(c, 0, 8, 1)
	works(d, 4, 1, 1)
	// Olive shows her name here too; Mei only to the fleet; Pat not at all.
	// Hugo would, but staff took him off the board.
	olive.post("/me/leaderboard", map[string]any{"shown": true, "name": "Ollie", "public": true})
	mei.post("/me/leaderboard", map[string]any{"shown": true, "name": "Mei M"})
	hugo.post("/me/leaderboard", map[string]any{"shown": true, "name": "Hugo H", "public": true})
	stan.post("/leaderboard/people", map[string]any{"person": hugo.who.Principal, "hidden": true})
	// Shown only to the fleet, a name is not on the public leaderboard.
	olive.expect(http.StatusUnprocessableEntity, "POST", "/me/leaderboard", map[string]any{"shown": false, "name": "Ollie", "public": true}, nil)
	if log := f.audit(store.AuditFilter{Events: []string{store.BoardNamed.Name}}); len(log) == 0 ||
		!strings.Contains(string(log[len(log)-1].Fields), `"Public":true`) {
		t.Errorf("the audit log: %+v", log)
	}

	got, raw := f.publicBoard("")
	var people []publicContributor
	if err := json.Unmarshal(got.Entries, &people); err != nil {
		t.Fatal(err)
	}
	var shown []string
	for _, e := range people {
		shown = append(shown, fmt.Sprintf("%d %q %g/%g %d machines", *e.Rank, cmpName(e.Name), e.GPUHours, e.CoreHours, e.Machines))
	}
	if s := strings.Join(shown, ", "); s != `1 "A contributor" 1/4 1 machines, 2 "Ollie" 1/2 1 machines, 3 "A contributor" 0/8 2 machines` {
		t.Errorf("by GPU: %s", s)
	}
	if want := (publicTotals{Machines: 4, webContribution: webContribution{GPUHours: 2, CoreHours: 14, Hours: 3, OfferedHours: 3, Jobs: 9}}); got.Totals != want {
		t.Errorf("totals: %+v, want %+v", got.Totals, want)
	}
	if keys := strings.Join(keysOf(t, raw), " "); keys !=
		"by core_hours entries gpu_hours gpus hours jobs machines name offered_hours period products rank totals unit" {
		t.Errorf("the members: %s", keys)
	}
	for _, secret := range []string{"idp.example.org", "olive", "Olive", "Mei M", "mei", "pat", "hugo", "Hugo", "laptop", "desktop", "box", "rig"} {
		if strings.Contains(raw, secret) {
			t.Errorf("anybody reads %q: %s", secret, raw)
		}
	}
	if !strings.Contains(raw, `"name":"Ollie"`) {
		t.Errorf("no name: %s", raw)
	}

	// Teams that are visible, by their name, with their institution's.
	_, raw = f.publicBoard("unit=teams&by=cpu&period=all")
	if want := `"entries":[{"rank":1,"title":"Olive Lab","institution":"Example University","machines":1,"products":["Test Machine"],"gpus":true,` +
		`"gpu_hours":1,"core_hours":2,"hours":1,"offered_hours":1,"jobs":3}]`; !strings.Contains(raw, want) || strings.Contains(raw, "Quiet") {
		t.Errorf("teams: %s", raw)
	}
	_, raw = f.publicBoard("unit=institutions")
	if keys := strings.Join(keysOf(t, raw), " "); !strings.Contains(raw, `"title":"Example University"`) || !strings.Contains(raw, `"teams":1`) ||
		keys != "by core_hours entries gpu_hours gpus hours jobs machines offered_hours period products rank teams title totals unit" {
		t.Errorf("institutions: %s", raw)
	}

	// An answer is kept for a minute.
	before := f.publicMade()
	first, _ := f.publicBoard("")
	mei.post("/me/leaderboard", map[string]any{"shown": true, "name": "Mei M", "public": true})
	again, raw := f.publicBoard("")
	if f.publicMade() != before || string(again.Entries) != string(first.Entries) {
		t.Errorf("made %d answers, want %d: %s", f.publicMade(), before, raw)
	}
	time.Sleep(publicBoardFor)
	if _, raw = f.publicBoard(""); f.publicMade() != before+1 || !strings.Contains(raw, `"name":"Mei M"`) {
		t.Errorf("made %d answers, want %d: %s", f.publicMade(), before+1, raw)
	}
	nobody := &browser{f: f}
	if _, _, h := nobody.do("GET", webPrefix+"/public/leaderboard", nil); h.Get("Cache-Control") != "public, max-age=60" {
		t.Errorf("Cache-Control %q", h.Get("Cache-Control"))
	}

	// The session tells of the public leaderboard, and the signed-in one of
	// the choice.
	var session webSessionInfo
	olive.get("/session", &session)
	var self boardPage
	olive.get("/leaderboard", &self)
	if !session.PublicBoard || !self.You.Public || !self.You.Shown {
		t.Errorf("%+v %+v", session, self.You)
	}
	for _, bad := range []string{"unit=x", "by=x", "period=1d"} {
		nobody.expect(http.StatusBadRequest, "GET", "/public/leaderboard?"+bad, nil, nil)
	}
	// One network may ask only so often.
	for range publicPerMinute - 1 {
		nobody.request("GET", webPrefix+"/public/leaderboard", nil)
	}
	if status, _ := nobody.request("GET", webPrefix+"/public/leaderboard", nil); status != http.StatusTooManyRequests {
		t.Errorf("past the limit: %d", status)
	}
}

func cmpName(name string) string {
	if name == "" {
		return "A contributor"
	}
	return name
}
