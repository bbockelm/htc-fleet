package server

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
)

// withPublicBoard turns the public leaderboard on.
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

// publicGroupsOf are the entries of a public leaderboard as text.
func publicGroupsOf(t *testing.T, got publicBoardPage) string {
	t.Helper()
	var groups []publicGroup
	if err := json.Unmarshal(got.Entries, &groups); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range groups {
		rank, title := "-", e.Title
		if e.Rank != nil {
			rank = fmt.Sprint(*e.Rank)
		}
		if e.Other {
			title = "(other)"
		}
		if e.Institution != "" {
			title += " of " + e.Institution
		}
		out = append(out, fmt.Sprintf("%s %s %g/%g %d jobs %d machines", rank, title, e.GPUHours, e.CoreHours, e.Jobs, e.Machines))
	}
	return strings.Join(out, ", ")
}

// publicFleet has a team that is visible, in an institution; another that
// is visible, in another institution; one that is not visible; and machines
// in no team, of whom one person is off the board.
type publicFleet struct {
	f                     *fleet
	olive, mei, pat, hugo *browser
	stan                  *browser
	lab, small, quiet     string
	university, college   string
	hosts                 []*testhost.Host
	works                 func(h *testhost.Host, gpu, cores, jobs int64)
}

func newPublicFleet(t *testing.T, change ...func(*fleet)) *publicFleet {
	f := newFleet(t, append([]func(*fleet){withPublicBoard}, change...)...)
	p := &publicFleet{f: f, olive: f.owner(), mei: f.signIn("mei", "members"), pat: f.signIn("pat", "members"), hugo: f.signIn("hugo", "members"), stan: f.staff()}
	sent := map[*testhost.Host]int64{}
	p.works = func(h *testhost.Host, gpu, cores, jobs int64) {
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
	institution := func(title, team string, lead *browser) string {
		var made struct{ Institution webRef }
		p.stan.expect(200, "POST", "/institutions", map[string]any{"title": title}, &made)
		lead.post("/teams/"+team+"/institution", map[string]any{"institution": made.Institution.ID})
		p.stan.post("/institutions/"+made.Institution.ID+"/decide", map[string]any{"team": team, "accept": true})
		return made.Institution.ID
	}
	p.lab, p.small, p.quiet = p.olive.createTeam("Olive Lab"), p.mei.createTeam("Small Lab"), p.pat.createTeam("Quiet Team")
	p.stan.post("/teams/"+p.lab+"/visible", map[string]any{"visible": true})
	p.stan.post("/teams/"+p.small+"/visible", map[string]any{"visible": true})
	p.university, p.college = institution("Example University", p.lab, p.olive), institution("Tiny College", p.small, p.mei)
	// The team that is not visible is in Tiny College too, but does not
	// count toward it.
	p.pat.post("/teams/"+p.quiet+"/institution", map[string]any{"institution": p.college})
	p.stan.post("/institutions/"+p.college+"/decide", map[string]any{"team": p.quiet, "accept": true})
	// Olive's three machines are in her lab; Mei's three in hers, but only
	// one runs jobs; one of Pat's in the team that is not visible, and one
	// in none, which does nothing.
	for _, x := range []struct {
		owner      *browser
		name, team string
	}{{p.olive, "olives-laptop", p.lab}, {p.olive, "olives-desktop", p.lab}, {p.olive, "olives-server", p.lab},
		{p.mei, "meis-desktop", p.small}, {p.pat, "pats-box", p.quiet}, {p.pat, "pats-idle-box", ""}, {p.hugo, "hugos-rig", ""},
		{p.mei, "meis-spare", p.small}, {p.mei, "meis-old-spare", p.small}} {
		h := f.joined(x.owner, x.name)
		if x.team != "" {
			x.owner.post("/machines/"+h.Token.HostID+"/team", map[string]any{"team": x.team})
		}
		p.hosts = append(p.hosts, h)
	}
	time.Sleep(time.Hour)
	for i, did := range [][3]int64{{1, 2, 3}, {1, 1, 1}, {0, 1, 1}, {1, 4, 5}, {2, 8, 1}, {0, 0, 0}, {4, 1, 1}} {
		if did != [3]int64{} {
			p.works(p.hosts[i], did[0], did[1], did[2])
		}
	}
	// Mei's spares were ready for jobs, and ran none.
	for _, h := range p.hosts[7:] {
		if err := h.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		end := time.Now()
		if _, err := h.SendActivity(t.Context(), api.ActivityBatch{StreamID: "s", First: 1, Records: []api.ActivityRecord{
			{Interval: &api.ActivityInterval{Start: end.Add(-time.Hour), End: end, State: api.ActivityReady}},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	// Olive and Hugo show their names, also on the public leaderboard, but
	// staff took Hugo off the board.
	p.olive.post("/me/leaderboard", map[string]any{"shown": true, "name": "Ollie", "public": true})
	p.mei.post("/me/leaderboard", map[string]any{"shown": true, "name": "Mei M"})
	p.hugo.post("/me/leaderboard", map[string]any{"shown": true, "name": "Hugo H", "public": true})
	p.stan.post("/leaderboard/people", map[string]any{"person": p.hugo.who.Principal, "hidden": true})
	return p
}

// secrets are what the public leaderboard of a publicFleet must never say:
// who people are, their names, their machines, the identifiers of teams and
// institutions, and the team that it does not name.
func (p *publicFleet) secrets() []string {
	out := []string{"idp.example.org", "olive", "Olive\"", "Ollie", "Mei M", "mei", "pat", "hugo", "Hugo", "laptop", "desktop", "server", "box", "rig",
		"spare", "Quiet", p.small, p.quiet, p.college, p.lab, p.university}
	for _, h := range p.hosts {
		out = append(out, h.Token.HostID)
	}
	return out
}

// named are the teams and the institutions that the public leaderboard of a
// publicFleet names.
var named = strings.NewReplacer("Olive Lab", "", "Example University", "", "Small Lab", "", "Tiny College", "")

func testPublicBoard(t *testing.T) {
	p := newPublicFleet(t)
	f := p.f
	got, raw := f.publicBoard("")
	// Every visible team, also Small Lab, whose spares ran no jobs. Other is
	// Quiet Team, which is not visible, and Pat's machine in no team; Hugo's
	// is left out.
	if s, want := publicGroupsOf(t, got), "1 Olive Lab of Example University 2/4 5 jobs 3 machines, 2 Small Lab of Tiny College 1/4 5 jobs 3 machines, "+
		"- (other) 1/8 1 jobs 2 machines"; s != want {
		t.Errorf("teams:\n got %s\nwant %s", s, want)
	}
	// All machines but Hugo's.
	if want := (publicTotals{Machines: 8, webContribution: webContribution{GPUHours: 4, CoreHours: 16, Hours: 5, OfferedHours: 7, Jobs: 11}}); got.Totals != want {
		t.Errorf("totals: %+v, want %+v", got.Totals, want)
	}
	if keys := strings.Join(keysOf(t, raw), " "); keys !=
		"by core_hours entries gpu_hours gpus hours institution jobs machines offered_hours other period products rank title totals unit" {
		t.Errorf("the members: %s", keys)
	}
	// Of Other, how many machines, and not what they are.
	if !strings.Contains(raw, `"other":true,"machines":2,"products":[],"gpus":false`) {
		t.Errorf("other: %s", raw)
	}
	_, byCPU := f.publicBoard("unit=teams&by=cpu&period=all")
	_, insts := f.publicBoard("unit=institutions")
	for _, text := range []string{raw, byCPU, insts} {
		scrubbed := named.Replace(text)
		for _, secret := range p.secrets() {
			if strings.Contains(scrubbed, secret) {
				t.Errorf("anybody reads %q: %s", secret, text)
			}
		}
	}
	// Quiet Team is in Tiny College, but not visible: it is Other here too.
	got, _ = f.publicBoard("unit=institutions")
	if s, want := publicGroupsOf(t, got), "1 Example University 2/4 5 jobs 3 machines, 2 Tiny College 1/4 5 jobs 3 machines, "+
		"- (other) 1/8 1 jobs 2 machines"; s != want {
		t.Errorf("institutions:\n got %s\nwant %s", s, want)
	}
	if !strings.Contains(insts, `"teams":1`) {
		t.Errorf("institutions: %s", insts)
	}

	// An answer is kept for a minute.
	first, _ := f.publicBoard("")
	before := f.publicMade()
	p.stan.post("/teams/"+p.quiet+"/visible", map[string]any{"visible": true})
	again, raw := f.publicBoard("")
	if f.publicMade() != before || string(again.Entries) != string(first.Entries) {
		t.Errorf("made %d answers, want %d: %s", f.publicMade(), before, raw)
	}
	time.Sleep(publicBoardFor)
	if f.publicBoard(""); f.publicMade() != before+1 {
		t.Errorf("made %d answers, want %d", f.publicMade(), before+1)
	}
	nobody := &browser{f: f}
	if _, _, h := nobody.do("GET", webPrefix+"/public/leaderboard", nil); h.Get("Cache-Control") != "public, max-age=60" {
		t.Errorf("Cache-Control %q", h.Get("Cache-Control"))
	}

	// The session tells of the public leaderboard.
	var session webSessionInfo
	p.olive.get("/session", &session)
	if !session.PublicBoard {
		t.Errorf("%+v", session)
	}
	// It has no people.
	for _, bad := range []string{"unit=people", "unit=x", "by=x", "period=1d"} {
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

// sumOf adds up the entries of a public leaderboard, Other too.
func sumOf(t *testing.T, got publicBoardPage) publicTotals {
	t.Helper()
	var groups []publicGroup
	if err := json.Unmarshal(got.Entries, &groups); err != nil {
		t.Fatal(err)
	}
	var sum publicTotals
	for _, e := range groups {
		sum.Machines += e.Machines
		sum.add(e.webContribution)
	}
	return sum
}

// near says that two totals are the same, but for rounding.
func near(a, b publicTotals) bool {
	same := func(x, y float64) bool { return math.Abs(x-y) < 1e-9 }
	return a.Machines == b.Machines && a.Jobs == b.Jobs && same(a.GPUHours, b.GPUHours) && same(a.CoreHours, b.CoreHours) &&
		same(a.Hours, b.Hours) && same(a.OfferedHours, b.OfferedHours)
}

// The totals are what the entries add up to, Other too, by team and by
// institution, in each period. A person whom staff took off the board counts
// in their team, and not in no team.
func TestPublicBoardTotals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPublicFleet(t)
		// Hugo puts his rig in Olive Lab; what it did in no team before is
		// left out.
		join(p.hugo, p.olive, p.lab)
		rig := p.hosts[6]
		p.hugo.post("/machines/"+rig.Token.HostID+"/team", map[string]any{"team": p.lab})
		time.Sleep(time.Hour)
		p.works(rig, 0, 2, 7)
		// And a visible team in no institution, which is Other by
		// institution.
		lone := p.mei.createTeam("Lone Team")
		p.stan.post("/teams/"+lone+"/visible", map[string]any{"visible": true})
		another := p.f.joined(p.mei, "meis-laptop")
		p.mei.post("/machines/"+another.Token.HostID+"/team", map[string]any{"team": lone})
		time.Sleep(time.Hour)
		p.works(another, 1, 3, 2)
		time.Sleep(time.Minute)
		var first publicTotals
		for i, q := range []string{"unit=teams&period=7d", "unit=institutions&period=7d", "unit=teams&period=all", "unit=institutions&period=all"} {
			got, _ := p.f.publicBoard(q)
			if sum := sumOf(t, got); !near(got.Totals, sum) {
				t.Errorf("%s: totals %+v, the entries %+v: %s", q, got.Totals, sum, publicGroupsOf(t, got))
			}
			if i == 0 {
				first = got.Totals
			} else if !near(got.Totals, first) {
				t.Errorf("%s: totals %+v, by team %+v", q, got.Totals, first)
			}
		}
		// Hugo's rig counts in Olive Lab, and not otherwise.
		for q, want := range map[string]string{
			"unit=teams": "1 Olive Lab of Example University 2/6 12 jobs 4 machines, 2 Small Lab of Tiny College 1/4 5 jobs 3 machines, " +
				"3 Lone Team 1/3 2 jobs 1 machines, - (other) 1/8 1 jobs 2 machines",
			"unit=institutions": "1 Example University 2/6 12 jobs 4 machines, 2 Tiny College 1/4 5 jobs 3 machines, " +
				"- (other) 2/11 3 jobs 3 machines",
		} {
			if got, _ := p.f.publicBoard(q); publicGroupsOf(t, got) != want {
				t.Errorf("%s:\n got %s\nwant %s", q, publicGroupsOf(t, got), want)
			}
		}
	})
}
