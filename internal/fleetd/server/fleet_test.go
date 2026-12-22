package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bbockelm/htc-fleet/api"
	"github.com/bbockelm/htc-fleet/internal/fleetd/store"
	"github.com/bbockelm/htc-fleet/internal/fleetd/testhost"
	"github.com/bbockelm/htc-fleet/release"
)

func encodeKey(h *testhost.Host) string { return release.FormatPublicKey(h.Public()) }

func (b *browser) set(status int, id string, changes map[string]any) {
	b.f.t.Helper()
	b.expect(status, "POST", "/machines/"+id+"/values", map[string]any{"changes": changes}, nil)
}

func TestValuePrecedence(t *testing.T) {
	f := newFleet(t)
	olive, stan := f.owner(), f.staff()
	h := f.joined(olive, "one")
	id := h.Token.HostID
	config := func(want string) {
		t.Helper()
		d := f.desired(h)
		r, err := release.Open(d.Release, f.srv.cfg.Keys())
		if err != nil {
			t.Fatal(err)
		}
		full, err := r.Render(d.Values)
		if err != nil {
			t.Fatal(err)
		}
		if got := full.Components[0].Files[0].Template; got != want+"\n" {
			t.Errorf("config = %q, want %q", got, want)
		}
		if m := stan.machine(id); m.Rendered[0].Files[0].Text != want+"\n" {
			t.Errorf("the preview differs: %q", m.Rendered[0].Files[0].Text)
		}
	}
	config("A=a1 B=1 C=true") // a from the profile, the others from the release
	olive.set(200, id, map[string]any{"b": "4"})
	stan.set(200, id, map[string]any{"a": "staff", "c": "false"})
	config("A=staff B=4 C=false")

	olive.set(403, id, map[string]any{"a": "mine"})
	olive.set(403, id, map[string]any{"b": "5", "c": "true"})
	olive.set(403, id, map[string]any{"a": nil}) // staff set it
	for _, v := range olive.machine(id).Settings {
		if v.Name == "a" && v.Removable {
			t.Error("the owner may remove a value staff set")
		}
	}
	olive.set(422, id, map[string]any{"b": "10"})
	olive.set(422, id, map[string]any{"b": "x"})
	olive.set(422, id, map[string]any{})
	stan.set(422, id, map[string]any{"nope": "1"})
	stan.set(422, id, map[string]any{"a": "two\nlines"})
	config("A=staff B=4 C=false")
	stan.set(200, id, map[string]any{"a": nil, "b": nil, "c": nil})
	config("A=a1 B=1 C=true")

	other := f.joined(olive, "two")
	if d := f.desired(other); d.Generation != f.desired(h).Generation {
		t.Error("two hosts with the same assignment have different generations")
	}
}

// A value that an owner set stops counting when the profile takes the
// variable back, and the owner can remove it.
func TestOwnerValueAfterProfileChange(t *testing.T) {
	f := newFleet(t)
	olive, stan := f.owner(), f.staff()
	h := f.joined(olive, "one")
	id := h.Token.HostID
	olive.set(200, id, map[string]any{"b": "4"})
	stan.post("/machines/"+id+"/profile", map[string]any{"profile": "other", "remove": []string{}})
	if d := f.desired(h); d.Values["b"] != "" || d.Values["a"] != "a2" {
		t.Errorf("values = %v", d.Values)
	}
	var b webSetting
	for _, v := range olive.machine(id).Settings {
		if v.Name == "b" {
			b = v
		}
	}
	if b.Unused == "" {
		t.Error("the page does not say that the value has no effect")
	}
	if b.Editable || !b.Removable {
		t.Errorf("the owner may not remove their value: %+v", b)
	}
	olive.set(403, id, map[string]any{"b": "5"})
	olive.set(200, id, map[string]any{"b": nil})
}

func TestProfileChange(t *testing.T) {
	f := newFleet(t)
	f.commit(map[string]any{"releases/narrow.json": narrow(), "profiles/narrow.json": profile{"release": "r/narrow"},
		"releases/needy.json": needy(), "profiles/needy.json": profile{"release": "r/needy", "owner_may_set": []string{"site"}}})
	f.srv.Sync(t.Context())
	olive, stan := f.owner(), f.staff()
	h := f.joined(olive, "one")
	id := h.Token.HostID
	stan.set(200, id, map[string]any{"b": "5", "c": "false"})
	old := f.desired(h)

	var p webProfileChange
	stan.get("/machines/"+id+"/profile?profile=narrow", &p)
	if len(p.Problems) != 2 || p.To != "r narrow" {
		t.Errorf("preview = %+v", p)
	}
	stan.expect(404, "GET", "/machines/"+id+"/profile?profile=nope", nil, nil)
	stan.expect(422, "POST", "/machines/"+id+"/profile", map[string]any{"profile": "narrow"}, nil)
	stan.expect(422, "POST", "/machines/"+id+"/profile", map[string]any{"profile": "narrow", "remove": []string{"b"}}, nil)
	if f.desired(h).Generation != old.Generation {
		t.Fatal("a refused change had an effect")
	}
	stan.post("/machines/"+id+"/profile", map[string]any{"profile": "narrow", "remove": []string{"b", "c"}})
	narrowed := f.desired(h)
	if narrowed.Generation == old.Generation {
		t.Fatal("the change had no effect")
	}

	// A profile that needs a value from the owner: the host keeps what it had.
	stan.get("/machines/"+id+"/profile?profile=needy", &p)
	if len(p.Waiting) != 1 || len(p.Problems) != 0 {
		t.Errorf("preview = %+v", p)
	}
	stan.post("/machines/"+id+"/profile", map[string]any{"profile": "needy"})
	if f.desired(h).Generation != narrowed.Generation {
		t.Error("the host was sent a release that lacks a value")
	}
	if m := olive.machine(id); m.State.Key != "attention" || !strings.Contains(m.State.Text, "site: needs a value") {
		t.Errorf("state = %+v", m.State)
	}
	olive.set(200, id, map[string]any{"site": "west"})
	if d := f.desired(h); d.Values["site"] != "west" {
		t.Errorf("desired = %+v", d)
	}
	stan.post("/machines/"+id+"/profile", map[string]any{"profile": ""})
	if d := f.desired(h); d.Release != nil {
		t.Errorf("without a profile: %+v", d)
	}
}

// A host whose own values do not fit a new commit keeps what it has.
func TestCommitThatBreaksOverrides(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	ok, broken := f.joined(stan, "ok"), f.joined(stan, "broken")
	stan.set(200, broken.Token.HostID, map[string]any{"b": "5"})
	before := f.desired(broken)
	f.git("checkout", "-q", "-b", "try")
	f.commit(map[string]any{"releases/narrow.json": narrow(), "profiles/default.json": profile{"release": "r/narrow", "values": profile{"a": "n"}}})
	var out struct{ Changed, Held []webImpact }
	stan.expect(200, "POST", "/configuration/preview", map[string]any{"branch": "try"}, &out)
	if len(out.Changed) != 1 || out.Changed[0].ID != ok.Token.HostID || len(out.Held) != 1 || out.Held[0].ID != broken.Token.HostID ||
		!strings.HasPrefix(out.Held[0].Problem, "b: ") {
		t.Errorf("preview = %+v", out)
	}
	stan.expect(422, "POST", "/configuration/preview", map[string]any{"branch": "--upload-pack=x"}, nil)
	f.git("checkout", "-q", "main")
	f.git("merge", "-q", "try")
	f.srv.Sync(t.Context())
	if d := f.desired(ok); d.Values["a"] != "n" {
		t.Errorf("desired = %+v", d)
	}
	if got := f.desired(broken); got.Generation != before.Generation || got.Release.Digest() != before.Release.Digest() {
		t.Error("the host with a broken value was changed")
	}
	var c struct{ Held []webImpact }
	stan.get("/configuration", &c)
	if len(c.Held) != 1 {
		t.Errorf("held = %+v", c.Held)
	}
	// Suspending reaches it all the same.
	stan.post("/machines/"+broken.Token.HostID+"/suspended", map[string]any{"suspended": true})
	if !f.desired(broken).Suspended {
		t.Error("not suspended")
	}
	stan.set(200, broken.Token.HostID, map[string]any{"b": "2"})
	if d := f.desired(broken); d.Values["a"] != "n" || d.Values["b"] != "2" {
		t.Errorf("after the repair: %+v", d)
	}
}

func TestBadCommit(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	h := f.joined(stan, "one")
	before := f.desired(h)
	var c struct {
		Commit string
		Bad    string `json:"refused_commit"`
		Why    string `json:"refused_reason"`
		Failed string `json:"check_error"`
	}
	stan.get("/configuration", &c)
	good := c.Commit
	bad := f.commit(map[string]any{"profiles/default.json": profile{"release": "r/1", "values": profile{"a": "changed"}},
		"profiles/zzz.json": profile{"release": "r/404"}})
	check := func() {
		t.Helper()
		stan.get("/configuration", &c)
		if c.Commit != good || c.Bad != bad || !strings.Contains(c.Why, "zzz.json") {
			t.Errorf("configuration = %+v", c)
		}
		if d := f.desired(h); d.Generation != before.Generation {
			t.Error("part of a bad commit was used")
		}
	}
	f.srv.Sync(t.Context())
	check()
	f.stop()
	f.start()
	check()
	if log := f.audit(store.AuditFilter{Events: []string{"fleet.configuration.refused"}}); len(log) != 1 {
		t.Errorf("%d refusals in the log", len(log))
	}
	f.commit(map[string]any{"profiles/zzz.json": nil})
	stan.post("/configuration/check", map[string]any{})
	c.Bad, c.Why = "", ""
	stan.get("/configuration", &c)
	if c.Bad != "" || c.Commit == good {
		t.Errorf("after the repair: %+v", c)
	}
	if d := f.desired(h); d.Values["a"] != "changed" {
		t.Errorf("desired = %+v", d)
	}
	// The repository goes away: nothing changes but the note.
	if err := os.Rename(f.repo, f.repo+"-gone"); err != nil {
		t.Fatal(err)
	}
	f.srv.Sync(t.Context())
	stan.get("/configuration", &c)
	if c.Failed == "" || f.desired(h).Values["a"] != "changed" {
		t.Errorf("without a repository: %+v", c)
	}
	f.stop()
	f.start()
	if f.desired(h).Values["a"] != "changed" {
		t.Error("the configuration did not survive a restart without the repository")
	}
}

// A new machine gets the default_profile of fleet.json; without one, that
// of the configuration file. A commit that names a profile it lacks is
// refused.
func TestDefaultProfile(t *testing.T) {
	f := newFleet(t, func(f *fleet) { f.cfg.DefaultProfile = "other" })
	stan := f.staff()
	var c struct {
		Default string `json:"default_profile"`
		Bad     string `json:"refused_commit"`
	}
	stan.get("/configuration", &c)
	if p := mustHost(f, f.joined(stan, "one")).Profile; p != "default" || c.Default != "default" {
		t.Errorf("with fleet.json: %q, page %q", p, c.Default)
	}
	bad := f.commit(map[string]any{"fleet.json": profile{"default_profile": "nope"}})
	f.srv.Sync(t.Context())
	stan.get("/configuration", &c)
	if c.Bad != bad || c.Default != "default" {
		t.Errorf("a missing profile: %+v", c)
	}
	f.commit(map[string]any{"fleet.json": profile{"updates": profile{"spread": "2h"}}})
	f.srv.Sync(t.Context())
	c.Bad = ""
	stan.get("/configuration", &c)
	if p := mustHost(f, f.joined(stan, "two")).Profile; p != "other" || c.Default != "other" || c.Bad != "" {
		t.Errorf("from the configuration file: %q, page %+v", p, c)
	}
	// The configuration file's must be a profile of the commit in force.
	f.stop()
	f.cfg.DefaultProfile = "gone"
	f.start()
	stan.get("/configuration", &c)
	if p := mustHost(f, f.joined(stan, "three")).Profile; p != "" || c.Default != "" {
		t.Errorf("with one that is not there: %q, page %q", p, c.Default)
	}
}

// The preview of a branch marks the default profile of that branch.
func TestPreviewDefaultProfile(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	f.git("checkout", "-q", "-b", "try")
	f.commit(map[string]any{"fleet.json": profile{"default_profile": "other"}})
	f.git("checkout", "-q", "main")
	var out struct {
		Profiles []webProfile
		Refused  string `json:"refused_reason"`
	}
	stan.expect(200, "POST", "/configuration/preview", map[string]any{"branch": "try"}, &out)
	defaults := []string{}
	for _, p := range out.Profiles {
		if p.Default {
			defaults = append(defaults, p.Name)
		}
	}
	if out.Refused != "" || !slices.Equal(defaults, []string{"other"}) {
		t.Errorf("preview: %+v", out)
	}
	var c struct {
		Default string `json:"default_profile"`
	}
	stan.get("/configuration", &c)
	if c.Default != "default" {
		t.Errorf("the preview changed the default: %q", c.Default)
	}
}

// failingGit puts a git first in PATH that fails at command while the file
// whose name it returns exists.
func failingGit(t *testing.T, command string) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	flag := filepath.Join(dir, "fail")
	script := fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do\n\tif [ \"$a\" = %s ] && [ -e '%s' ]; then echo 'fatal: try again' >&2; exit 128; fi\ndone\nexec '%s' \"$@\"\n",
		command, flag, git)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return flag
}

// A good commit that could not be read once is read at the next check.
func TestCommitReadFailsOnce(t *testing.T) {
	fail := failingGit(t, "cat-file")
	f := newFleet(t)
	stan := f.staff()
	h := f.joined(stan, "one")
	type check struct {
		Bad    string `json:"refused_commit"`
		Failed string `json:"check_error"`
	}
	f.commit(map[string]any{"profiles/default.json": profile{"release": "r/1", "values": profile{"a": "changed"}}})
	if err := os.WriteFile(fail, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.srv.Sync(t.Context())
	var c check
	stan.get("/configuration", &c)
	if c.Bad != "" || !strings.Contains(c.Failed, "try again") || f.desired(h).Values["a"] == "changed" {
		t.Errorf("while git fails: %+v", c)
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	f.srv.Sync(t.Context())
	c = check{}
	stan.get("/configuration", &c)
	if c.Bad != "" || c.Failed != "" || f.desired(h).Values["a"] != "changed" {
		t.Errorf("after git works again: %+v", c)
	}
}

// A release whose key is no longer trusted is not sent, even from the
// database.
func TestKeyNoLongerTrusted(t *testing.T) {
	f := newFleet(t)
	h := f.joined(f.owner(), "one")
	f.stop()
	f.cfg.ReleaseKeys = []string{encodeKey(testhost.New("", ""))}
	f.start()
	_, err := h.Desired(t.Context(), "", 0)
	wantCode(t, err, 503, errUnavailableNow)
}

func TestNoConfigurationYet(t *testing.T) {
	f := newFleet(t, func(f *fleet) { f.commit(map[string]any{"profiles/bad.json": "{"}) })
	olive := f.owner()
	h := f.joined(olive, "one")
	_, err := h.Desired(t.Context(), "", 0)
	wantCode(t, err, 503, errUnavailableNow)
	if m := olive.machine(h.Token.HostID); m.State.Key != "unknown" {
		t.Errorf("state = %+v", m.State)
	}
	olive.set(503, h.Token.HostID, map[string]any{"b": "2"})
}

// The generation must change with every field of Desired, also with one that
// is added later.
func TestGenerationCoversEverything(t *testing.T) {
	typ := reflect.TypeFor[api.Desired]()
	seen := map[string]string{}
	for i := range typ.NumField() {
		d := &api.Desired{}
		v := reflect.ValueOf(d).Elem().Field(i)
		switch x := v.Addr().Interface().(type) {
		case *string:
			*x = "x"
		case **release.Envelope:
			*x = &release.Envelope{Payload: []byte("1")}
		case *[]*release.Envelope:
			*x = []*release.Envelope{{Payload: []byte("1")}}
		case *map[string]string:
			*x = map[string]string{"a": "b"}
		case *[]string:
			*x = []string{"a"}
		case *bool:
			*x = true
		default:
			t.Fatalf("%s has a type this test does not know", typ.Field(i).Name)
		}
		if other, ok := seen[Generation(d)]; ok {
			t.Errorf("%s and %s give the same generation", typ.Field(i).Name, other)
		}
		seen[Generation(d)] = typ.Field(i).Name
	}
	if len(seen) != typ.NumField() || seen[Generation(&api.Desired{})] != "Generation" {
		t.Errorf("%v", seen)
	}
}

type answered struct {
	StatusCode int
	Header     http.Header
	Length     int64
}

// lockedBuffer collects a log.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fetch asks for a download as a machine would, naming another host.
func fetch(t *testing.T, f *fleet, method, path, etag string) (answered, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, f.url+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "evil.example.org"
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := f.client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return answered{resp.StatusCode, resp.Header, resp.ContentLength}, string(b)
}

func TestDownloads(t *testing.T) {
	none := newFleet(t)
	for _, p := range []string{"/install.sh", "/download/SHA256SUMS", "/download/htc-zygote-linux-arm64"} {
		if resp, body := fetch(t, none, "GET", p, ""); resp.StatusCode != 404 || !strings.Contains(body, "without builds") {
			t.Errorf("%s: %d %s", p, resp.StatusCode, body)
		}
	}
	f := newFleet(t, func(f *fleet) {
		f.cfg.ZygoteDir = t.TempDir()
		if err := os.WriteFile(filepath.Join(f.cfg.ZygoteDir, "htc-zygote-linux-arm64"), []byte("arm build"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.opts.Installer = func(p InstallerParams) ([]byte, error) { return json.Marshal(p) }
	})
	resp, body := fetch(t, f, "GET", "/download/htc-zygote-linux-arm64", "")
	etag := resp.Header.Get("ETag")
	if resp.StatusCode != 200 || body != "arm build" || len(etag) != 66 || !strings.HasPrefix(resp.Header.Get("Cache-Control"), "public") {
		t.Errorf("%d %q %v", resp.StatusCode, body, resp.Header)
	}
	if resp, body := fetch(t, f, "HEAD", "/download/htc-zygote-linux-arm64", ""); resp.StatusCode != 200 || body != "" || resp.Length != 9 {
		t.Errorf("HEAD: %d %q", resp.StatusCode, body)
	}
	if resp, _ := fetch(t, f, "GET", "/download/htc-zygote-linux-arm64", etag); resp.StatusCode != 304 {
		t.Errorf("with its ETag: %d", resp.StatusCode)
	}
	digest := strings.Trim(etag, `"`)
	if want := sha256.Sum256([]byte("arm build")); digest != hex.EncodeToString(want[:]) {
		t.Errorf("digest = %s", digest)
	}
	if _, body := fetch(t, f, "GET", "/download/SHA256SUMS", ""); body != digest+"  htc-zygote-linux-arm64\n" {
		t.Errorf("SHA256SUMS = %q", body)
	}
	for _, p := range []string{"/download/htc-zygote-linux-amd64", "/download/update.json", "/download/..%2fsecret"} {
		if resp, _ := fetch(t, f, "GET", p, ""); resp.StatusCode != 404 {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
	}
	for _, p := range []string{"/install.sh", "/download/SHA256SUMS"} {
		if resp, _ := fetch(t, f, "POST", p, ""); resp.StatusCode != 405 {
			t.Errorf("POST %s: %d", p, resp.StatusCode)
		}
	}
	_, script := fetch(t, f, "GET", "/install.sh", "")
	var p InstallerParams
	if err := json.Unmarshal([]byte(script), &p); err != nil || p.ServiceURL != f.url || len(p.ReleaseKeys) != 1 ||
		p.Builds["arm64"] != (InstallerBuild{f.url + "/download/htc-zygote-linux-arm64", digest}) {
		t.Errorf("%v %+v", err, p)
	}
	var s webSessionInfo
	f.owner().get("/session", &s)
	if s.Install != "curl -fsSL "+f.url+"/install.sh | sh" || len(s.Arches) != 1 {
		t.Errorf("session = %+v", s)
	}
}

// packageNames are the packages that packageFleet offers.
var packageNames = []string{"htc-zygote_1.2.3-1_amd64.deb", "htc-zygote_1.2.3-1_arm64.deb", "htc-zygote-1.2.3-1.x86_64.rpm", "htc-zygote-1.2.3-1.aarch64.rpm"}

// packageFleet is a service with builds of v1.2.3 and their packages, a
// package of an older version, and a file that is not a package. It trusts
// two keys.
func packageFleet(t *testing.T, change ...func(*fleet)) (f *fleet, dir string, logs *lockedBuffer) {
	t.Helper()
	names := packageNames
	logs = &lockedBuffer{}
	other, _ := newKey(t)
	f = newFleet(t, func(f *fleet) {
		f.opts.Logger = slog.New(slog.NewTextHandler(logs, nil))
		f.cfg.ReleaseKeys = append(f.cfg.ReleaseKeys, release.FormatPublicKey(other))
		f.cfg.ZygoteDir = t.TempDir()
		f.putUpdate("v1.2.3", f.key)
		dir = filepath.Join(f.cfg.ZygoteDir, "packages")
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		// Left from an earlier version, so not offered.
		if err := os.WriteFile(filepath.Join(dir, "htc-zygote_1.2.2-1_amd64.deb"), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("package "+name), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(f.cfg.ZygoteDir, "secret"), []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.opts.Installer = func(p InstallerParams) ([]byte, error) { return json.Marshal(p) }
		for _, c := range change {
			c(f)
		}
	})
	return f, dir, logs
}

func packageDigest(name string) string {
	s := sha256.Sum256([]byte("package " + name))
	return hex.EncodeToString(s[:])
}

func TestDownloadPackages(t *testing.T) {
	names := packageNames
	f, _, _ := packageFleet(t)
	digest := packageDigest
	types := map[string]string{".deb": "application/vnd.debian.binary-package", ".rpm": "application/x-rpm"}
	for _, name := range names {
		resp, body := fetch(t, f, "GET", "/download/packages/"+name, "")
		if resp.StatusCode != 200 || body != "package "+name || resp.Header.Get("Content-Type") != types[filepath.Ext(name)] ||
			resp.Header.Get("ETag") != `"`+digest(name)+`"` || !strings.Contains(resp.Header.Get("Content-Disposition"), name) {
			t.Errorf("%s: %d %q %v", name, resp.StatusCode, body, resp.Header)
		}
		if resp, body := fetch(t, f, "HEAD", "/download/packages/"+name, ""); resp.StatusCode != 200 || body != "" {
			t.Errorf("HEAD %s: %d", name, resp.StatusCode)
		}
	}
	_, sums := fetch(t, f, "GET", "/download/packages/SHA256SUMS", "")
	want := ""
	for _, name := range names {
		want += digest(name) + "  " + name + "\n"
	}
	if sums != want {
		t.Errorf("SHA256SUMS = %q, want %q", sums, want)
	}
	// Only the files that are packages are served, and nothing outside.
	for _, p := range []string{"/download/packages/secret", "/download/packages/..%2fsecret", "/download/packages/../secret",
		"/download/packages/%2e%2e/secret", "/download/packages/htc-zygote-linux-arm64", "/download/packages/htc-zygote_1.2.3-1_i386.deb",
		"/download/htc-zygote_1.2.3-1_amd64.deb", "/download/packages/x/htc-zygote_1.2.3-1_amd64.deb"} {
		if resp, body := fetch(t, f, "GET", p, ""); resp.StatusCode == 200 || strings.Contains(body, "secret") {
			t.Errorf("%s: %d %q", p, resp.StatusCode, body)
		}
	}
	if resp, body := fetch(t, f, "GET", "/download/packages/nothing.deb", ""); resp.StatusCode != 404 || !strings.Contains(body, names[2]) {
		t.Errorf("a missing package: %d %q", resp.StatusCode, body)
	}
	if resp, _ := fetch(t, f, "POST", "/download/packages/"+names[0], ""); resp.StatusCode != 405 {
		t.Errorf("POST: %d", resp.StatusCode)
	}

}

// A package of another version, or a link, is not served. Each problem is
// logged once, however often the packages are read.
func TestDownloadPackagesRefused(t *testing.T) {
	names := packageNames
	f, dir, logs := packageFleet(t)
	if resp, _ := fetch(t, f, "GET", "/download/packages/htc-zygote_1.2.2-1_amd64.deb", ""); resp.StatusCode != 404 {
		t.Errorf("the old package: %d", resp.StatusCode)
	}

	for range 3 {
		var s webSessionInfo
		f.owner().get("/session", &s)
	}
	// The old package was found on every request, and logged once.
	if n := strings.Count(logs.String(), "htc-zygote_1.2.2-1_amd64.deb is not offered"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, logs.String())
	}
	// A symbolic link is not followed.
	if err := os.WriteFile(filepath.Join(f.cfg.ZygoteDir, "elsewhere"), []byte("package "+names[3]), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, names[3])); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(f.cfg.ZygoteDir, "elsewhere"), filepath.Join(dir, names[3])); err != nil {
		t.Fatal(err)
	}
	if resp, body := fetch(t, f, "GET", "/download/packages/"+names[3], ""); resp.StatusCode != 404 {
		t.Errorf("a link: %d %q", resp.StatusCode, body)
	}
	if err := os.Remove(filepath.Join(dir, names[3])); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, names[3]), []byte("package "+names[3]), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPackagesInTheSession(t *testing.T) {
	names := packageNames
	f, dir, _ := packageFleet(t)
	digest := packageDigest
	var s webSessionInfo
	f.owner().get("/session", &s)
	if s.Service != f.url || len(s.Packages) != 4 {
		t.Fatalf("session = %+v", s)
	}
	// The keys are the service's, which the package does not know.
	if want := f.cfg.ReleaseKeys; !slices.Equal(s.ReleaseKeys, want) || len(want) != 2 {
		t.Errorf("release keys %v, want %v", s.ReleaseKeys, want)
	}
	if p := s.Packages[2]; p != (webPackage{Name: names[2], Format: "rpm", Arch: "amd64", Version: "1.2.3-1", SHA256: digest(names[2]),
		URL: f.url + "/download/packages/" + names[2]}) {
		t.Errorf("%+v", p)
	}

	// The packages may go; then none are offered.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if resp, body := fetch(t, f, "GET", "/download/packages/"+names[0], ""); resp.StatusCode != 404 || !strings.Contains(body, "no packages") {
		t.Errorf("without packages: %d %q", resp.StatusCode, body)
	}
	var after webSessionInfo
	if f.owner().get("/session", &after); len(after.Packages) != 0 || after.Install == "" {
		t.Errorf("session = %+v", after)
	}
}

// A service without builds offers no packages either.
func TestNoPackagesWithoutBuilds(t *testing.T) {
	f := newFleet(t)
	if resp, body := fetch(t, f, "GET", "/download/packages/SHA256SUMS", ""); resp.StatusCode != 404 || !strings.Contains(body, "no packages") {
		t.Errorf("%d %q", resp.StatusCode, body)
	}
	var s webSessionInfo
	if f.owner().get("/session", &s); len(s.Packages) != 0 || s.Service != f.url {
		t.Errorf("session = %+v", s)
	}
}

// An installer that does not take the settings is not offered, but the builds
// are.
func TestNoInstallScript(t *testing.T) {
	f := newFleet(t, func(f *fleet) {
		f.cfg.ZygoteDir = t.TempDir()
		if err := os.WriteFile(filepath.Join(f.cfg.ZygoteDir, "htc-zygote-linux-arm64"), []byte("arm build"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.opts.Installer = func(InstallerParams) ([]byte, error) { return nil, errors.New("no") }
	})
	stan := f.staff()
	if status, body := stan.request("GET", "/install.sh", nil); status != 404 || !strings.Contains(body, "settings: no") {
		t.Errorf("/install.sh: %d %s", status, body)
	}
	if status, _ := stan.request("GET", "/download/htc-zygote-linux-arm64", nil); status != 200 {
		t.Errorf("the build: %d", status)
	}
	var s webSessionInfo
	if stan.get("/session", &s); s.Install != "" {
		t.Errorf("it is offered: %+v", s)
	}
}

// A repository may move its profiles and fleet.json to HTCondor's
// configuration language one file at a time, and the machines' values stay
// the same.
func TestConfRepository(t *testing.T) {
	f := newFleet(t)
	stan := f.staff()
	h := f.joined(stan, "one")
	var c struct {
		Default  string       `json:"default_profile"`
		Bad      string       `json:"refused_commit"`
		Profiles []webProfile `json:"profiles"`
	}
	f.commit(map[string]any{
		"profiles/default.json": nil,
		"profiles/default.conf": "FLEET_RELEASE = r/1\nFLEET_DESCRIPTION = The usual.\nA = a1\nSETTABLE_ATTRS_OWNER = B\n",
	})
	f.srv.Sync(t.Context())
	stan.get("/configuration", &c)
	i := slices.IndexFunc(c.Profiles, func(p webProfile) bool { return p.Name == "default" })
	if c.Bad != "" || i < 0 || c.Profiles[i].File != "profiles/default.conf" || c.Profiles[i].Values["a"] != "a1" ||
		!slices.Equal(c.Profiles[i].OwnerMaySet, []string{"b"}) || c.Profiles[i].Description != "The usual." {
		t.Fatalf("%+v", c)
	}
	if g := mustHost(f, h); g.Profile != "default" {
		t.Errorf("profile %q", g.Profile)
	}
	// Both forms of one profile refuse the commit, and the one in force stays.
	bad := f.commit(map[string]any{"profiles/default.json": profile{"release": "r/1"}})
	f.srv.Sync(t.Context())
	stan.get("/configuration", &c)
	if c.Bad != bad {
		t.Fatalf("both forms: %+v", c)
	}
	f.commit(map[string]any{"profiles/default.json": nil, "fleet.json": nil, "fleet.conf": "FLEET_DEFAULT_PROFILE = other\n"})
	f.srv.Sync(t.Context())
	c.Bad = ""
	stan.get("/configuration", &c)
	if c.Bad != "" || c.Default != "other" {
		t.Fatalf("fleet.conf: %+v", c)
	}
}
