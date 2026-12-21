// Package webui serves the web interface, a static export of the Next.js
// application in web/. Build with -tags embed_frontend to include it.
package webui

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
)

// basePolicy lets a page load only what this server serves. The scripts that
// Next.js writes into a page are allowed by their hashes.
const basePolicy = "default-src 'none'; style-src 'self'; img-src 'self'; font-src 'self'; connect-src 'self'; " +
	"manifest-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'; script-src 'self'"

// Policy is the Content-Security-Policy of everything that is not a page.
const Policy = "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"

const missingPage = `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>htc-fleetd</title></head>
<body><h1>The web interface is not included</h1>
<p>This build of htc-fleetd serves machines, but has no pages. Install a release build to use it from a browser.</p></body>
</html>
`

type page struct {
	body   []byte
	policy string
}

type handler struct {
	files fs.FS
	pages map[string]page // by file name
}

// New returns a handler for an export. files may be nil, for a build without
// one.
func New(files fs.FS) (http.Handler, error) {
	if files == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(missingPage))
		}), nil
	}
	h := &handler{files: files, pages: map[string]page{}}
	err := fs.WalkDir(files, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path.Ext(name) != ".html" {
			return err
		}
		body, err := fs.ReadFile(files, name)
		h.pages[name] = page{body: body, policy: basePolicy + scriptHashes(body)}
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"index.html", "404.html"} {
		if _, ok := h.pages[name]; !ok {
			return nil, fmt.Errorf("the web interface has no %s; was web/out copied to dist?", name)
		}
	}
	return h, nil
}

var inlineScript = regexp.MustCompile(`(?is)<script([^>]*)>(.*?)</script>`)

// scriptHashes returns a source expression for each inline script in a page.
func scriptHashes(html []byte) string {
	var out []string
	for _, m := range inlineScript.FindAllSubmatch(html, -1) {
		if len(m[2]) == 0 || bytes.Contains(m[1], []byte("src=")) {
			continue
		}
		sum := sha256.Sum256(m[2])
		h := " 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
		if !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return strings.Join(out, "")
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "index.html"
	}
	// fs.ValidPath refuses "..", empty elements and a leading slash.
	if fs.ValidPath(name) {
		if h.isFile(name) && path.Ext(name) != ".html" || name == "index.html" {
			h.serve(w, r, name, http.StatusOK)
			return
		}
		if file := h.resolve(name); file != "" {
			h.serve(w, r, file, http.StatusOK)
			return
		}
	}
	h.notFound(w, r, name)
}

// NotFound answers r as h answers for a page or a file that it does not have.
func NotFound(h http.Handler, w http.ResponseWriter, r *http.Request) {
	p, ok := h.(*handler)
	if !ok {
		h.ServeHTTP(w, r) // without an export, nothing is found
		return
	}
	p.notFound(w, r, strings.TrimPrefix(r.URL.Path, "/"))
}

func (h *handler) notFound(w http.ResponseWriter, r *http.Request, name string) {
	if strings.HasPrefix(name, "_next/") || path.Ext(name) != "" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	h.serve(w, r, "404.html", http.StatusNotFound)
}

func (h *handler) serve(w http.ResponseWriter, r *http.Request, name string, status int) {
	if p, ok := h.pages[name]; ok {
		w.Header().Set("Content-Security-Policy", p.policy)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			_, _ = w.Write(p.body) //nolint:gosec // a page of this program
		}
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	if strings.HasPrefix(name, "_next/static/") {
		// The names there change with the content.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeFileFS(w, r, h.files, name) //nolint:gosec // an fs.FS refuses a name that leaves it
}

func (h *handler) isFile(name string) bool {
	fi, err := fs.Stat(h.files, name)
	return err == nil && !fi.IsDir()
}

func (h *handler) isDir(name string) bool {
	fi, err := fs.Stat(h.files, name)
	return err == nil && fi.IsDir()
}

// resolve finds the file for a page, or for the .txt data that accompanies
// one. The export of a dynamic route is in a file or directory named "_",
// whatever stands in its place in the address.
func (h *handler) resolve(name string) string {
	suffix := ".html"
	if s, ok := strings.CutSuffix(name, ".txt"); ok {
		name, suffix = s, ".txt"
	} else if path.Ext(name) != "" {
		return ""
	}
	parts := strings.Split(name, "/")
	dir := ""
	for _, part := range parts[:len(parts)-1] {
		switch {
		case h.isDir(dir + part):
			dir += part + "/"
		case h.isDir(dir + "_"):
			dir += "_/"
		default:
			return ""
		}
	}
	for _, last := range []string{parts[len(parts)-1], "_"} {
		if h.isFile(dir + last + suffix) {
			return dir + last + suffix
		}
	}
	return ""
}
