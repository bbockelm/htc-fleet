package release

import (
	"slices"
	"strings"
	"testing"
)

func TestSettingNames(t *testing.T) {
	ok := "# the pool\n\nCOLLECTOR_HOST = cm.example.edu\n  AllowedJobs=(TARGET.AcctGroup ?: \"\") == \"x\"\n" +
		"\tcollector_host = $(COLLECTOR_HOST), cm2 # two\nEMPTY =\nX = $ENV(HOME) $CHOICE(1, a, b)"
	names, err := SettingNames(ok)
	if err != nil || !slices.Equal(names, []string{"COLLECTOR_HOST", "AllowedJobs", "EMPTY", "X"}) {
		t.Errorf("got %q %v", names, err)
	}
	for text, reason := range map[string]string{
		"include command : /usr/bin/touch /tmp/x\n": "line 1 is not of the form",
		"@include : /x\n":          "line 1 is not of the form",
		"include : /x\n":           "line 1 is not of the form",
		"INCLUDE ifexist : /x\n":   "line 1 is not of the form",
		"use feature : GPUs\n":     "line 1 is not of the form",
		"if true\nX = 1\nendif\n":  "line 1 is not of the form",
		"X = 1\nelse\n":            "line 2 is not of the form",
		"if = 1\n":                 "line 1 sets if",
		"Else = 1\n":               "line 1 sets Else",
		"include = /x\n":           "line 1 sets include",
		"USE = x\n":                "line 1 sets USE",
		"X @=end\n/bin/sh\n@end\n": "line 1 is not of the form",
		"X += a\n":                 "line 1 is not of the form",
		"X+=a\n":                   "line 1 is not of the form",
		"X : a\n":                  "line 1 is not of the form",
		"STARTD.X = 1\n":           "line 1 is not of the form",
		"X Y = 1\n":                "line 1 is not of the form",
		"[section]\n":              "line 1 is not of the form",
		"COLLECTOR_HOST = a \\\ninclude command : /x\n": "line 1 goes on to the next",
		"COLLECTOR_HOST = a \\  \t\n":                   "line 1 goes on to the next",
		"# a comment \\\ninclude command : /x\n":        "line 1 goes on to the next",
		"X = 1\r\ninclude command : /x\r\n":             "line 1 has a control character",
		"X = 1\vinclude : /x\n":                         "line 1 has a control character",
		"X = 1\x00\n":                                   "line 1 has a control character",
		"\ufeffX = 1\n":                                 "line 1 is not of the form",
		"X = 1\n:if true\n":                             "line 2 is not of the form",
		"just words\n":                                  "line 1 is not of the form",
		"=1\n":                                          "line 1 is not of the form",
		"1X = 1\n":                                      "line 1 is not of the form",
		"$(X) = 1\n":                                    "line 1 is not of the form",
		"X = ok\nDAEMON_LIST = MASTER\nnot a setting\n":    "line 3 is not of the form",
		"X = 1\n  include command into $(X) : /bin/sh\n":   "line 2 is not of the form",
		"X = 1\n\t@include command : /bin/sh\n":            "line 2 is not of the form",
		"X = 1\n#opt:oldcomment\n# c \\\ninclude : /x\n":   "line 3 goes on to the next",
		"X = 1\nwarning : x\n":                             "line 2 is not of the form",
		"X = 1\nERROR : x\n":                               "line 2 is not of the form",
		"X = 1\nelif true\n":                               "line 2 is not of the form",
		"X = 1\nendif\n":                                   "line 2 is not of the form",
		"COLLECTOR_HOST = a\nRunBenchmarks : /bin/sh -c x": "line 2 is not of the form",
	} {
		if names, err := SettingNames(text); err == nil || !strings.Contains(err.Error(), reason) {
			t.Errorf("%q: %q %v; want %q", text, names, err, reason)
		}
	}
	for _, name := range []string{"include", "Use", "IF", "elif", "else", "endif", "error", "warning"} {
		if !StatementWord(name) {
			t.Errorf("%s is not a statement word", name)
		}
	}
}
