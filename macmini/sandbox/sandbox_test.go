package sandbox

import (
	"strings"
	"testing"
)

func TestOptionsAddOnlyTheirRules(t *testing.T) {
	for _, c := range []struct {
		name     string
		o        Options
		has, not string
	}{
		{"plain", Options{Dir: "/e/j"}, "JOB", "iokit-open"},
		{"plain has no port", Options{Dir: "/e/j"}, "JOB", "localhost"},
		{"gpu", Options{Dir: "/e/j", GPU: true}, "AGXDeviceUserClient", "localhost"},
		{"proxy", Options{Dir: "/e/j", Proxy: 3128}, `(param "PROXY")`, `(param "PORT")`},
	} {
		text, _, err := c.o.Profile()
		if err != nil {
			t.Fatal(c.name, err)
		}
		if !strings.Contains(text, c.has) || strings.Contains(text, c.not) || strings.Contains(text, ";@") {
			t.Errorf("%s: wrong rules:\n%s", c.name, text)
		}
	}
}

func TestUnsafeDirectoriesAreRefused(t *testing.T) {
	for _, dir := range []string{"", "/", "/Users", "relative/x", "/e/../Users/x", "/e/j/"} {
		if _, _, err := (Options{Dir: dir}).Profile(); err == nil {
			t.Errorf("%q was accepted", dir)
		}
	}
	// A name cannot add a rule, because it is not part of the text.
	text, params, err := (Options{Dir: `/e/x")) (allow default) ("`}).Profile()
	if err != nil || strings.Contains(text, "allow default") || params["JOB"] == "" {
		t.Error("a directory name got into the profile", err)
	}
}
