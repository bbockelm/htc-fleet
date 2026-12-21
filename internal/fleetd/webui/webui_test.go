package webui

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	return w
}

func TestWithoutExport(t *testing.T) {
	h, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	if w := get(t, h, "/fleet"); w.Code != 404 || !strings.Contains(w.Body.String(), "not included") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

func TestExport(t *testing.T) {
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	h, err := New(fstest.MapFS{
		"index.html":             file(`home<script>go()</script><script src="/_next/static/x.js"></script>`),
		"404.html":               file("nothing"),
		"fleet.html":             file("fleet"),
		"fleet.txt":              file("fleet data"),
		"machines/_.html":        file("machine"),
		"machines/_.txt":         file("machine data"),
		"machines/_/edit.html":   file("edit"),
		"_next/static/x.js":      file("js"),
		"favicon.svg":            file("<svg/>"),
		"machines/_/__next.txt":  file("segment"),
		"_next/static/fonts/a.b": file("font"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]struct {
		code int
		body string
	}{
		"/":                      {200, "home"},
		"/fleet":                 {200, "fleet"},
		"/fleet.txt":             {200, "fleet data"},
		"/machines/h-abc":        {200, "machine"},
		"/machines/h-abc.txt":    {200, "machine data"},
		"/machines/h-abc/edit":   {200, "edit"},
		"/machines/h-abc/x":      {404, "nothing"},
		"/favicon.svg":           {200, "<svg/>"},
		"/_next/static/x.js":     {200, "js"},
		"/_next/static/gone.js":  {404, "not found"},
		"/nope":                  {404, "nothing"},
		"/machines/..%2f..%2fx":  {404, "nothing"},
		"/machines/../../passwd": {404, "nothing"},
		"/x.php":                 {404, "not found"},
	} {
		if w := get(t, h, path); w.Code != want.code || !strings.Contains(w.Body.String(), want.body) {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	sum := sha256.Sum256([]byte("go()"))
	csp := get(t, h, "/").Header().Get("Content-Security-Policy")
	if !strings.HasSuffix(csp, "script-src 'self' 'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") {
		t.Errorf("policy = %s", csp)
	}
	if c := get(t, h, "/_next/static/x.js").Header().Get("Cache-Control"); !strings.Contains(c, "immutable") {
		t.Errorf("cache = %s", c)
	}
	if c := get(t, h, "/fleet").Header().Get("Cache-Control"); c != "no-cache" {
		t.Errorf("cache = %s", c)
	}
	if _, err := New(fstest.MapFS{"index.html": file("x")}); err == nil {
		t.Error("an incomplete export was accepted")
	}
}

// NotFound answers a page or a file that exists as one that does not.
func TestNotFound(t *testing.T) {
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }
	h, err := New(fstest.MapFS{"index.html": file("home"), "404.html": file("nothing"), "board.html": file("board"), "board.txt": file("data")})
	if err != nil {
		t.Fatal(err)
	}
	none, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		h          http.Handler
		path, body string
	}{{h, "/board", "nothing"}, {h, "/board.txt", "not found"}, {none, "/board", "not included"}} {
		w := httptest.NewRecorder()
		NotFound(c.h, w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, c.path, nil))
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), c.body) {
			t.Errorf("%s: %d %s", c.path, w.Code, w.Body)
		}
	}
}
