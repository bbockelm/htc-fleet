package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bbockelm/htc-zygote/api"
	"github.com/bbockelm/htc-zygote/internal/fleetd/testhost"
	"github.com/bbockelm/htc-zygote/release"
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
	var unused string
	for _, v := range olive.machine(id).Settings {
		if v.Name == "b" {
			unused = v.Unused
		}
	}
	if unused == "" {
		t.Error("the page does not say that the value has no effect")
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
	refusals := 0
	log, err := f.srv.store.AuditLog(t.Context(), "", 0, 100)
	for _, e := range log {
		if e.Action == "refused a commit" {
			refusals++
		}
	}
	if err != nil || refusals != 1 {
		t.Errorf("%d refusals in the log (%v)", refusals, err)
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
		case *map[string]string:
			*x = map[string]string{"a": "b"}
		case *bool:
			*x = true
		default:
			t.Fatalf("%s has a type this test does not know", typ.Field(i).Name)
		}
		if other, ok := seen[generation(d)]; ok {
			t.Errorf("%s and %s give the same generation", typ.Field(i).Name, other)
		}
		seen[generation(d)] = typ.Field(i).Name
	}
	if len(seen) != typ.NumField() || seen[generation(&api.Desired{})] != "Generation" {
		t.Errorf("%v", seen)
	}
}

type answered struct {
	StatusCode int
	Header     http.Header
	Length     int64
}

func TestDownloads(t *testing.T) {
	get := func(f *fleet, method, path, etag string) (answered, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, f.url+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "evil.example.org"
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		resp, err := http.DefaultClient.Do(req)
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
	none := newFleet(t)
	for _, p := range []string{"/install.sh", "/download/SHA256SUMS", "/download/htc-zygote-linux-arm64"} {
		if resp, body := get(none, "GET", p, ""); resp.StatusCode != 404 || !strings.Contains(body, "without builds") {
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
	resp, body := get(f, "GET", "/download/htc-zygote-linux-arm64", "")
	etag := resp.Header.Get("ETag")
	if resp.StatusCode != 200 || body != "arm build" || len(etag) != 66 || !strings.HasPrefix(resp.Header.Get("Cache-Control"), "public") {
		t.Errorf("%d %q %v", resp.StatusCode, body, resp.Header)
	}
	if resp, body := get(f, "HEAD", "/download/htc-zygote-linux-arm64", ""); resp.StatusCode != 200 || body != "" || resp.Length != 9 {
		t.Errorf("HEAD: %d %q", resp.StatusCode, body)
	}
	if resp, _ := get(f, "GET", "/download/htc-zygote-linux-arm64", etag); resp.StatusCode != 304 {
		t.Errorf("with its ETag: %d", resp.StatusCode)
	}
	digest := strings.Trim(etag, `"`)
	if want := sha256.Sum256([]byte("arm build")); digest != hex.EncodeToString(want[:]) {
		t.Errorf("digest = %s", digest)
	}
	if _, body := get(f, "GET", "/download/SHA256SUMS", ""); body != digest+"  htc-zygote-linux-arm64\n" {
		t.Errorf("SHA256SUMS = %q", body)
	}
	for _, p := range []string{"/download/htc-zygote-linux-amd64", "/download/update.json", "/download/..%2fsecret"} {
		if resp, _ := get(f, "GET", p, ""); resp.StatusCode != 404 {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
	}
	for _, p := range []string{"/install.sh", "/download/SHA256SUMS"} {
		if resp, _ := get(f, "POST", p, ""); resp.StatusCode != 405 {
			t.Errorf("POST %s: %d", p, resp.StatusCode)
		}
	}
	_, script := get(f, "GET", "/install.sh", "")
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
