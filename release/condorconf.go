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

// CheckSubexpression reports whether value is one ClassAd expression that
// stays one where HTCondor's configuration puts it in parentheses within
// another, as in START = ... && ($(AllowedJobs)) && ...: no macro or other
// $, no comment, and nothing that closes the parentheses around it.
func CheckSubexpression(value string) error {
	switch {
	case strings.TrimSpace(value) == "":
		return errors.New("an expression may not be empty")
	case strings.Contains(value, "$"):
		return fmt.Errorf("%q: an expression here may not hold $", value)
	}
	if err := checkMacros(value); err != nil {
		return err
	}
	if _, err := parser.ParseExpr(value); err != nil {
		return fmt.Errorf("%q is not a ClassAd expression: %w", value, err)
	}
	// In parentheses, it must be what comes before the && and nothing else.
	expr, err := parser.ParseExpr("(" + value + ") && " + exprEnd)
	and, ok := expr.(*ast.BinaryOp)
	if err == nil && ok && and.Op == "&&" {
		_, paren := and.Left.(*ast.ParenExpr)
		end, ref := and.Right.(*ast.AttributeReference)
		if paren && ref && end.Name == exprEnd && end.Scope == ast.NoScope {
			return nil
		}
	}
	return fmt.Errorf("%q is not one expression in parentheses", value)
}
