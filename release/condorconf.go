package release

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/parser"
)

var (
	// settingRE is a plain assignment of HTCondor's configuration, with no
	// subsystem or local name before the name.
	settingRE = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)[ \t]*=`)
	// SettingNameRE is the name of a setting that a process's file may set.
	SettingNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// statementWords begin statements of HTCondor's configuration rather than
// settings.
var statementWords = []string{"include", "use", "if", "elif", "else", "endif", "error", "warning"}

// StatementWord reports whether name begins a statement of HTCondor's
// configuration, such as include or if, in any case.
func StatementWord(name string) bool { return slices.Contains(statementWords, strings.ToLower(name)) }

// Setting is a line NAME = value of HTCondor's configuration.
type Setting struct {
	Line  int
	Name  string
	Value string // without the blanks around it
}

// Settings returns the settings of text, in order. text must be HTCondor
// configuration with nothing but blank lines, comments and lines of the form
// NAME = value: no include, use, if, @= or other statement, no line that
// goes on to the next, and no control character but tab.
func Settings(text string) ([]Setting, error) {
	var settings []Setting
	for i, line := range strings.Split(text, "\n") {
		n := i + 1
		if strings.ContainsFunc(line, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
			return nil, fmt.Errorf("line %d has a control character", n)
		}
		if strings.HasSuffix(strings.TrimRight(line, " \t"), `\`) {
			return nil, fmt.Errorf("line %d goes on to the next", n)
		}
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		m := settingRE.FindStringSubmatchIndex(trimmed)
		if m == nil {
			return nil, fmt.Errorf("line %d is not of the form NAME = value", n)
		}
		name := trimmed[m[2]:m[3]]
		if StatementWord(name) {
			return nil, fmt.Errorf("line %d sets %s", n, name)
		}
		settings = append(settings, Setting{Line: n, Name: name, Value: strings.Trim(trimmed[m[1]:], " \t")})
	}
	return settings, nil
}

// exprEnd follows a value in CheckSubexpression.
const exprEnd = "htcZygoteEnd"

// reservedAttrRE is a word that HTCondor's ClassAd lexer reserves, in any
// case, after a dot, as in MY.true: HTCondor does not parse it as a name.
var reservedAttrRE = regexp.MustCompile(`(?i)\.[ \t]*(true|false|undefined|error|is|isnt)\b`)

// scopedCallRE is a function call after a dot, as in MY.size(x): HTCondor
// does not parse it.
var scopedCallRE = regexp.MustCompile(`\.[ \t]*[A-Za-z_][A-Za-z0-9_]*[ \t]*\(`)

// outsideStrings returns value with each string literal, quotes included,
// blanked out. value holds no \.
func outsideStrings(value string) string {
	b := []byte(value)
	var quote byte
	for i, c := range b {
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
			b[i] = ' '
		case c == '"' || c == '\'':
			quote = c
			b[i] = ' '
		}
	}
	return string(b)
}

// CheckSubexpression reports whether value is one ClassAd expression that
// stays one where HTCondor's configuration puts it in parentheses within
// another, as in START = ... && ($(AllowedJobs)) && ...: no $, no \, no //
// or /* even in a string, and nothing that closes the parentheses around it,
// read as new ClassAds and as the old ClassAds of HTCondor's configuration.
// No word that HTCondor's ClassAd lexer reserves, and no function call, may
// follow a dot outside a string.
func CheckSubexpression(value string) error {
	switch {
	case strings.TrimSpace(value) == "":
		return errors.New("an expression may not be empty")
	case strings.ContainsAny(value, `$\`):
		return fmt.Errorf("%q: an expression here may not hold $ or \\", value)
	case strings.Contains(value, "//") || strings.Contains(value, "/*"):
		return fmt.Errorf("%q: an expression here may not hold // or /*", value)
	case reservedAttrRE.MatchString(outsideStrings(value)):
		return fmt.Errorf("%q: a reserved word such as true or is may not follow a dot", value)
	case scopedCallRE.MatchString(outsideStrings(value)):
		return fmt.Errorf("%q: a function call may not follow a dot", value)
	}
	for _, parse := range []func(string) (ast.Expr, error){parser.ParseExpr, parser.ParseExprOld} {
		if _, err := parse(value); err != nil {
			return fmt.Errorf("%q is not a ClassAd expression: %w", value, err)
		}
		if !inParens(parse, value) {
			return fmt.Errorf("%q is not one expression in parentheses", value)
		}
	}
	return nil
}

// inParens reports whether value, in parentheses before && exprEnd, is what
// comes before the && and nothing else.
func inParens(parse func(string) (ast.Expr, error), value string) bool {
	expr, err := parse("(" + value + ") && " + exprEnd)
	and, ok := expr.(*ast.BinaryOp)
	if err != nil || !ok || and.Op != "&&" {
		return false
	}
	_, paren := and.Left.(*ast.ParenExpr)
	end, ref := and.Right.(*ast.AttributeReference)
	return paren && ref && end.Name == exprEnd && end.Scope == ast.NoScope
}

// CheckPlainValue reports whether value may be that of a setting that is not
// an expression: one without " or \, which HTCondor's configuration could
// put inside a string.
func CheckPlainValue(value string) error {
	if strings.ContainsAny(value, `"\`) {
		return fmt.Errorf("%q: a value here may not hold \" or \\", value)
	}
	return nil
}
