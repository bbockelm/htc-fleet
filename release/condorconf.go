package release

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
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

// SettingNames returns the names that text sets, once each in the order of
// their first lines. text must be HTCondor configuration with nothing but
// blank lines, comments and lines of the form NAME = value: no include,
// use, if, @= or other statement, no line that goes on to the next, and no
// control character but tab.
func SettingNames(text string) ([]string, error) {
	var names []string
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
		m := settingRE.FindStringSubmatch(trimmed)
		if m == nil {
			return nil, fmt.Errorf("line %d is not of the form NAME = value", n)
		}
		if StatementWord(m[1]) {
			return nil, fmt.Errorf("line %d sets %s", n, m[1])
		}
		if !slices.ContainsFunc(names, func(s string) bool { return strings.EqualFold(s, m[1]) }) {
			names = append(names, m[1])
		}
	}
	return names, nil
}
