package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetclient"
)

// evil is what a machine could send to take over a terminal: it sets the
// clipboard, clears the screen, starts a CSI as C1, and has a byte that is
// not UTF-8.
const evil = "\x1b]52;c;ZXZpbA==\x07\x1b[2J\u009b31m\xffevil\u202e\u2028x\u2029"

// fakeService answers as a service would, to a person whose token is "tok".
func fakeService(t *testing.T) *httptest.Server {
	t.Helper()
	polls := 0
	var srv *httptest.Server
	answer := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	seen := time.Now().Add(-time.Minute)
	machine := api.MachineSummary{ID: "h-1", Label: "one", Owner: "Olive", Hostname: "one.example.org", Profile: "default",
		State: api.MachineState{Key: "running", Text: "Running the latest configuration."}, SeenAt: &seen}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, api.MachinesPath) && r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			answer(w, api.ErrorResponse{Error: "invalid_token"})
			return
		}
		switch r.URL.Path {
		case api.MetadataPath:
			answer(w, map[string]string{"issuer": srv.URL, "device_authorization_endpoint": srv.URL + "/oauth/device",
				"token_endpoint": srv.URL + "/oauth/token"})
		case "/oauth/device":
			if r.PostFormValue("client_id") != api.PersonClientID || r.PostFormValue("scope") != api.ScopePerson {
				t.Errorf("device request %v", r.PostForm)
			}
			answer(w, map[string]any{"device_code": "dc", "user_code": "BCDF-GHJK", "verification_uri": srv.URL + "/cli",
				"verification_uri_complete": srv.URL + "/cli?user_code=BCDF-GHJK", "expires_in": 900, "interval": 5})
		case "/oauth/token":
			if r.PostFormValue("device_code") != "dc" || r.PostFormValue("grant_type") != api.GrantDevice {
				t.Errorf("token request %v", r.PostForm)
			}
			if polls++; polls == 1 {
				w.WriteHeader(http.StatusBadRequest)
				answer(w, api.ErrorResponse{Error: "authorization_pending"})
				return
			}
			answer(w, map[string]any{"access_token": "tok", "token_type": "bearer", "expires_in": 3600})
		case api.MachinesPath:
			answer(w, api.MachineList{Machines: []api.MachineSummary{machine}})
		case api.MachinesPath + "/h-1":
			answer(w, api.MachineDetail{MachineSummary: machine, OwnerPrincipal: "olive@idp",
				Components: []api.ComponentStatus{{Name: "main", State: "running", Image: "example.org/x"},
					{Name: "evil", State: "running", Program: evil}},
				Logs: []api.LogSource{{Name: "main", Bytes: 10}}, Events: []api.MachineEvent{{At: seen, Text: "Joined."}},
				Held: "r 2 because it refuses", Settings: []api.SettingOrigin{{Name: "allow", From: "built-in default"}}})
		case api.MachinesPath + "/h-1/logs":
			if r.URL.Query().Get("source") != "main" {
				t.Errorf("logs %v", r.URL.Query())
			}
			answer(w, api.LogPage{Lines: []api.LogEntry{{Time: seen, Text: "a\tb"}, {Time: seen, Missing: 3}, {Time: seen, Text: evil}}})
		case api.MachinesPath + "/h-1/logs/download":
			_, _ = w.Write([]byte("first\tline\n" + evil + "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testTool(t *testing.T, file string) (*tool, *bytes.Buffer) {
	var out, errOut bytes.Buffer
	tl := newTool()
	tl.out, tl.errOut, tl.file = &out, &errOut, file
	tl.wait = func(ctx context.Context, d time.Duration) error {
		if d < 5*time.Second {
			t.Errorf("polls every %v", d)
		}
		return ctx.Err()
	}
	return tl, &out
}

func runTool(t *testing.T, file string, args ...string) (string, error) {
	t.Helper()
	tl, out := testTool(t, file)
	err := tl.run(t.Context(), flag.NewFlagSet(args[0], flag.ContinueOnError), args[0], args[1:])
	return out.String(), err
}

// loggedIn logs in to a fake service and returns it and the file of logins.
func loggedIn(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	srv := fakeService(t)
	file := filepath.Join(t.TempDir(), "htc-fleet", "logins.json")
	if _, err := runTool(t, file, "machines"); err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Errorf("before logging in: %v", err)
	}
	tl, _ := testTool(t, file)
	var prompt bytes.Buffer
	tl.errOut = &prompt
	if err := tl.run(t.Context(), flag.NewFlagSet("login", flag.ContinueOnError), "login", []string{srv.URL + "/"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt.String(), srv.URL+"/cli?user_code=BCDF-GHJK") {
		t.Errorf("the prompt: %s", prompt.String())
	}
	fi, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("the file's mode is %v", fi.Mode())
	}
	logins, err := fleetclient.Load(file)
	if err != nil || logins.Current != srv.URL || logins.Logins[srv.URL].AccessToken != "tok" {
		t.Fatalf("%+v %v", logins, err)
	}
	return srv, file
}

func TestToolCommands(t *testing.T) {
	_, file := loggedIn(t)
	out, err := runTool(t, file, "machines")
	if err != nil || !strings.Contains(out, "h-1") || !strings.Contains(out, "running") || !strings.Contains(out, "1m ago") {
		t.Errorf("machines: %v\n%s", err, out)
	}
	out, err = runTool(t, file, "status", "-json", "one")
	var m api.MachineDetail
	if err != nil || json.Unmarshal([]byte(out), &m) != nil || m.ID != "h-1" {
		t.Errorf("status -json: %v\n%s", err, out)
	}
	out, err = runTool(t, file, "status", "ONE.example.org")
	if err != nil || !strings.Contains(out, "Joined.") || !strings.Contains(out, "example.org/x") ||
		!strings.Contains(strings.Join(strings.Fields(out), " "), "Held: r 2 because it refuses SETTING FROM allow built-in default") {
		t.Errorf("status: %v\n%s", err, out)
	}
	out, err = runTool(t, file, "logs", "one", "main", "--tail", "2", "-raw")
	if err != nil || !strings.Contains(out, strings.ToValidUTF8(evil, "\ufffd")) {
		t.Errorf("logs -raw: %v\n%q", err, out)
	}
	out, err = runTool(t, file, "logs", "one", "main", "--tail", "2")
	if err != nil || !strings.Contains(out, " a\tb\n") || !strings.Contains(out, "3 lines are missing") {
		t.Errorf("logs: %v\n%q", err, out)
	}
	if _, err := runTool(t, file, "logs", "one", "other"); err == nil || !strings.Contains(err.Error(), "it has: main") {
		t.Errorf("a log it has not: %v", err)
	}
	if _, err := runTool(t, file, "status", "two"); err == nil {
		t.Error("found a machine that is not there")
	}
	for _, args := range [][]string{{"status", "-raw", "one"}, {"machines", "-tail", "3"}, {"status", "one", "-mine"},
		{"logs", "-json", "-raw", "one", "main"}, {"logs", "-json", "-all", "one", "main"}} {
		if out, err := runTool(t, file, args...); err == nil {
			t.Errorf("%v took a flag it does not use:\n%s", args, out)
		}
	}
}

// What machines send reaches the terminal with its control characters
// escaped.
func TestToolEscapes(t *testing.T) {
	_, file := loggedIn(t)
	for _, args := range [][]string{{"status", "one"}, {"logs", "one", "main"}, {"logs", "one", "main", "-all"}, {"status", "-json", "one"},
		{"logs", "-json", "one", "main"}} {
		out, err := runTool(t, file, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if i := strings.IndexFunc(out, func(r rune) bool { return escaped(r) && r != '\n' && r != '\t' }); i >= 0 {
			t.Errorf("%v printed %q", args, out[i:])
		}
		if !utf8.ValidString(out) {
			t.Errorf("%v printed what is not UTF-8: %q", args, out)
		}
		if !strings.Contains(out, "evil") {
			t.Errorf("%v left out the line: %s", args, out)
		}
	}
	out, err := runTool(t, file, "logs", "one", "main", "-all")
	if err != nil || out != "first\tline\n"+`\x1b]52;c;ZXZpbA==\x07\x1b[2J\x9b31m\xffevil\u202e\u2028x\u2029`+"\n" {
		t.Errorf("logs -all: %v %q", err, out)
	}
	// JSON says the same with escapes.
	out, err = runTool(t, file, "status", "-json", "one")
	var m api.MachineDetail
	if err != nil || json.Unmarshal([]byte(out), &m) != nil || m.Components[1].Program != strings.ToValidUTF8(evil, "\ufffd") {
		t.Errorf("status -json: %v %q", err, out)
	}
}

func TestSafeWriter(t *testing.T) {
	var b bytes.Buffer
	w := &safeWriter{w: &b}
	for _, p := range []string{"a\x1b", "[2J\xe2\x80", "\xae\nb\tc", "\x07"} {
		if _, err := w.Write([]byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != `a\x1b[2J\u202e`+"\nb\tc"+`\x07` {
		t.Errorf("%q", got)
	}
}

func TestToolLogins(t *testing.T) {
	srv, file := loggedIn(t)
	logins, err := fleetclient.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	// An expired token is not sent.
	logins.Logins[srv.URL].Expires = time.Now().Add(-time.Second)
	if err := logins.Save(file); err != nil {
		t.Fatal(err)
	}
	if _, err := runTool(t, file, "machines"); err == nil || !strings.Contains(err.Error(), "htc-fleetd login "+srv.URL) {
		t.Errorf("an expired login: %v", err)
	}
	if _, err := runTool(t, file, "logout"); err != nil {
		t.Fatal(err)
	}
	if logins, err := fleetclient.Load(file); err != nil || len(logins.Logins) != 0 || logins.Current != "" {
		t.Errorf("after logout: %+v %v", logins, err)
	}
	// A file that others may read is refused.
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Chmod(file, 0o644); err != nil { //nolint:gosec // on purpose
		t.Fatal(err)
	}
	if _, err := runTool(t, file, "machines"); err == nil || !strings.Contains(err.Error(), "others may read it") {
		t.Errorf("a file others may read: %v", err)
	}
}

func TestSinceTime(t *testing.T) {
	now := time.Date(2026, 1, 2, 15, 4, 5, 0, time.UTC)
	for in, want := range map[string]time.Time{
		"":                     {},
		"2h":                   now.Add(-2 * time.Hour),
		"2026-01-01T00:00:00Z": time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	} {
		if got, err := sinceTime(in, now); err != nil || !got.Equal(want) {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"-2h", "yesterday"} {
		if _, err := sinceTime(in, now); err == nil {
			t.Errorf("%q was taken", in)
		}
	}
}
