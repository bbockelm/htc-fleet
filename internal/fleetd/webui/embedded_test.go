//go:build embed_frontend

package webui

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

func TestEmbedded_Pages(t *testing.T) {
	files, err := Export()
	if err != nil || files == nil {
		t.Fatalf("%v %v", files, err)
	}
	h, err := New(files)
	if err != nil {
		t.Fatal(err)
	}
	asset := regexp.MustCompile(`(?:src|href)="(/_next/[^"]+)"`)
	inlineStyle := regexp.MustCompile(`<style|\sstyle="`)
	for _, p := range []string{"/", "/signin", "/authorize", "/cli", "/connect", "/apps", "/add", "/machines/h-abc", "/fleet", "/approvals", "/configuration", "/register", "/audit"} {
		w := get(t, h, p)
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, "</html>") {
			t.Errorf("%s: %d", p, w.Code)
			continue
		}
		found := asset.FindAllStringSubmatch(body, -1)
		if len(found) == 0 {
			t.Errorf("%s loads nothing", p)
		}
		for _, m := range found {
			if a := get(t, h, m[1]); a.Code != 200 {
				t.Errorf("%s needs %s: %d", p, m[1], a.Code)
			}
		}
		// The policy allows no style in the page itself.
		if inlineStyle.MatchString(body) {
			t.Errorf("%s has a style of its own", p)
		}
		if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "'sha256-") || strings.Contains(csp, "unsafe") {
			t.Errorf("%s: policy %s", p, csp)
		}
	}
	if w := get(t, h, "/nope"); w.Code != 404 {
		t.Errorf("/nope: %d", w.Code)
	}
	// Nothing in the export may come from elsewhere.
	err = fs.WalkDir(files, ".", func(name string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(name, ".map") {
			t.Errorf("%s is a source map", name)
		}
		return err
	})
	if err != nil {
		t.Error(err)
	}
}
