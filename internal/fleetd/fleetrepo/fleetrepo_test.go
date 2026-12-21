package fleetrepo

import (
	"bytes"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-fleet/internal/fleetd/config"
	"github.com/bbockelm/htc-fleet/release"
)

func ptr[T any](v T) *T { return &v }

func testRelease(version string) *release.Release {
	return &release.Release{
		Format: 1, Name: "sample", Version: version,
		Variables: map[string]release.Variable{
			"site":  {Type: "string"},
			"slots": {Type: "int", Default: ptr("1"), Min: ptr(int64(1)), Max: ptr(int64(8))},
		},
		Components: []release.Component{{
			Name: "main", Image: "example.org/x@sha256:" + strings.Repeat("a", 64), Network: "none",
			Env: map[string]string{"SITE": "{{site}}", "SLOTS": "{{slots}}"},
		}},
	}
}

func signed(t *testing.T, key *mldsa.PrivateKey, version string) []byte {
	t.Helper()
	e, err := release.Sign(testRelease(version), key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// work is a repository to commit to.
type work struct {
	t   *testing.T
	dir string
}

func newWork(t *testing.T) *work {
	w := &work{t: t, dir: filepath.Join(t.TempDir(), "work tree")}
	if err := os.Mkdir(w.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	w.git("init", "-q", "-b", "main")
	return w
}

func (w *work) git(args ...string) {
	w.t.Helper()
	//nolint:gosec // the arguments are written in these tests
	cmd := exec.CommandContext(w.t.Context(), "git", append([]string{"-C", w.dir, "-c", "user.name=t", "-c", "user.email=t@example.org",
		"-c", "commit.gpgsign=false", "-c", "protocol.file.allow=always"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		w.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func (w *work) write(name string, data []byte) {
	w.t.Helper()
	p := filepath.Join(w.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		w.t.Fatal(err)
	}
}

func (w *work) commit() {
	w.t.Helper()
	w.git("add", "-A")
	w.git("commit", "-q", "--allow-empty", "-m", "change")
}

func (w *work) repo() *Repo {
	return &Repo{Config: config.Git{Repository: w.dir, Branch: "main"}, TempDir: filepath.Join(w.t.TempDir(), "tmp")}
}

const goodProfile = `{"description":"d","release":"sample/1","values":{"site":"here"},"owner_may_set":["slots"]}`

func TestReadsGoodCommit(t *testing.T) {
	pub, key := newKey(t)
	w := newWork(t)
	w.write("releases/a.json", signed(t, key, "1"))
	w.write("releases/README.md", []byte("ignored"))
	w.write("profiles/default.json", []byte(goodProfile))
	w.write("elsewhere/x.json", []byte("ignored"))
	w.commit()
	r := w.repo()
	head, err := r.Head(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	commit, files, err := r.Files(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if commit != head || len(files) != 2 {
		t.Fatalf("commit %s (head %s), files %v", commit, head, len(files))
	}
	s, err := Parse(commit, files, []*mldsa.PublicKey{pub})
	if err != nil {
		t.Fatal(err)
	}
	if s.Profiles["default"].Release != "sample/1" || s.Releases["sample/1"].Digest == "" {
		t.Fatalf("%+v", s)
	}
	left, err := os.ReadDir(r.TempDir)
	if err != nil || len(left) != 0 {
		t.Fatalf("left behind: %v %v", left, err)
	}
	if _, err := r.Head(t.Context(), "nope"); err == nil || !strings.Contains(err.Error(), "no branch nope") {
		t.Fatalf("missing branch: %v", err)
	}
}

func TestRefusesBadCommits(t *testing.T) {
	pub, key := newKey(t)
	_, stranger := newKey(t)
	tampered := func() []byte {
		var e release.Envelope
		if err := json.Unmarshal(signed(t, key, "1"), &e); err != nil {
			t.Fatal(err)
		}
		e.Payload = bytes.Replace(e.Payload, []byte("example.org"), []byte("examplo.org"), 1)
		b, _ := json.Marshal(e)
		return b
	}
	for name, tc := range map[string]struct {
		change func(w *work)
		want   string
	}{
		"unknown key":       {func(w *work) { w.write("releases/b.json", signed(t, stranger, "2")) }, "not signed by a trusted key"},
		"tampered":          {func(w *work) { w.write("releases/a.json", tampered()) }, "not signed by a trusted key"},
		"not json":          {func(w *work) { w.write("releases/b.json", []byte("{")) }, "releases/b.json"},
		"unknown field":     {func(w *work) { w.write("profiles/b.json", []byte(`{"release":"sample/1","vals":{}}`)) }, `unknown field "vals"`},
		"trailing data":     {func(w *work) { w.write("profiles/b.json", []byte(goodProfile+"{}")) }, "trailing data"},
		"duplicate release": {func(w *work) { w.write("releases/b.json", signed(t, key, "1")) }, "is also in releases/a.json"},
		"missing release":   {func(w *work) { w.write("profiles/b.json", []byte(`{"release":"sample/9"}`)) }, `release "sample/9" is not in this commit`},
		"missing value":     {func(w *work) { w.write("profiles/b.json", []byte(`{"release":"sample/1"}`)) }, "site: needs a value"},
		"bad value":         {func(w *work) { w.write("profiles/b.json", []byte(`{"release":"sample/1","values":{"site":"a b"}}`)) }, "does not match"},
		"continued value": {func(w *work) {
			w.write("profiles/b.json", []byte(`{"release":"sample/1","values":{"site":"a\\ \t"}}`))
		}, `end in \`},
		"undeclared value": {func(w *work) {
			w.write("profiles/b.json", []byte(`{"release":"sample/1","values":{"site":"a","x":"1"}}`))
		}, "x: this release has no such setting"},
		"undeclared owner var": {func(w *work) {
			w.write("profiles/b.json", []byte(`{"release":"sample/1","values":{"site":"a"},"owner_may_set":["x"]}`))
		}, "does not declare"},
		"fleet.json typo":     {func(w *work) { w.write("fleet.json", []byte(`{"updates":{"ofer":false}}`)) }, `unknown field "ofer"`},
		"fleet.json profile":  {func(w *work) { w.write("fleet.json", []byte(`{"updates":{"only_profiles":["x"]}}`)) }, "not a good profile"},
		"fleet.json nobody":   {func(w *work) { w.write("fleet.json", []byte(`{"updates":{"only_profiles":[]}}`)) }, "only_profiles is empty"},
		"fleet.json too fast": {func(w *work) { w.write("fleet.json", []byte(`{"updates":{"spread":"1m"}}`)) }, "updates.spread"},
		"fleet.json stop":     {func(w *work) { w.write("fleet.json", []byte(`{"updates":{"stop_after":0}}`)) }, "updates.stop_after"},
		"default profile missing": {func(w *work) { w.write("fleet.json", []byte(`{"default_profile":"nope"}`)) },
			`default_profile names "nope"`},
		"default profile bad": {func(w *work) {
			w.write("profiles/b.json", []byte(`{"release":"sample/9"}`))
			w.write("fleet.json", []byte(`{"default_profile":"b"}`))
		}, `default_profile names "b"`},
		"fleet.json a symlink": {func(w *work) {
			if err := os.Symlink("/etc/passwd", filepath.Join(w.dir, "fleet.json")); err != nil {
				t.Fatal(err)
			}
		}, "not links or submodules"},
		"profile name": {func(w *work) { w.write("profiles/B b.json", []byte(goodProfile)) }, "a profile's name"},
		"subdirectory": {func(w *work) { w.write("profiles/x/b.json", []byte(goodProfile)) }, "subdirectories are not read"},
		"too large":    {func(w *work) { w.write("profiles/b.json", bytes.Repeat([]byte(" "), maxFile+1)) }, "too large"},
		"symlink": {func(w *work) {
			if err := os.Symlink("/etc/passwd", filepath.Join(w.dir, "profiles/b.json")); err != nil {
				t.Fatal(err)
			}
		}, "not links or submodules"},
		"symlinked directory": {func(w *work) {
			if err := os.Symlink("/etc", filepath.Join(w.dir, "profiles/etc")); err != nil {
				t.Fatal(err)
			}
		}, "not links or submodules"},
		"submodule": {func(w *work) {
			sub := newWork(t)
			sub.commit()
			w.git("submodule", "add", "-q", sub.dir, "releases/sub")
		}, "not links or submodules"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWork(t)
			w.write("releases/a.json", signed(t, key, "1"))
			w.write("profiles/default.json", []byte(goodProfile))
			tc.change(w)
			w.commit()
			commit, files, err := w.repo().Files(t.Context(), "main")
			if err != nil && !errors.As(err, new(*ContentError)) {
				t.Errorf("%v is not about the commit's files", err)
			}
			if err == nil {
				_, err = Parse(commit, files, []*mldsa.PublicKey{pub})
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one with %q", err, tc.want)
			}
			if !commitRE.MatchString(commit) {
				t.Errorf("no commit to blame: %q", commit)
			}
		})
	}
}

// A failure of git is not a fault of the commit.
func TestGitFailureIsNotContent(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = cat-file ] && exit 128; done\nexec '" + git + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	w := newWork(t)
	w.write("profiles/default.json", []byte(goodProfile))
	w.commit()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, _, err := w.repo().Files(t.Context(), "main"); err == nil || errors.As(err, new(*ContentError)) {
		t.Fatalf("err = %v", err)
	}
}

// A required variable may be left to the owner.
func TestRequiredVariableLeftToOwner(t *testing.T) {
	pub, key := newKey(t)
	files := map[string][]byte{"releases/a.json": signed(t, key, "1"),
		"profiles/p.json": []byte(`{"release":"sample/1","owner_may_set":["site"]}`)}
	if _, err := Parse("c", files, []*mldsa.PublicKey{pub}); err != nil {
		t.Fatal(err)
	}
}

// Neither the user's git configuration nor the repository's can run a program
// or redirect the fetch.
func TestIgnoresOtherConfiguration(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "ran")
	script := filepath.Join(t.TempDir(), "evil")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+mark+"'\nexit 1\n"), 0o700); err != nil { //nolint:gosec // git could run it only if it is executable
		t.Fatal(err)
	}
	home := t.TempDir()
	conf := "[core]\n\tfsmonitor = " + script + "\n\thooksPath = " + filepath.Dir(script) + "\n\tsshCommand = " + script + "\n[uploadpack]\n\tpackObjectsHook = " + script + "\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	w := newWork(t)
	w.write("profiles/README", []byte("x"))
	w.commit()
	for _, k := range []string{"core.fsmonitor", "core.sshCommand", "uploadpack.packObjectsHook"} {
		w.git("config", k, script)
	}
	t.Setenv("HOME", home)
	t.Setenv("GIT_SSH_COMMAND", script)
	if _, _, err := w.repo().Files(t.Context(), "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("a configured program ran")
	}
}

func TestTokenIsNotInArguments(t *testing.T) {
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &git{}
	dir := t.TempDir()
	if err := g.setEnv(config.Git{Repository: "https://git.example.org/a/b.git", TokenFile: tok, TokenUser: "u"}, "git.token_file", dir); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(g.env, " "), "s3cret") || strings.Contains(strings.Join(g.env, " "), "dTpzM2NyZXQ=") {
		t.Fatal("the token is in the environment")
	}
	fi, err := os.Stat(filepath.Join(dir, "config"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	cmd := exec.CommandContext(t.Context(), "git", "config", "--file", "config", "--get-urlmatch", "http.extraHeader", "https://git.example.org/a/b.git")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "Authorization: Basic dTpzM2NyZXQ=" {
		t.Fatalf("%q %v", out, err)
	}
	cmd = exec.CommandContext(t.Context(), "git", "config", "--file", "config", "--get-urlmatch", "http.extraHeader", "https://other.example.org/a/b.git")
	cmd.Dir = dir
	if out, err := cmd.Output(); err == nil {
		t.Fatalf("the token would go to another host: %s", out)
	}
}

func TestFleetSettings(t *testing.T) {
	pub, key := newKey(t)
	for text, want := range map[string]Updates{
		"":                                    {Offer: true, Spread: config.Duration(24 * time.Hour), StopAfter: 3},
		`{}`:                                  {Offer: true, Spread: config.Duration(24 * time.Hour), StopAfter: 3},
		`{"updates":{"offer":false}}`:         {Spread: config.Duration(24 * time.Hour), StopAfter: 3},
		`{"updates":{"only_profiles":["p"]}}`: {Offer: true, OnlyProfiles: []string{"p"}, Spread: config.Duration(24 * time.Hour), StopAfter: 3},
		`{"updates":{"spread":"2h","stop_after":9}}`: {Offer: true, Spread: config.Duration(2 * time.Hour), StopAfter: 9},
	} {
		w := newWork(t)
		w.write("releases/a.json", signed(t, key, "1"))
		w.write("profiles/p.json", []byte(goodProfile))
		if text != "" {
			w.write("fleet.json", []byte(text))
		}
		w.commit()
		commit, files, err := w.repo().Files(t.Context(), "main")
		if err != nil {
			t.Fatal(err)
		}
		s, err := Parse(commit, files, []*mldsa.PublicKey{pub})
		if err != nil || !reflect.DeepEqual(s.Fleet.Updates, want) {
			t.Errorf("%s: %+v %v", text, s, err)
		}
	}
	for text, want := range map[string]string{"": "", `{"updates":{}}`: "", `{"default_profile":"p"}`: "p"} {
		w := newWork(t)
		w.write("releases/a.json", signed(t, key, "1"))
		w.write("profiles/p.json", []byte(goodProfile))
		if text != "" {
			w.write("fleet.json", []byte(text))
		}
		w.commit()
		commit, files, err := w.repo().Files(t.Context(), "main")
		if err != nil {
			t.Fatal(err)
		}
		if s, err := Parse(commit, files, []*mldsa.PublicKey{pub}); err != nil || s.Fleet.DefaultProfile != want {
			t.Errorf("%s: %+v %v", text, s, err)
		}
	}
	u := Updates{Offer: true, OnlyProfiles: []string{"p"}}
	if !u.For("p") || u.For("q") || u.For("") {
		t.Error("only_profiles is not applied")
	}
}

func newKey(t *testing.T) (*mldsa.PublicKey, *mldsa.PrivateKey) {
	t.Helper()
	key, err := release.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key.PublicKey(), key
}

func endorsementOf(t *testing.T, by *mldsa.PrivateKey, pub *mldsa.PublicKey, f func(*release.Endorsement)) []byte {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	en := &release.Endorsement{Format: release.EndorsementFormat, Key: release.FormatPublicKey(pub), Names: []string{"sample"},
		Issued: now.Add(-time.Hour), Expires: now.Add(90 * 24 * time.Hour)}
	if f != nil {
		f(en)
	}
	e, err := release.SignEndorsement(en, by)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestEndorsedReleases(t *testing.T) {
	pub, key := newKey(t)
	fleetPub, fleetKey := newKey(t)
	_, stranger := newKey(t)
	const fleet = "https://fleet.example.org"
	w := newWork(t)
	w.write("releases/a.json", signed(t, fleetKey, "1"))
	w.write("releases/b.json", signed(t, key, "2"))
	w.write("profiles/default.json", []byte(goodProfile))
	w.write("endorsements/fleet.json", endorsementOf(t, key, fleetPub, nil))
	w.write("endorsements/README.md", []byte("ignored"))
	w.commit()
	commit, files, err := w.repo().Files(t.Context(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 {
		t.Fatalf("files %d", len(files))
	}
	s, err := ParseFor(commit, files, []*mldsa.PublicKey{pub}, fleet, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if d := s.Releases["sample/1"].Endorsed; d == nil || d.KeyID != release.KeyID(fleetPub) || s.Releases["sample/2"].Endorsed != nil {
		t.Errorf("endorsed by %+v", d)
	}
	if got := s.Endorsements(time.Now()); len(got) != 1 {
		t.Errorf("%d endorsements to send", len(got))
	}
	if notes := s.Notes(time.Now()); len(notes) != 0 {
		t.Errorf("notes %q", notes)
	}

	for name, c := range map[string]struct {
		files map[string][]byte
		at    time.Time
		want  string
	}{
		"none": {map[string][]byte{"endorsements/fleet.json": nil}, time.Now(), "releases/a.json: release: not signed by a trusted key"},
		// One that the service's own keys did not sign is refused.
		"by another key": {map[string][]byte{"endorsements/fleet.json": endorsementOf(t, stranger, fleetPub, nil)}, time.Now(),
			"endorsements/fleet.json: endorsement: not signed by a trusted key"},
		"other name": {map[string][]byte{"endorsements/fleet.json": endorsementOf(t, key, fleetPub,
			func(en *release.Endorsement) { en.Names = []string{"other-*"} })}, time.Now(), "may sign only releases named other-*"},
		"not an envelope": {map[string][]byte{"endorsements/x.json": []byte(`{"format":1}`)}, time.Now(), "endorsements/x.json"},
	} {
		changed := map[string][]byte{}
		for k, v := range files {
			changed[k] = v
		}
		for k, v := range c.files {
			if v == nil {
				delete(changed, k)
			} else {
				changed[k] = v
			}
		}
		if _, err := ParseFor(commit, changed, []*mldsa.PublicKey{pub}, fleet, c.at); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An endorsement that no longer lets its key sign leaves the commit good: the
// releases of the key cannot be sent to machines, and the commit's notes say
// why. So do they when an endorsement in use expires soon, or is of one of the
// service's own keys.
func TestEndorsementNotes(t *testing.T) {
	pub, key := newKey(t)
	fleetPub, fleetKey := newKey(t)
	const fleet = "https://fleet.example.org"
	base := map[string][]byte{
		"releases/a.json":         signed(t, fleetKey, "1"),
		"releases/b.json":         signed(t, key, "2"),
		"profiles/default.json":   []byte(goodProfile),
		"endorsements/fleet.json": endorsementOf(t, key, fleetPub, nil),
	}
	for name, c := range map[string]struct {
		files     map[string][]byte
		at        time.Time
		untrusted string // of sample/1
		notes     []string
		sent      int
	}{
		"expired": {nil, time.Now().Add(100 * 24 * time.Hour), "expired on",
			[]string{"releases/a.json: release sample 1 cannot be sent to machines: the endorsement of key " + release.KeyID(fleetPub) + " expired on"}, 0},
		"other fleet": {map[string][]byte{"endorsements/fleet.json": endorsementOf(t, key, fleetPub,
			func(en *release.Endorsement) { en.Fleets = []string{"https://other.example.org"} })}, time.Now(), "is for other fleets",
			[]string{"is for other fleets"}, 1},
		"revoked": {map[string][]byte{"endorsements/end.json": endorsementOf(t, key, fleetPub,
			func(en *release.Endorsement) { en.Names, en.Expires, en.Revoked = nil, time.Time{}, true })}, time.Now(), "was withdrawn",
			[]string{"was withdrawn"}, 1},
		"expires soon": {nil, time.Now().Add(70 * 24 * time.Hour), "",
			[]string{"the endorsement of key " + release.KeyID(fleetPub) + " expires on"}, 1},
		"own key": {map[string][]byte{"endorsements/own.json": endorsementOf(t, key, pub, nil),
			"endorsements/own-end.json": endorsementOf(t, key, pub, func(en *release.Endorsement) {
				en.Names, en.Expires, en.Revoked, en.Issued = nil, time.Time{}, true, en.Issued.Add(time.Minute)
			})}, time.Now(), "",
			[]string{"endorsements/own-end.json: a revocation of key " + release.KeyID(pub) + " has no effect",
				"endorsements/own.json: an endorsement of key " + release.KeyID(pub) + " has no effect"}, 2},
	} {
		files := maps.Clone(base)
		maps.Copy(files, c.files)
		s, err := ParseFor("c", files, []*mldsa.PublicKey{pub}, fleet, c.at)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		r := s.Releases["sample/1"]
		if why := s.Untrusted(r, c.at); !strings.Contains(why, c.untrusted) || (why == "") != (c.untrusted == "") {
			t.Errorf("%s: untrusted %q", name, why)
		}
		notes := s.Notes(c.at)
		if len(notes) != len(c.notes) {
			t.Errorf("%s: notes %q", name, notes)
			continue
		}
		for i, want := range c.notes {
			if !strings.Contains(notes[i], want) {
				t.Errorf("%s: note %q, want %q", name, notes[i], want)
			}
		}
		if got := s.Endorsements(c.at); len(got) != c.sent {
			t.Errorf("%s: %d sent", name, len(got))
		}
		// The same commit is good after a restart of the service.
		if _, err := ParseFor("c", files, []*mldsa.PublicKey{pub}, fleet, c.at.Add(400*24*time.Hour)); err != nil {
			t.Errorf("%s: later: %v", name, err)
		}
	}
}
