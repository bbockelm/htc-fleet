package release

import (
	"slices"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/parser"
)

func TestSettings(t *testing.T) {
	ok := "# the pool\n\nCOLLECTOR_HOST = cm.example.edu\n  AllowedJobs=(TARGET.AcctGroup ?: \"\") == \"x\"\n" +
		"\tcollector_host = $(COLLECTOR_HOST), cm2 # two\nEMPTY =\nX = $ENV(HOME) $CHOICE(1, a, b)"
	got, err := Settings(ok)
	want := []Setting{{3, "COLLECTOR_HOST", "cm.example.edu"}, {4, "AllowedJobs", `(TARGET.AcctGroup ?: "") == "x"`},
		{5, "collector_host", "$(COLLECTOR_HOST), cm2 # two"}, {6, "EMPTY", ""}, {7, "X", "$ENV(HOME) $CHOICE(1, a, b)"}}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("got %+v %v", got, err)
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
		if got, err := Settings(text); err == nil || !strings.Contains(err.Error(), reason) {
			t.Errorf("%q: %+v %v; want %q", text, got, err, reason)
		}
	}
	for _, name := range []string{"include", "Use", "IF", "elif", "else", "endif", "error", "warning"} {
		if !StatementWord(name) {
			t.Errorf("%s is not a statement word", name)
		}
	}
}

func TestCheckSubexpression(t *testing.T) {
	for _, value := range []string{
		`(TARGET.AcctGroup ?: "") == "llm-course"`,
		`TARGET.Owner == "a) || (True"`,
		`TARGET.Owner == "(" || TARGET.Owner == ")"`,
		`regexp("^(alice|bob)", TARGET.Owner)`,
		`True`,
		`a || b && !c`,
		`member(TARGET.Owner, {"a", "b"})`,
		`TARGET.x =?= 'y)'`,
		`MY.istrue && TARGET.is_x && TARGET.Errors > 1.5`,
		`TARGET.Owner == "a.true" || TARGET.Owner == 'b. is'`,
		`TARGET.x is true && TARGET.y isnt error`,
		`size(TARGET.x) > 1.5 && strcat("a.b(", TARGET.y) == 'c.d ('`,
		`TARGET.Cpus * (2.5) > 1`,
	} {
		if err := CheckSubexpression(value); err != nil {
			t.Errorf("%s: %v", value, err)
		}
	}
	for _, value := range []string{
		`True) || (True`,
		`True)) || ((True`,
		`True) || true || (True`,
		`(True`,
		`True)`,
		`"True`,
		`TARGET.Owner == "a`,
		`"a\"`,
		`$(START)`,
		`True && $(X)`,
		`TARGET.Owner == "$(X)"`,
		`$ENV(HOME)`,
		`regexp("^(alice|bob)$", TARGET.Owner)`,
		`True // x`,
		`True /* x`,
		`True /* x */`,
		``,
		`  `,
		`True; False`,
		`True False`,
		`1 ? 2 : 3) || (True`,
		`[a = 1]) || ([b = 2]`,
		`TARGET.Owner == "say \"hi)\""`,
		`"\\" == ") || True // "`,
		`"\\" == ") || True /* "`,
		`"\\"`,
		`TARGET.Owner == "a\b"`,
		`TARGET.Owner == "http://x"`,
		`TARGET.Owner == "/*"`,
		`MY.is`,
		`MY.isnt`,
		`MY.True`,
		`MY.error`,
		`TARGET.false`,
		`TARGET.UNDEFINED == 1`,
		`TARGET . isnt`,
		`a.b.Is`,
		`"x" == "y" || MY.true`,
		`MY.foo()`,
		`TARGET.strcat("a")`,
		`MY.Trueerror()`,
		`MY . size (x)`,
	} {
		if err := CheckSubexpression(value); err == nil {
			t.Errorf("%s: accepted", value)
		}
	}
}

func TestCheckPlainValue(t *testing.T) {
	for _, value := range []string{"cm.example.edu", "cm.example.edu:9618?sock=collector, cm2", ""} {
		if err := CheckPlainValue(value); err != nil {
			t.Errorf("%s: %v", value, err)
		}
	}
	for _, value := range []string{`cm" || True || "`, `cm\`, `"cm"`} {
		if CheckPlainValue(value) == nil {
			t.Errorf("%s: accepted", value)
		}
	}
}

// The old ClassAds of HTCondor's configuration also read the value as one
// expression in parentheses.
func TestCheckSubexpressionOld(t *testing.T) {
	if !inParens(parser.ParseExprOld, `TARGET.Owner == "a) || (True"`) || inParens(parser.ParseExprOld, `True) || (True`) {
		t.Error("inParens with the old parser")
	}
}
